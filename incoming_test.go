package main

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testPhone is a phone on localhost with an incoming call ringing, its SIP
// replies going to a socket nobody reads.
func testPhone(t *testing.T, watchers int32) (*Phone, *Call) {
	t.Helper()
	setupDirs(t)
	oldIP, oldSrc, oldMin, oldMax := localIP, sourceIP, rtpMin, rtpMax
	t.Cleanup(func() { localIP, sourceIP, rtpMin, rtpMax = oldIP, oldSrc, oldMin, oldMax })
	localIP, sourceIP = "127.0.0.1", "127.0.0.1"
	rtpMin, rtpMax = 42000, 42999

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sink, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); sink.Close() })

	p := &Phone{conn: conn, contact: "<sip:me@127.0.0.1>", ringFor: 3 * time.Second}
	p.watchers.Store(watchers)
	m, err := parseMsg([]byte(strings.ReplaceAll(testInvite, "10.9.9.9", "127.0.0.1")))
	if err != nil {
		t.Fatal(err)
	}
	p.onInvite(m, sink.LocalAddr().(*net.UDPAddr), nil)
	if p.call == nil {
		t.Fatal("no call after INVITE")
	}
	t.Cleanup(func() {
		if p.call != nil {
			p.call.stopAudio()
		}
	})
	return p, p.call
}

func TestRingsLongerWithPageOpen(t *testing.T) {
	_, c := testPhone(t, 0)
	if d := time.Until(c.answerAt); d > 3*time.Second {
		t.Fatalf("no page open: voicemail answers in %s, want 3s", d)
	}
	_, c = testPhone(t, 1)
	if d := time.Until(c.answerAt); d < 19*time.Second {
		t.Fatalf("page open: voicemail answers in %s, want 20s", d)
	}
}

func TestAnswerFromWeb(t *testing.T) {
	p, c := testPhone(t, 1)
	if s := p.lineNow(); s.State != "ringing" || s.Number != "anonymous" || s.ID != "abc@x" {
		t.Fatalf("line %+v", s)
	}
	var events []string
	notify := func(state, detail string) { events = append(events, state) }
	b := newBridge()
	got, err := p.pickUp(b, notify, "Ann")
	if err != nil || got != c {
		t.Fatalf("pickUp: %v", err)
	}
	if c.state != "answered" || c.flow != Flow(b) || c.media == nil {
		t.Fatalf("call state %q, flow %T", c.state, c.flow)
	}
	if len(events) != 1 || events[0] != "connected" {
		t.Fatalf("events %v", events)
	}
	if s := p.lineNow(); s.State != "answered" || s.User != "Ann" || time.Since(time.UnixMilli(s.Talk)) > time.Second {
		t.Fatalf("line %+v", s)
	}
	if _, err := p.pickUp(newBridge(), nil, "Bob"); err == nil || !strings.Contains(err.Error(), "Ann already answered") {
		t.Fatalf("second pickUp: %v", err)
	}
	if r := recordFor(c, time.Now()); r.Result != "answered" || r.User != "Ann" || r.Direction != "in" {
		t.Fatalf("log record %+v", r)
	}
}

func TestTakeOverFromVoicemail(t *testing.T) {
	p, c := testPhone(t, 0)
	p.answer(c) // the voicemail answers, as tick does when the ring time is up
	vm, ok := c.flow.(*Voicemail)
	if !ok {
		t.Fatalf("flow %T, want the voicemail", c.flow)
	}
	if s := p.lineNow(); s.State != "voicemail" {
		t.Fatalf("line %+v", s)
	}
	vm.state, vm.rec = stRecording, make([]byte, 8000*5) // mid-message
	b := newBridge()
	if _, err := p.pickUp(b, nil, "Ann"); err != nil {
		t.Fatal(err)
	}
	c.media.mu.Lock()
	flow := c.media.flow
	c.media.mu.Unlock()
	if flow != Flow(b) {
		t.Fatalf("media still plays %T", flow)
	}
	// The talk starts when Ann picks up, not when the voicemail answered.
	if s := p.lineNow(); s.State != "answered" || s.Talk != c.talkAt.UnixMilli() || c.talkAt.Before(c.connectedAt) {
		t.Fatalf("line %+v", s)
	}
	c.stopAudio() // must not save the voicemail's half-recorded message
	if vm.saved != "" {
		t.Fatalf("dropped message was saved as %s", vm.saved)
	}
	if r := recordFor(c, time.Now()); r.Result != "answered" || r.Message != "" {
		t.Fatalf("log record %+v", r)
	}
}

func TestSendToVoicemail(t *testing.T) {
	p, c := testPhone(t, 1)
	p.sendToVoicemail("Ann")
	if time.Until(c.answerAt) > 0 {
		t.Fatal("the voicemail doesn't answer now")
	}
	p.tick()
	if _, ok := c.flow.(*Voicemail); !ok || c.state != "answered" {
		t.Fatalf("state %q, flow %T", c.state, c.flow)
	}
	if _, err := p.pickUp(newBridge(), nil, "Ann"); err != nil {
		t.Fatalf("can't take it over afterwards: %v", err)
	}
}

