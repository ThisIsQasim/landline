package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// callee is a network and the person on it: it answers any INVITE, sends
// audio (A-law 0x00, a steady level), and counts what it's sent.
type callee struct {
	addr *net.UDPAddr
	got  atomic.Int64 // packets of something other than silence
	bye  chan struct{}

	mu      sync.Mutex
	uniform map[byte]int // packets that are one byte throughout, by the byte
}

// count is how many packets were all b.
func (c *callee) count(b byte) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.uniform[b]
}

func newCallee(t *testing.T) *callee {
	t.Helper()
	listen := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	sipConn, rtp := listen(), listen()
	c := &callee{bye: make(chan struct{}, 4), uniform: map[byte]int{}}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := rtp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n > 12 && buf[1]&0x7f == 8 {
				p := buf[12:n]
				if p[0] != 0xD5 {
					c.got.Add(1) // something other than silence
				}
				if bytes.Count(p, p[:1]) == len(p) {
					c.mu.Lock()
					c.uniform[p[0]]++
					c.mu.Unlock()
				}
			}
			reply := make([]byte, 12+chunkSize)
			reply[0], reply[1] = 0x80, 8
			_, _ = rtp.WriteToUDP(reply, from)
		}
	}()
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := sipConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			m, err := parseMsg(buf[:n])
			if err != nil || m.IsResponse || m.Method == "ACK" {
				continue
			}
			body := ""
			if m.Method == "INVITE" {
				body = fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP 8 101\r\na=rtpmap:101 telephone-event/8000\r\n", udpPort(rtp))
			}
			if m.Method == "BYE" {
				select { // nobody may be counting
				case c.bye <- struct{}{}:
				default:
				}
			}
			resp := fmt.Sprintf("SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=c\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Length: %d\r\n\r\n%s",
				m.Get("via"), m.Get("from"), m.Get("to"), m.Get("call-id"), m.Get("cseq"), len(body), body)
			_, _ = sipConn.WriteToUDP([]byte(resp), from)
		}
	}()
	c.addr = sipConn.LocalAddr().(*net.UDPAddr)
	return c
}

// harness is the phone, its web server with the MCP server, a callee, and
// an MCP client signed in as Ann (u1).
type harness struct {
	t      *testing.T
	p      *Phone
	callee *callee
	f      *fakeOIDC
	ui     *httptest.Server
	ctx    context.Context
	client *mcp.ClientSession
}

func newHarness(t *testing.T, gemini string) *harness { return newHarnessOn(t, gemini, "") }

// newHarnessOn serves the web UI on addr, or on any free port with "".
func newHarnessOn(t *testing.T, gemini, addr string) *harness {
	p, _ := testPhone(t, 0)
	p.call, p.lastCall = nil, nil // its sample call, which isn't to be logged
	h := &harness{t: t, p: p, callee: newCallee(t)}
	p.proxy, p.user = h.callee.addr, "u"
	p.incoming, p.cmds = make(chan inbound, 64), make(chan func(), 16)
	go p.readLoop()
	stop := make(chan struct{})
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case in := <-p.incoming:
				if in.msg.IsResponse {
					p.handleResponse(in.msg)
				}
			case f := <-p.cmds:
				f()
			case <-tick.C:
				p.tick()
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-loopDone })

	h.f = newFakeOIDC(t, "Ann")
	old := [4]string{geminiURL, geminiKey, mcpClientID, mcpIssuer}
	t.Cleanup(func() { geminiURL, geminiKey, mcpClientID, mcpIssuer = old[0], old[1], old[2], old[3] })
	geminiURL, geminiKey, mcpClientID, mcpIssuer = gemini, "k", "agent", h.f.srv.URL+"/app/"
	h.ui = httptest.NewUnstartedServer(nil)
	if addr != "" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		h.ui.Listener.Close()
		h.ui.Listener = ln
	}
	h.ui.Start()
	t.Cleanup(h.ui.Close)
	setupWeb(t, h.f, h.ui, p)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if addr != "" { // a demo, which runs for as long as it's wanted
		ctx, cancel = context.WithCancel(context.Background())
	}
	t.Cleanup(cancel)
	h.ctx = ctx
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: h.ui.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer(accessToken(t, h.f, "agent", time.Hour))}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	h.client = session
	return h
}

