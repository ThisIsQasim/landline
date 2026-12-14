package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A tone the line carries survives the resampling; one above its range is
// filtered out rather than folded back.
func TestDownsample(t *testing.T) {
	level := func(hz float64, chunk int) float64 {
		var d downsampler
		pcm := make([]byte, 2*24000)
		for i := range 24000 {
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(10000*math.Sin(2*math.Pi*hz*float64(i)/24000))))
		}
		var out []byte
		for i := 0; i < len(pcm); i += chunk {
			out = append(out, d.alaw8k(pcm[i:min(i+chunk, len(pcm))])...)
		}
		if len(out) != 8000 {
			t.Fatalf("%d samples from a second, in chunks of %d", len(out), chunk)
		}
		sum := 0.0
		for _, a := range out {
			sum += float64(alawToLinear(a)) * float64(alawToLinear(a))
		}
		return math.Sqrt(sum / float64(len(out)))
	}
	for _, chunk := range []int{48000, 961} { // whole, and splitting samples
		if got := level(1000, chunk); got < 6500 || got > 7500 {
			t.Errorf("1 kHz comes out at %.0f, want about 7071", got)
		}
		if got := level(6000, chunk); got > 200 {
			t.Errorf("6 kHz comes out at %.0f, want it gone", got)
		}
	}
}

// fakeCallee is a network and the person on it: it answers any INVITE, sends
// audio, and counts what it's sent.
func fakeCallee(t *testing.T) (addr *net.UDPAddr, got *atomic.Int64, bye chan struct{}) {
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
	got, bye = new(atomic.Int64), make(chan struct{}, 4)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := rtp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n > 12 && buf[12] != 0xD5 {
				got.Add(1) // something other than silence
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
				body = fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP 8\r\n", udpPort(rtp))
			}
			if m.Method == "BYE" {
				bye <- struct{}{}
			}
			resp := fmt.Sprintf("SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=c\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Length: %d\r\n\r\n%s",
				m.Get("via"), m.Get("from"), m.Get("to"), m.Get("call-id"), m.Get("cseq"), len(body), body)
			_, _ = sipConn.WriteToUDP([]byte(resp), from)
		}
	}()
	return sipConn.LocalAddr().(*net.UDPAddr), got, bye
}

// fakeGemini takes a session through setup, then once it hears audio, says
// something and hangs up.
func fakeGemini(t *testing.T) (url string, setup chan string) {
	t.Helper()
	setup = make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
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
		tone := make([]byte, 24000) // half a second
		for i := range 12000 {
			binary.LittleEndian.PutUint16(tone[2*i:], uint16(int16(10000*math.Sin(2*math.Pi*500*float64(i)/24000))))
		}
		write(`{"serverContent":{"inputTranscription":{"text":"Hello?"}}}`)
		write(`{"serverContent":{"outputTranscription":{"text":"Is the table "},"modelTurn":{"parts":[{"inlineData":{"data":"` +
			base64.StdEncoding.EncodeToString(tone) + `"}}]}}}`)
		write(`{"serverContent":{"outputTranscription":{"text":"free?"}}}`)
		write(`{"toolCall":{"functionCalls":[{"id":"1","name":"hang_up","args":{"outcome":"booked for 8"}}]}}`)
		for read() != "" {
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), setup
}

