package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// A call with nothing connecting it to a browser, no page and no WebRTC
// audio, ends only once that has lasted rejoinWithin.
func TestBridgeWaitsForAPage(t *testing.T) {
	old := rejoinWithin
	t.Cleanup(func() { rejoinWithin = old })
	rejoinWithin = 50 * time.Millisecond

	b := newBridge()
	b.attached.Store(true)
	if b.Finished() {
		t.Fatal("finished with a page attached")
	}
	b.attached.Store(false)
	if b.Finished() {
		t.Fatal("finished as soon as the page left")
	}
	time.Sleep(30 * time.Millisecond)
	b.attached.Store(true) // a page came back in time
	if b.Finished() {
		t.Fatal("finished with a page back")
	}
	b.attached.Store(false)
	b.Finished()
	time.Sleep(30 * time.Millisecond)
	if b.Finished() {
		t.Fatal("the wait didn't start again when the page left again")
	}
	time.Sleep(30 * time.Millisecond)
	if !b.Finished() {
		t.Fatal("not finished after rejoinWithin with nothing attached")
	}

	// No page, but the call's WebRTC audio flows: it carries on, however
	// long that lasts.
	b = newBridge()
	link := &rtcLink{}
	link.up.Store(true)
	b.rtc.Store(link)
	for range 4 {
		if b.Finished() {
			t.Fatal("finished while the audio was flowing")
		}
		time.Sleep(30 * time.Millisecond)
	}
	link.up.Store(false) // the audio stops too: the wait starts then
	b.Finished()
	time.Sleep(60 * time.Millisecond)
	if !b.Finished() {
		t.Fatal("not finished after the audio stopped for rejoinWithin")
	}
}

// fakePage records what a call sends a page.
type fakePage struct {
	mu     sync.Mutex
	sent   []map[string]string
	closed bool
	link   *pageLink
}

func newFakePage() *fakePage {
	f := &fakePage{}
	f.link = &pageLink{
		send: func(v map[string]string) {
			f.mu.Lock()
			f.sent = append(f.sent, v)
			f.mu.Unlock()
		},
		close: func() {
			f.mu.Lock()
			f.closed = true
			f.mu.Unlock()
		},
	}
	return f
}

func (f *fakePage) last() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return nil
	}
	return f.sent[len(f.sent)-1]
}

func TestRejoinCall(t *testing.T) {
	ws := &webServer{}
	ann := &session{Sub: "ann", Name: "Ann"}
	bob := &session{Sub: "bob", Name: "Bob"}
	current := func(s *session, device string) (int, map[string]any) {
		w := httptest.NewRecorder()
		ws.currentCall(w, httptest.NewRequest("GET", "/api/call/current?device="+device, nil), s)
		var v map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}

	first := newFakePage()
	l := ws.startLive(ann, first.link, newBridge(), "phone", "03000000123", false)
	l.notify("connected", "")
	if got := first.last(); got["state"] != "connected" {
		t.Fatalf("page told %v", got)
	}

	// The page goes: the call carries on, and only Ann's phone can come
	// back to it.
	l.detach(first.link)
	if l.bridge.attached.Load() {
		t.Fatal("still attached after the page left")
	}
	if code, _ := current(bob, "phone"); code != http.StatusNoContent {
		t.Fatalf("Bob sees Ann's call: %d", code)
	}
	if ws.rejoin(bob, newFakePage().link, "phone", false) != nil {
		t.Fatal("Bob rejoined Ann's call")
	}
	if code, _ := current(ann, "laptop"); code != http.StatusNoContent {
		t.Fatalf("Ann's laptop sees her phone's call: %d", code)
	}
	if ws.rejoin(ann, newFakePage().link, "laptop", false) != nil {
		t.Fatal("Ann's laptop took her phone's call")
	}
	if ws.rejoin(ann, newFakePage().link, "", false) != nil {
		t.Fatal("a page with no device ID rejoined")
	}
	code, cur := current(ann, "phone")
	if code != http.StatusOK || cur["state"] != "connected" || cur["number"] != "03000000123" || cur["incoming"] != false || cur["attached"] != false {
		t.Fatalf("current call: %d %v", code, cur)
	}
	if _, ok := cur["elapsed"].(float64); !ok {
		t.Fatalf("no elapsed time: %v", cur)
	}

	// A reloaded page rejoins; then another window of the same browser.
	second := newFakePage()
	if ws.rejoin(ann, second.link, "phone", false) != l || !l.bridge.attached.Load() {
		t.Fatal("couldn't rejoin")
	}
	third := newFakePage()
	if ws.rejoin(ann, third.link, "phone", false) != l {
		t.Fatal("another window couldn't take the call over")
	}
	if got := second.last(); got["state"] != "ended" || got["detail"] != "moved to another window" || !second.closed {
		t.Fatalf("the page it moved from was told %v, closed %v", got, second.closed)
	}
	l.detach(second.link) // the old page's socket closing
	if !l.bridge.attached.Load() {
		t.Fatal("the old page leaving detached the new one")
	}
	l.notify("ringing", "") // reports go to the page attached now
	if got := third.last(); got["state"] != "ringing" {
		t.Fatalf("new page told %v", got)
	}

	// Ann moves the call to her laptop. Bob can't take it; the phone is told
	// it moved, and can only take it back.
	if code, _ := current(bob, "laptop&take=1"); code != http.StatusNoContent {
		t.Fatalf("Bob sees Ann's call to take: %d", code)
	}
	if ws.rejoin(bob, newFakePage().link, "laptop", true) != nil {
		t.Fatal("Bob took Ann's call")
	}
	if code, _ := current(ann, "laptop&take=1"); code != http.StatusOK {
		t.Fatalf("Ann's laptop can't see her call to take: %d", code)
	}
	laptop := newFakePage()
	if ws.rejoin(ann, laptop.link, "laptop", true) != l {
		t.Fatal("Ann couldn't move the call to her laptop")
	}
	if got := third.last(); got["detail"] != "moved to another device" || !third.closed {
		t.Fatalf("the phone was told %v, closed %v", got, third.closed)
	}
	if ws.rejoin(ann, newFakePage().link, "phone", false) != nil {
		t.Fatal("the phone rejoined a call that moved off it")
	}
	if code, _ := current(ann, "laptop"); code != http.StatusOK {
		t.Fatalf("the laptop can't rejoin its call after a reload: %d", code)
	}
	l.notify("connected", "")
	if got := laptop.last(); got["state"] != "connected" {
		t.Fatalf("laptop told %v", got)
	}

	// Once the call ends, there's nothing to come back to.
	l.notify("ended", "hung up")
	if code, _ := current(ann, "phone"); code != http.StatusNoContent {
		t.Fatalf("ended call still current: %d", code)
	}
	if ws.rejoin(ann, newFakePage().link, "phone", false) != nil {
		t.Fatal("rejoined an ended call")
	}
}