// call calls an MCP tool, and says why if it failed.
func (h *harness) call(name string, args map[string]any) (r callReport, failed string) {
	h.t.Helper()
	res, err := h.client.CallTool(h.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatal(err)
	}
	if res.IsError {
		return r, res.Content[0].(*mcp.TextContent).Text
	}
	b, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(b, &r); err != nil {
		h.t.Fatal(err)
	}
	return r, ""
}

// tool calls an MCP tool, decoding its result into out; failed is its error.
func (h *harness) tool(name string, args map[string]any, out any) (failed string) {
	h.t.Helper()
	res, err := h.client.CallTool(h.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatal(err)
	}
	if res.IsError {
		return res.Content[0].(*mcp.TextContent).Text
	}
	b, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(b, out); err != nil {
		h.t.Fatal(err)
	}
	return ""
}

// await follows a call with get_call until ok says it's got where it should.
func (h *harness) await(id string, ok func(callReport) bool) callReport {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		r, failed := h.call("get_call", map[string]any{"id": id})
		if failed != "" {
			h.t.Fatalf("get_call: %s", failed)
		}
		if ok(r) {
			return r
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("get_call never got there: %+v", r)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// placed is the call on the line, as the phone has it.
func (h *harness) placed() *placedCall {
	var pc *placedCall
	h.p.do(func() {
		if c := h.p.call; c != nil {
			pc, _ = c.flow.(*placedCall)
		}
	})
	if pc == nil {
		h.t.Fatal("no placed call on the line")
	}
	return pc
}

func (h *harness) line() lineState {
	var s lineState
	h.p.do(func() { s = h.p.lineNow() })
	return s
}

// join attaches a page of Ann's to the call from another device, as the
// web UI's "resume" with take does.
func (h *harness) join(pc *placedCall) *fakePage {
	h.t.Helper()
	page := newFakePage()
	if l := pc.live.ws.rejoin(&session{Sub: "u1", Name: "Ann"}, page.link, "phone", true); l == nil {
		h.t.Fatal("couldn't join the call")
	}
	pc.pageJoined()
	return page
}

// speak sends frames of b from the page's microphone for d.
func speak(pc *placedCall, b byte, d time.Duration) {
	frame := bytes.Repeat([]byte{b}, chunkSize)
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		pc.bridge.pushAlaw(frame)
	}
}

// heard counts the frames of sound a page got over d.
func heard(pc *placedCall, d time.Duration) (n int) {
	for end := time.After(d); ; {
		select {
		case pcm := <-pc.bridge.out:
			for i := 0; i < len(pcm); i += 2 {
				if int16(binary.LittleEndian.Uint16(pcm[i:])) != 0 && int16(binary.LittleEndian.Uint16(pcm[i:])) != alawToLinear(0xD5) {
					n++
					break
				}
			}
		case <-end:
			return n
		}
	}
}

// pushSink takes notifications for a device each of Ann's (u1) and Bob's
// (u2), and hands over what Ann's got, decrypted.
func pushSink(t *testing.T) (ann chan pushNote, bob *atomic.Int64) {
	ann, bob = make(chan pushNote, 16), new(atomic.Int64)
	var annDev testDevice
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		if r.URL.Path == "/bob" {
			bob.Add(1)
			return
		}
		var n pushNote
		_ = json.Unmarshal(decryptPush(t, body, annDev.key, annDev.auth), &n)
		ann <- n
	}))
	t.Cleanup(srv.Close)
	annDev = newTestDevice(t, srv.URL+"/ann")
	bobDev := newTestDevice(t, srv.URL+"/bob")
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	for user, dev := range map[string]testDevice{"u1": annDev, "u2": bobDev} {
		if _, err := d.Exec(`INSERT INTO push (endpoint, user, p256dh, auth) VALUES (?, ?, ?, ?)`,
			dev.sub.Endpoint, user, dev.sub.Keys.P256dh, dev.sub.Keys.Auth); err != nil {
			t.Fatal(err)
		}
	}
	return ann, bob
}