func TestLineStream(t *testing.T) {
	f := newFakeOIDC(t, "Ann")
	ui := httptest.NewServer(nil)
	defer ui.Close()
	p := &Phone{}
	setupWeb(t, f, ui, p)
	client := signIn(t, ui)

	resp, err := client.Get(ui.URL + "/api/line")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	events := make(chan lineState)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		event := ""
		for sc.Scan() {
			if e, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				event = e
				continue
			}
			if sc.Text() == "" {
				event = ""
			}
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok && event == "" {
				var s lineState
				_ = json.Unmarshal([]byte(data), &s)
				events <- s
			}
		}
		close(events)
	}()
	next := func() lineState {
		t.Helper()
		select {
		case s := <-events:
			return s
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
		return lineState{}
	}
	if s := next(); s.State != "idle" {
		t.Fatalf("first event %+v", s)
	}
	deadline := time.Now().Add(5 * time.Second)
	for p.watchers.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if p.watchers.Load() != 1 {
		t.Fatalf("watchers %d, want 1", p.watchers.Load())
	}
	p.onLine(lineState{ID: "x", State: "ringing", Number: "03000000123"})
	if s := next(); s.State != "ringing" || s.Number != "03000000123" {
		t.Fatalf("ringing event %+v", s)
	}

	// Pages need a signed-in session.
	r2, err := ui.Client().Get(ui.URL + "/api/line")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != 401 {
		t.Fatalf("signed out: %d, want 401", r2.StatusCode)
	}
}

func TestRegistrationOnLine(t *testing.T) {
	var got []lineState
	p := &Phone{onLine: func(s lineState) { got = append(got, s) }}
	p.setRegistered(true)
	p.setRegistered(true) // no change, nothing to tell
	p.setRegistered(false)
	if len(got) != 2 {
		t.Fatalf("published %d states, want 2: %+v", len(got), got)
	}
	if got[0].SIP != "registered" || got[0].State != "idle" || got[0].Since == 0 {
		t.Fatalf("first %+v", got[0])
	}
	if got[1].SIP != "down" || got[1].Since < got[0].Since {
		t.Fatalf("second %+v", got[1])
	}
}

// A page that stops sending heartbeats stops counting as one that can
// answer, and its stream is closed.
func TestLineHeartbeat(t *testing.T) {
	defer func(b, s time.Duration) { lineBeat, lineStale = b, s }(lineBeat, lineStale)
	lineStale = 300 * time.Millisecond
	f := newFakeOIDC(t, "Ann")
	ui := httptest.NewServer(nil)
	defer ui.Close()
	p := &Phone{}
	setupWeb(t, f, ui, p)
	client := signIn(t, ui)

	resp, err := client.Get(ui.URL + "/api/line")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || sc.Text() != "retry: 1000" {
		t.Fatalf("first line %q, want the retry time", sc.Text())
	}
	if !sc.Scan() || sc.Text() != "event: id" || !sc.Scan() {
		t.Fatalf("second line %q, want the stream ID", sc.Text())
	}
	id, _ := strings.CutPrefix(sc.Text(), "data: ")
	if !sc.Scan() || sc.Text() != "" || !sc.Scan() || sc.Text() != "event: started" || !sc.Scan() || sc.Text() != "data: "+serverStarted || serverStarted == "" {
		t.Fatalf("got %q, want when the server started, %q", sc.Text(), serverStarted)
	}
	closed := make(chan struct{})
	go func() {
		for sc.Scan() {
		}
		close(closed)
	}()

	alive := func(id, origin string) int {
		req, _ := http.NewRequest(http.MethodPost, ui.URL+"/api/line/alive?id="+id, nil)
		req.Header.Set("Origin", origin)
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if code := alive(id, "https://evil.example"); code != http.StatusForbidden {
		t.Fatalf("heartbeat from another origin: %d", code)
	}
	if code := alive("nope", ui.URL); code != http.StatusNotFound {
		t.Fatalf("heartbeat for an unknown stream: %d", code)
	}
	// Beating, it stays connected well past lineStale.
	for i := 0; i < 8; i++ {
		if code := alive(id, ui.URL); code != http.StatusNoContent {
			t.Fatalf("heartbeat: %d", code)
		}
		time.Sleep(lineStale / 4)
	}
	if n := p.watchers.Load(); n != 1 {
		t.Fatalf("watchers %d while beating, want 1", n)
	}
	// Silent, it's dropped.
	select {
	case <-closed:
	case <-time.After(5 * lineStale):
		t.Fatal("stream still open after the page went quiet")
	}
	deadline := time.Now().Add(time.Second)
	for p.watchers.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := p.watchers.Load(); n != 0 {
		t.Fatalf("watchers %d after the page went quiet, want 0", n)
	}
	if code := alive(id, ui.URL); code != http.StatusNotFound {
		t.Fatalf("heartbeat for a closed stream: %d, want 404", code)
	}
}

// Open pages see a call placed from the web too: who's on it, and since when.
func TestLineShowsOutgoingCall(t *testing.T) {
	p := &Phone{registered: true}
	c := &Call{outgoing: true, state: "calling", callID: "out@x", number: "03000000123", user: "Ann", sub: "ann"}
	p.call = c
	if s := p.lineNow(); s.State != "calling" || s.Number != "03000000123" || s.User != "Ann" || s.Sub != "ann" || s.ID != "out@x" || s.Talk != 0 {
		t.Fatalf("calling: %+v", s)
	}
	c.state, c.connectedAt = "active", time.Now()
	if s := p.lineNow(); s.State != "calling" || s.Talk != c.connectedAt.UnixMilli() {
		t.Fatalf("connected: %+v", s)
	}
	c.state = "ended"
	if s := p.lineNow(); s.State != "idle" || s.User != "" || s.Talk != 0 {
		t.Fatalf("ended: %+v", s)
	}
}