func accessToken(t *testing.T, f *fakeOIDC, aud string, exp time.Duration) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signed := enc(map[string]string{"alg": "RS256", "kid": "k1"}) + "." + enc(map[string]any{
		"iss": f.srv.URL + "/app/", "sub": "u1", "aud": aud, "name": "Ann", "exp": time.Now().Add(exp).Unix()})
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(nil, f.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func TestCallOverMCP(t *testing.T) {
	p, _ := testPhone(t, 0)
	p.call = nil
	proxy, heard, bye := fakeCallee(t)
	p.proxy, p.user = proxy, "u"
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

	f := newFakeOIDC(t, "Ann")
	gemini, setup := fakeGemini(t)
	old := [4]string{geminiURL, geminiKey, mcpClientID, mcpIssuer}
	t.Cleanup(func() { geminiURL, geminiKey, mcpClientID, mcpIssuer = old[0], old[1], old[2], old[3] })
	geminiURL, geminiKey, mcpClientID, mcpIssuer = gemini, "k", "agent", f.srv.URL+"/app/"
	ui := httptest.NewServer(nil)
	defer ui.Close()
	setupWeb(t, f, ui, p)

	// Without a token, or with one for someone else, there's only a pointer
	// to where to sign in.
	for _, token := range []string{"", accessToken(t, f, "phone", time.Hour), accessToken(t, f, "agent", -time.Minute)} {
		req, _ := http.NewRequest(http.MethodPost, ui.URL+"/mcp", strings.NewReader("{}"))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized ||
			!strings.Contains(resp.Header.Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/mcp") {
			t.Fatalf("token %.10q: %s %q", token, resp.Status, resp.Header.Get("WWW-Authenticate"))
		}
	}
	var meta struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	if code := getJSON(t, http.DefaultClient, ui.URL+"/.well-known/oauth-protected-resource/mcp", &meta); code != 200 ||
		meta.Resource != ui.URL+"/mcp" || len(meta.Servers) != 1 || meta.Servers[0] != mcpIssuer {
		t.Fatalf("metadata %d %+v", code, meta)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ui.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer(accessToken(t, f, "agent", time.Hour))}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args map[string]any) (r aiReport, failed string) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			return r, res.Content[0].(*mcp.TextContent).Text
		}
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		return r, ""
	}

	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	var cards []contact
	err = parseVCards(strings.NewReader("BEGIN:VCARD\nVERSION:3.0\nFN:Ann Doe\nTEL;TYPE=CELL:0300 0000111\n"+
		"item1.X-ABRELATEDNAMES;type=pref:Sam Doe\nitem1.X-ABLabel:_$!<Brother>!$_\nEND:VCARD\n"+
		"BEGIN:VCARD\nVERSION:3.0\nFN:Sam Doe\nTEL;TYPE=CELL:0300 0000222\nTEL;TYPE=HOME:042 0000222\nEND:VCARD\n"),
		func(c contact) { cards = append(cards, c) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := saveContacts(d, "u1", cards); err != nil {
		t.Fatal(err)
	}
	search := func(query string) string {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "find_contacts", Arguments: map[string]any{"query": query}})
		if err != nil || res.IsError {
			t.Fatalf("find_contacts: %v %+v", err, res)
		}
		b, _ := json.Marshal(res.StructuredContent)
		return string(b)
	}
	if got := search("Brother"); !strings.Contains(got, `"Ann Doe"`) || !strings.Contains(got, `"brother: Sam Doe"`) {
		t.Fatalf("by relationship: %s", got)
	}
	var found foundContacts
	if err := json.Unmarshal([]byte(search("sam doe")), &found); err != nil || found.You != "Ann" {
		t.Fatalf("by name: %v %+v", err, found)
	}
	// Sam's own card, and Ann's, which names them.
	if len(found.Contacts) != 2 || found.Contacts[1].Name != "Sam Doe" || len(found.Contacts[1].Numbers) != 2 {
		t.Fatalf("by name: %+v", found.Contacts)
	}

	if _, failed := call("place_call", map[string]any{"to": "Nobody", "task": "x"}); !strings.Contains(failed, "no contact") {
		t.Fatalf("unknown contact: %q", failed)
	}
	r, failed := call("place_call", map[string]any{"to": "0300 0000123", "task": "Book a table for 8"})
	if failed != "" || r.Number != "03000000123" {
		t.Fatalf("place_call: %+v %q", r, failed)
	}
	if s := <-setup; !strings.Contains(s, "Book a table for 8") || !strings.Contains(s, `"models/`+geminiModel+`"`) {
		t.Fatalf("setup %s", s)
	}
	if _, failed := call("place_call", map[string]any{"to": "03000000123", "task": "x"}); !strings.Contains(failed, "in progress") {
		t.Fatalf("second call: %q", failed)
	}
	r, failed = call("get_call", map[string]any{"id": r.ID, "wait_seconds": 20})
	if failed != "" || r.Status != "ended" || r.Outcome != "booked for 8" ||
		strings.Join(r.Transcript, "|") != "them: Hello?|you: Is the table free?" {
		t.Fatalf("get_call: %+v %q", r, failed)
	}
	select {
	case <-bye:
	case <-time.After(time.Second):
		t.Fatal("no BYE")
	}
	if n := heard.Load(); n < 20 {
		t.Errorf("the callee heard %d packets of Gemini's half second, want about 25", n)
	}
	var log []callRecord
	for range 20 {
		if log = readCallLog(5, 0, 0); len(log) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(log) != 1 || log[0].User != "Ann" || log[0].Result != "answered" || len(log[0].Recordings) != 1 {
		t.Fatalf("call log %+v", log)
	}
}

// Against the real Gemini Live API, when GEMINI_API_KEY is set: the session
// sets up, and speaks when told the call was answered.
func TestGeminiLive(t *testing.T) {
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
	old := geminiKey
	t.Cleanup(func() { geminiKey = old })
	geminiKey = key
	if m := os.Getenv("GEMINI_MODEL"); m != "" {
		geminiModel = m
	}
	a, err := newAICall("Ask what time the shop closes.", "")
	if err != nil {
		t.Fatal(err)
	}
	defer a.abandon()
	a.phone = &Phone{}
	go a.run()
	a.notify("connected", "")
	for range 300 {
		time.Sleep(100 * time.Millisecond)
		a.mu.Lock()
		n, said, broken := len(a.out), len(a.transcript), a.broken
		a.mu.Unlock()
		if broken {
			t.Fatal("session lost")
		}
		if n > 8000 && said > 0 {
			time.Sleep(2 * time.Second)
			t.Logf("%+v", a.report())
			return
		}
	}
	t.Fatalf("nothing said in 30s: %+v", a.report())
}

func TestResolve(t *testing.T) {
	setupDirs(t)
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	list := []contact{{Name: "Álvaro Pérez", Number: "+92 300 0000123"}, {Name: "Ali", Number: "0300.0000456"}}
	for i := range 25 {
		list = append(list, contact{Name: fmt.Sprintf("Abu Ali %02d", i), Number: fmt.Sprintf("0301 00000%02d", i)})
	}
	if _, err := saveContacts(d, "u1", list); err != nil {
		t.Fatal(err)
	}
	for to, want := range map[string]string{
		"álvaro":             "03000000123",
		"ali":                "03000000456", // the full name, among many that contain it
		"+92 (300) 000-0789": "03000000789",
		"0092 300 0000789":   "03000000789",
		"‪0300.0000789":      "03000000789",
		"+34 600 000 000":    "+34600000000",
	} {
		if got, _, err := resolve("u1", to); got != want {
			t.Errorf("%q: %q %v, want %q", to, got, err, want)
		}
	}
}