func nextPush(t *testing.T, ch chan pushNote) pushNote {
	t.Helper()
	select {
	case n := <-ch:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
		return pushNote{}
	}
}

// holdPrompt puts a hold recording of b, 0.4 s long, in place.
func holdPrompt(t *testing.T, b byte) {
	if err := os.WriteFile(filepath.Join(promptsDir, "hold.alaw"), bytes.Repeat([]byte{b}, 3200), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMixAlaw(t *testing.T) {
	a, b := bytes.Repeat([]byte{linearToAlaw(1000)}, chunkSize), bytes.Repeat([]byte{linearToAlaw(2000)}, chunkSize)
	if got := alawToLinear(mixAlaw(a, b)[0]); got < 2900 || got > 3100 {
		t.Errorf("1000 + 2000 = %d", got)
	}
	if got := mixAlaw(nil, nil); len(got) != chunkSize || alawToLinear(got[0]) > 8 {
		t.Errorf("nothing mixed: %d bytes, %d", len(got), alawToLinear(got[0]))
	}
	loud := bytes.Repeat([]byte{linearToAlaw(30000)}, chunkSize)
	if got := alawToLinear(mixAlaw(loud, loud)[0]); got < 30000 {
		t.Errorf("clipped to %d", got)
	}
}

func TestHoldFlow(t *testing.T) {
	setupDirs(t)
	old := joinWithin
	t.Cleanup(func() { joinWithin = old })
	joinWithin = 100 * time.Millisecond
	holdPrompt(t, 0x55)
	h := &holdFlow{}
	if h.next() != nil || h.Finished() {
		t.Fatal("plays or finishes before it starts")
	}
	h.start()
	n := 0
	for p := h.next(); p != nil; p = h.next() {
		n++
	}
	if n != 20 {
		t.Fatalf("%d frames of a 0.4 s recording", n)
	}
	h.start() // again: it plays once
	if h.next() != nil {
		t.Fatal("played twice")
	}
	if h.Finished() {
		t.Fatal("finished before joinWithin")
	}
	time.Sleep(120 * time.Millisecond)
	if !h.Finished() {
		t.Fatal("not finished after joinWithin")
	}
}

// A hand_over call plays the hold recording when they answer and tells the
// user, who joins from a page and talks as on any call. One the user doesn't
// join ends after joinWithin.
func TestHandOverCall(t *testing.T) {
	h := newHarness(t, "ws://127.0.0.1:1") // no Gemini: it's never reached
	holdPrompt(t, 0x55)
	ann, bob := pushSink(t)

	r, failed := h.call("place_call", map[string]any{"to": "03000000123", "mode": "hand_over"})
	if failed != "" || r.Mode != "hand_over" {
		t.Fatalf("place_call: %+v %q", r, failed)
	}
	r, failed = h.call("get_call", map[string]any{"id": r.ID, "until": "answered", "wait_seconds": 20})
	if failed != "" || r.Status != "connected" || r.Stage != "waiting" {
		t.Fatalf("until answered: %+v %q", r, failed)
	}
	if n := nextPush(t, ann); n.Kind != "pickedup" || n.Number != "03000000123" || n.Tag != "placed-"+r.ID {
		t.Fatalf("told %+v", n)
	}
	if s := h.line(); s.Who != "waiting" || s.Sub != "u1" || s.User != "Ann" {
		t.Fatalf("line %+v", s)
	}
	time.Sleep(600 * time.Millisecond)
	if n := h.callee.count(0x55); n < 15 || n > 20 {
		t.Fatalf("the callee heard %d frames of the 20 in the hold recording", n)
	}

	pc := h.placed()
	page := h.join(pc)
	if got := page.last(); got["type"] != "who" || got["who"] != "you" {
		t.Fatalf("page told %v", got)
	}
	r = h.await(r.ID, func(r callReport) bool { return r.Stage == "joined" })
	if n := nextPush(t, ann); n.Kind != "joined" {
		t.Fatalf("told %+v", n)
	}
	speak(pc, 0x2A, 300*time.Millisecond)
	if n := h.callee.count(0x2A); n < 8 {
		t.Fatalf("the callee heard %d frames from the page", n)
	}
	if n := heard(pc, 200*time.Millisecond); n < 5 {
		t.Fatalf("the page heard %d frames of the callee", n)
	}
	h.call("end_call", map[string]any{"id": r.ID})
	r = h.await(r.ID, func(r callReport) bool { return r.Status == "ended" })
	if r.Stage != "joined" || r.Seconds < 1 {
		t.Fatalf("ended %+v", r)
	}
	// Waiting for the end, as an agent does, gives its log entry.
	r, _ = h.call("get_call", map[string]any{"id": r.ID, "wait_seconds": 10})
	var cl callLog
	if h.tool("get_call_log", map[string]any{"limit": 1}, &cl) != "" || len(cl.Calls) != 1 || cl.Calls[0].ID != r.LogID ||
		cl.Calls[0].Agent != "hand_over" || cl.Calls[0].VoiceAI != "" {
		t.Fatalf("logged %+v, log ID %d", cl, r.LogID)
	}
	if n := bob.Load(); n != 0 {
		t.Fatalf("Bob was told %d times about Ann's call", n)
	}

	// Nobody joins.
	old := joinWithin
	t.Cleanup(func() { joinWithin = old })
	joinWithin = 300 * time.Millisecond
	r, failed = h.call("place_call", map[string]any{"to": "03000000123", "mode": "hand_over"})
	if failed != "" {
		t.Fatalf("place_call: %q", failed)
	}
	r = h.await(r.ID, func(r callReport) bool { return r.Status == "ended" })
	if r.Stage != "missed" || r.Detail != "the user didn't join in time" {
		t.Fatalf("ended %+v", r)
	}
	if n := nextPush(t, ann); n.Kind != "pickedup" {
		t.Fatalf("told %+v", n)
	}
	if n := nextPush(t, ann); n.Kind != "notjoined" {
		t.Fatalf("told %+v", n)
	}

	// They hang up before the user joins: the pick-up notification is
	// taken back.
	joinWithin = 10 * time.Second
	r, failed = h.call("place_call", map[string]any{"to": "03000000123", "mode": "hand_over"})
	if failed != "" {
		t.Fatalf("place_call: %q", failed)
	}
	h.await(r.ID, func(r callReport) bool { return r.Stage == "waiting" })
	if n := nextPush(t, ann); n.Kind != "pickedup" {
		t.Fatalf("told %+v", n)
	}
	h.p.do(func() { // as a BYE from them does
		c := h.p.call
		c.stopAudio()
		c.report("ended", "the other side hung up")
		h.p.call = nil
	})
	r = h.await(r.ID, func(r callReport) bool { return r.Status == "ended" })
	if r.Stage != "waiting" || r.Detail != "the other side hung up" {
		t.Fatalf("ended %+v", r)
	}
	if n := nextPush(t, ann); n.Kind != "hungup" || n.Tag != "placed-"+r.ID {
		t.Fatalf("told %+v", n)
	}
	// Logged, though it may have begun and ended between two of the phone's ticks.
	if r, _ = h.call("get_call", map[string]any{"id": r.ID, "wait_seconds": 10}); r.LogID == 0 {
		t.Fatalf("not logged: %+v", r)
	}
}

// fakeScreener is a Gemini that, once it hears audio, speaks (which the
// line must never carry) and then does what it's told: call a function, or
// with "", nothing. ended is closed when the session ends.
func fakeScreener(t *testing.T, function, args string, gate chan struct{}) (url string, setup chan string, ended chan struct{}) {
	t.Helper()
	setup, ended = make(chan string, 4), make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { ended <- struct{}{} }()
		defer c.CloseNow()
		ctx := r.Context()
		read := func() string {
			_, b, err := c.Read(ctx)
			if err != nil {
				return ""
			}
			return string(b)
		}
		write := func(s string) { _ = c.Write(ctx, websocket.MessageBinary, []byte(s)) }
		setup <- read()
		write(`{"setupComplete":{}}`)
		if !strings.Contains(read(), "audio/pcm;rate=16000") {
			return
		}
		write(`{"serverContent":{"inputTranscription":{"text":"Hello?"}}}`)
		write(`{"serverContent":{"outputTranscription":{"text":"Hi"},"modelTurn":{"parts":[{"inlineData":{"data":"` +
			base64.StdEncoding.EncodeToString(tone(24000, 500, 1)) + `"}}]}}}`)
		if gate != nil {
			<-gate
		}
		if function != "" {
			write(`{"toolCall":{"functionCalls":[{"id":"1","name":"` + function + `","args":` + args + `}]}}`)
		}
		for read() != "" {
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), setup, ended
}

// tone is seconds of 16-bit PCM at rate, at hz.
func tone(rate, hz int, seconds float64) []byte {
	n := int(float64(rate) * seconds)
	pcm := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(10000*math.Sin(2*math.Pi*float64(hz)*float64(i)/float64(rate)))))
	}
	return pcm
}

