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
	if ws.rejoin(bob, newFakePage().link, "phone") != nil {
		t.Fatal("Bob rejoined Ann's call")
	}
	if code, _ := current(ann, "laptop"); code != http.StatusNoContent {
		t.Fatalf("Ann's laptop sees her phone's call: %d", code)
	}
	if ws.rejoin(ann, newFakePage().link, "laptop") != nil {
		t.Fatal("Ann's laptop took her phone's call")
	}
	if ws.rejoin(ann, newFakePage().link, "") != nil {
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
	if ws.rejoin(ann, second.link, "phone") != l || !l.bridge.attached.Load() {
		t.Fatal("couldn't rejoin")
	}
	third := newFakePage()
	if ws.rejoin(ann, third.link, "phone") != l {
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

	// Once the call ends, there's nothing to come back to.
	l.notify("ended", "hung up")
	if code, _ := current(ann, "phone"); code != http.StatusNoContent {
		t.Fatalf("ended call still current: %d", code)
	}
	if ws.rejoin(ann, newFakePage().link, "phone") != nil {
		t.Fatal("rejoined an ended call")
	}
}