func TestRecordBeforeAnswer(t *testing.T) {
	p := &Phone{cmds: make(chan func(), 16)}
	go func() {
		for f := range p.cmds {
			f()
		}
	}()
	defer close(p.cmds)
	ws := &webServer{phone: p}
	page := newFakePage()
	l := ws.startLive(&session{Sub: "ann", Name: "Ann"}, page.link, newBridge(), "phone", "03000000123", false)

	// An outgoing call still ringing: recording is set to begin on the answer.
	out := &Call{outgoing: true, state: "early"}
	p.call, l.call = out, out
	l.record(true)
	if out.recordFrom != "03000000123" {
		t.Fatalf("recordFrom %q", out.recordFrom)
	}
	if got := page.last(); got["type"] != "recording" || got["on"] != "true" {
		t.Fatalf("page told %v", got)
	}
	if cur := l.current(); cur["recording"] != true {
		t.Fatalf("current %v", cur)
	}
	l.record(false)
	if out.recordFrom != "" || page.last()["on"] != "false" {
		t.Fatalf("still set to record: %q, page told %v", out.recordFrom, page.last())
	}

	// An incoming call not yet answered can't be set to record.
	in := &Call{state: "ringing"}
	p.call, l.call = in, in
	before := len(page.sent)
	l.record(true)
	if in.recordFrom != "" || len(page.sent) != before {
		t.Fatalf("incoming call set to record: %q, page told %v", in.recordFrom, page.last())
	}
}

// A call dialled from the app tells its user's devices when it's picked up
// if its page is off screen or gone, as its user went elsewhere while it
// rang, and takes that back when it ends. With the page on screen, nobody
// needs telling. Incoming calls and calls placed over MCP have their own words.
func TestDialledCallPickedUp(t *testing.T) {
	setupDirs(t)
	ann, bob := pushSink(t)
	ws := &webServer{}
	u1 := &session{Sub: "u1", Name: "Ann"}
	quiet := func(what string) {
		t.Helper()
		select {
		case n := <-ann:
			t.Fatalf("%s: told %+v", what, n)
		case <-time.After(300 * time.Millisecond):
		}
	}
	dial := func() (*liveCall, *fakePage) {
		page := newFakePage()
		l := ws.startLive(u1, page.link, newBridge(), "phone", "03000000123", false)
		l.notify("ringing", "")
		return l, page
	}

	// The page on screen.
	l, _ := dial()
	l.notify("connected", "")
	l.notify("ended", "")
	quiet("page on screen")

	// The page off screen, and another page of the browser's, not the one
	// on the call, saying it's on screen.
	l, page := dial()
	l.setHidden(page.link, true)
	l.setHidden(newFakePage().link, false)
	l.notify("connected", "")
	l.notify("connected", "") // said again: no second notification
	if n := nextPush(t, ann); n.Kind != "dialanswered" || n.Tag != "dial" || n.Number != "03000000123" {
		t.Fatalf("picked up: %+v", n)
	}
	l.notify("ended", "")
	l.notify("ended", "")
	if n := nextPush(t, ann); n.Kind != "dialended" || n.Tag != "dial" {
		t.Fatalf("ended: %+v", n)
	}

	// The page gone.
	l, page = dial()
	l.detach(page.link)
	l.notify("connected", "")
	if n := nextPush(t, ann); n.Kind != "dialanswered" {
		t.Fatalf("page gone: %+v", n)
	}
	l.notify("ended", "")
	nextPush(t, ann)

	in := ws.startLive(u1, newFakePage().link, newBridge(), "phone", "03000000123", true)
	in.setHidden(in.page, true)
	in.notify("connected", "")
	in.notify("ended", "")
	unanswered, page := dial()
	unanswered.setHidden(page.link, true)
	unanswered.notify("ended", "not answered")
	quiet("incoming or unanswered")
	if n := bob.Load(); n != 0 {
		t.Fatalf("Bob's device got %d notifications of Ann's calls", n)
	}
}