// Screening, Gemini is never heard: it hands the call over once a person
// answers (or it can't tell in time), or hangs up on voicemail without
// telling the user.
func TestScreenedHandOver(t *testing.T) {
	t.Run("person", func(t *testing.T) {
		url, setup, ended := fakeScreener(t, "person_on_line", `{}`, nil)
		h := newHarness(t, url)
		ann, _ := pushSink(t) // and no hold recording: the line stays silent
		r, failed := h.call("place_call", map[string]any{"to": "03000000123", "mode": "screened_hand_over", "task": "Press 2 for sales"})
		if failed != "" {
			t.Fatalf("place_call: %q", failed)
		}
		s := <-setup
		if !strings.Contains(s, "Press 2 for sales") || !strings.Contains(s, "person_on_line") || strings.Contains(s, "Say hello") {
			t.Fatalf("setup %s", s)
		}
		// Answered by a person, not just picked up.
		r, _ = h.call("get_call", map[string]any{"id": r.ID, "until": "answered", "wait_seconds": 20})
		if r.Stage != "waiting" {
			t.Fatalf("until answered: %+v", r)
		}
		if n := nextPush(t, ann); n.Kind != "pickedup" {
			t.Fatalf("told %+v", n)
		}
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal("the Gemini session carried on after the hand-over")
		}
		if n := h.callee.got.Load(); n != 0 {
			t.Fatalf("the callee heard %d frames: Gemini spoke on the line", n)
		}
		if strings.Join(r.Transcript, "|") != "them: Hello?" {
			t.Fatalf("transcript %q", r.Transcript)
		}
		h.call("end_call", map[string]any{"id": r.ID})
	})

	t.Run("voicemail", func(t *testing.T) {
		url, _, _ := fakeScreener(t, "hang_up", `{"outcome":"voicemail"}`, nil)
		h := newHarness(t, url)
		ann, _ := pushSink(t)
		r, _ := h.call("place_call", map[string]any{"to": "03000000123", "mode": "screened_hand_over"})
		r = h.await(r.ID, func(r callReport) bool { return r.Status == "ended" })
		if r.Outcome != "voicemail" || r.Stage != "" {
			t.Fatalf("ended %+v", r)
		}
		// Logged with the voice AI that screened it, which keeps no transcript.
		r, _ = h.call("get_call", map[string]any{"id": r.ID, "wait_seconds": 10})
		var cl callLog
		if h.tool("get_call_log", map[string]any{"filters": []string{"screened_hand_over"}}, &cl) != "" || len(cl.Calls) != 1 || cl.Calls[0].ID != r.LogID ||
			cl.Calls[0].VoiceAI != voiceName || cl.Calls[0].Transcript {
			t.Fatalf("logged %+v, log ID %d", cl, r.LogID)
		}
		select {
		case n := <-ann:
			t.Fatalf("told %+v about voicemail", n)
		case <-time.After(300 * time.Millisecond):
		}
	})

	t.Run("undecided", func(t *testing.T) {
		old := screenFor
		t.Cleanup(func() { screenFor = old })
		screenFor = 500 * time.Millisecond
		url, _, _ := fakeScreener(t, "", "", nil)
		h := newHarness(t, url)
		r, _ := h.call("place_call", map[string]any{"to": "03000000123", "mode": "screened_hand_over"})
		h.await(r.ID, func(r callReport) bool { return r.Stage == "waiting" })
		h.call("end_call", map[string]any{"id": r.ID})
	})

	t.Run("listening", func(t *testing.T) {
		// The screener decides once the page is listening.
		gate := make(chan struct{})
		url, _, _ := fakeScreener(t, "person_on_line", `{}`, gate)
		h := newHarness(t, url)
		ann, _ := pushSink(t)
		r, _ := h.call("place_call", map[string]any{"to": "03000000123", "mode": "screened_hand_over"})
		h.await(r.ID, func(r callReport) bool { return r.Status == "connected" })
		pc := h.placed()
		h.join(pc)
		close(gate)
		if pc.whoNow() != "screening" {
			t.Fatalf("joined while %s", pc.whoNow())
		}
		r = h.await(r.ID, func(r callReport) bool { return r.Stage == "joined" })
		if pc.whoNow() != "you" {
			t.Fatalf("handed to %s", pc.whoNow())
		}
		// A push from the subtest before may still arrive: only this call's count.
		for quiet := time.After(300 * time.Millisecond); ; {
			select {
			case n := <-ann:
				if n.Tag == "placed-"+pc.id {
					t.Fatalf("told %+v while listening", n)
				}
				continue
			case <-quiet:
			}
			break
		}
		h.call("end_call", map[string]any{"id": r.ID})
	})
}

// talker is a Gemini that talks for as long as the call lasts, and never
// hangs up. ended is closed when the session ends.
func talker(t *testing.T) (url string, ended chan struct{}) {
	t.Helper()
	ended = make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { ended <- struct{}{} }()
		defer c.CloseNow()
		ctx := r.Context()
		_, _, _ = c.Read(ctx)
		_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"setupComplete":{}}`))
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"serverContent":{"outputTranscription":{"text":"Is the table free?"},"modelTurn":{"parts":[{"inlineData":{"data":"`+
			base64.StdEncoding.EncodeToString(tone(24000, 500, 10))+`"}}]}}}`))
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), ended
}

// A page that joins Gemini's call hears both sides, but the call doesn't
// hear it, until the user takes the call over from Gemini.
func TestListenAndTakeOver(t *testing.T) {
	url, ended := talker(t)
	h := newHarness(t, url)
	r, failed := h.call("place_call", map[string]any{"to": "03000000123", "task": "Book a table"})
	if failed != "" {
		t.Fatalf("place_call: %q", failed)
	}
	h.await(r.ID, func(r callReport) bool { return r.Status == "connected" })
	pc := h.placed()
	if s := h.line(); s.Who != "ai" || s.Voice != voiceName || s.Sub != "u1" {
		t.Fatalf("line %+v", s)
	}
	page := h.join(pc)
	if pc.whoNow() != "ai" || page.last() != nil {
		t.Fatalf("joining gave the call to %s, page told %v", pc.whoNow(), page.last())
	}
	if cur := pc.live.current(); cur["who"] != "ai" || cur["voice"] != voiceName || cur["recording"] != true {
		t.Fatalf("current %v", cur)
	}
	go speak(pc, 0x2A, 400*time.Millisecond)
	if n := heard(pc, 400*time.Millisecond); n < 10 {
		t.Fatalf("the page heard %d frames listening in", n)
	}
	if n := h.callee.count(0x2A); n != 0 {
		t.Fatalf("the callee heard %d frames from a page listening in", n)
	}

	if !pc.takeOver() {
		t.Fatal("couldn't take over")
	}
	if got := page.last(); got["type"] != "who" || got["who"] != "you" {
		t.Fatalf("page told %v", got)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the Gemini session carried on after the take-over")
	}
	speak(pc, 0x2A, 300*time.Millisecond)
	if n := h.callee.count(0x2A); n < 8 {
		t.Fatalf("the callee heard %d frames from the page after the take-over", n)
	}
	r = h.await(r.ID, func(r callReport) bool { return r.Stage == "taken-over" })
	if r.Status != "connected" || len(r.Transcript) == 0 {
		t.Fatalf("taken over %+v", r)
	}
	if pc.takeOver() {
		t.Fatal("took over twice")
	}
	h.call("end_call", map[string]any{"id": r.ID})
	h.await(r.ID, func(r callReport) bool { return r.Status == "ended" })
}
