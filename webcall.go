package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// A call placed or answered from the web UI belongs to the browser it was
// placed or answered on, not to the page. A page attaches to it; a page that
// goes away (closed, reloaded, frozen by the phone, cut off) can come back
// to it from the same browser, and its user can move it to another of
// their devices. While the call's WebRTC audio flows it
// carries on without a page. With neither a page nor the audio, it waits
// rejoinWithin for one to come back before hanging up.

// rejoinWithin is how long a call waits for a page to come back while
// nothing connects it to the browser.
var rejoinWithin = time.Minute

// liveCall is the web UI's call.
type liveCall struct {
	ws     *webServer
	call   *Call
	bridge *Bridge
	sub    string // whose call it is
	name   string
	device string      // the browser it is on, which alone can rejoin it; its user can move it to another
	number string      // the other party, as the page shows it
	in     bool        // an incoming call
	placed *placedCall // a call placed over MCP, which Gemini may have

	mu        sync.Mutex
	page      *pageLink // the page attached now; nil while there's none
	recording bool      // the call is being recorded
	state     string    // the latest state reported
	detail    string
	connected time.Time
	pickedUp  bool // its user was told the other side picked up
	hidden    bool // the page attached isn't on screen
}

// pageLink is a page's WebSocket, as a call sees it.
type pageLink struct {
	send  func(map[string]string)
	close func()
}

// newLive sets up a page's call. It becomes the web UI's call once it's on
// the line: see setLive.
func (ws *webServer) newLive(s *session, page *pageLink, b *Bridge, device, number string, in bool) *liveCall {
	b.attached.Store(true)
	return &liveCall{ws: ws, bridge: b, sub: s.Sub, name: s.Name, device: device, number: number, in: in, page: page}
}

// startLive sets up a page's call and makes it the web UI's call at once.
func (ws *webServer) startLive(s *session, page *pageLink, b *Bridge, device, number string, in bool) *liveCall {
	l := ws.newLive(s, page, b, device, number, in)
	ws.setLive(l)
	return l
}

// setLive makes l the web UI's call, which pages rejoin and join. It's
// called on the phone's loop once l.call is on the line, so a call that
// didn't get the line never displaces the one that did.
func (ws *webServer) setLive(l *liveCall) {
	ws.liveMu.Lock()
	ws.live = l
	ws.liveMu.Unlock()
}

// newPlaced sets up a call placed over MCP as the web UI's, with no page
// attached: any page of its user's can join it, once it's on the line. A
// call Gemini carries out is recorded from the answer.
func (ws *webServer) newPlaced(p *placedCall) *liveCall {
	return &liveCall{ws: ws, bridge: p.bridge, sub: p.sub, name: p.user, number: p.number, placed: p,
		recording: p.mode == modeAI}
}

// notify takes the call's progress reports to the page attached, and
// remembers the latest for a page that attaches later.
func (l *liveCall) notify(state, detail string) {
	l.mu.Lock()
	l.state, l.detail = state, detail
	push := ""
	if state == "connected" && l.connected.IsZero() {
		l.connected = time.Now()
		// A call dialled from the app, its page gone or off screen: its user
		// went elsewhere while it rang. A call placed over MCP says so itself.
		if !l.in && l.placed == nil && (l.page == nil || l.hidden) {
			l.pickedUp, push = true, "dialanswered"
		}
	}
	if state == "ended" && l.pickedUp {
		l.pickedUp, push = false, "dialended" // takes the picked-up notification back
	}
	p := l.page
	l.mu.Unlock()
	if push != "" {
		ttl, urgency := 3600, "normal"
		if push == "dialanswered" {
			ttl, urgency = 60, "high"
		}
		queuePush(pushNote{Kind: push, Tag: "dial", Number: l.number, To: l.sub}, ttl, urgency)
	}
	if p != nil {
		p.send(map[string]string{"type": "state", "state": state, "detail": detail})
	}
	if state == "ended" {
		l.end()
	}
}

// setHidden notes whether page, if it's the one attached, is on screen.
func (l *liveCall) setHidden(page *pageLink, hidden bool) {
	l.mu.Lock()
	if l.page == page {
		l.hidden = hidden
	}
	l.mu.Unlock()
}

// sendPage sends to the page attached, if there is one.
func (l *liveCall) sendPage(v map[string]string) {
	l.mu.Lock()
	p := l.page
	l.mu.Unlock()
	if p != nil {
		p.send(v)
	}
}

// end lets the call go: its audio link closes and no page can rejoin it.
func (l *liveCall) end() {
	if link := l.bridge.rtc.Swap(nil); link != nil {
		link.close()
	}
	l.ws.liveMu.Lock()
	if l.ws.live == l {
		l.ws.live = nil
	}
	l.ws.liveMu.Unlock()
}

// detach notes that page has gone. The call carries on.
func (l *liveCall) detach(page *pageLink) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.page != page {
		return // another page took the call over
	}
	l.page = nil
	l.bridge.attached.Store(false)
	if l.state != "ended" {
		log.Printf("web: %s's page left the call; it carries on while its audio does, or for %.0fs", l.name, rejoinWithin.Seconds())
	}
}

// find returns the call s has going on device; with take, on any of their
// devices.
func (ws *webServer) find(s *session, device string, take bool) *liveCall {
	ws.liveMu.Lock()
	l := ws.live
	ws.liveMu.Unlock()
	if l == nil || l.sub != s.Sub || device == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !take && l.device != device {
		return nil
	}
	return l
}

// rejoin attaches page, on device, to the call s has going there: a page
// reloaded, or reconnecting. With take, the call comes over from another of
// their devices, and stays with this one. A page still attached is told the
// call moved, and let go: its connection may be dead without the server
// knowing yet.
func (ws *webServer) rejoin(s *session, page *pageLink, device string, take bool) *liveCall {
	l := ws.find(s, device, take)
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.state == "ended" {
		l.mu.Unlock()
		return nil
	}
	moved := "moved to another window"
	if l.device != device {
		moved = "moved to another device"
		l.device = device
	}
	old := l.page
	l.page = page
	l.bridge.attached.Store(true)
	l.mu.Unlock()
	if old != nil && old != page {
		old.send(map[string]string{"type": "state", "state": "ended", "detail": moved})
		old.close()
	}
	if moved == "moved to another device" {
		log.Printf("web: %s moved the call to another device", s.Name)
	} else {
		log.Printf("web: %s's page rejoined the call", s.Name)
	}
	return l
}

// current says where the call stands, for a page attaching to it.
func (l *liveCall) current() map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := map[string]any{"number": l.number, "state": l.state, "detail": l.detail, "incoming": l.in, "via": "websocket", "attached": l.page != nil}
	if l.bridge.viaRTC() {
		v["via"] = "webrtc"
	}
	v["recording"] = l.recording
	if l.placed != nil {
		v["who"], v["voice"] = l.placed.whoNow(), l.placed.voice()
	}
	if !l.connected.IsZero() {
		v["elapsed"] = time.Since(l.connected).Seconds()
	}
	return v
}

// currentCall tells a page whether its browser has a call going
// (?device=ID), so it can rejoin it; with take=1, whether its user has one
// on any device, to move here.
func (ws *webServer) currentCall(w http.ResponseWriter, r *http.Request, s *session) {
	q := r.URL.Query()
	l := ws.find(s, q.Get("device"), q.Get("take") == "1")
	if l == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cur := l.current()
	if cur["state"] == "ended" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, cur)
}

type callCommand struct {
	Type   string `json:"type"` // dial, answer, resume, hangup, key, record, takeover, visibility
	Number string `json:"number"`
	Key    string `json:"key"`
	Offer  string `json:"offer"`  // with dial, answer or resume: the browser's WebRTC offer
	Media  string `json:"media"`  // "webrtc": never fall back to the WebSocket
	Device string `json:"device"` // the browser's own ID, kept across reloads
	Take   bool   `json:"take"`   // with resume: move the call here from another of the user's devices
	On     bool   `json:"on"`     // with record: start or stop recording
	Hidden bool   `json:"hidden"` // with dial, answer, resume or visibility: the page isn't on screen
}

// call connects a page to a call over a WebSocket: JSON commands and events
// as text messages, audio as binary messages. The page dials, answers, or
// rejoins the call its browser already has.
func (ws *webServer) call(w http.ResponseWriter, r *http.Request, s *session) {
	if r.Header.Get("Origin") != ws.origin {
		http.Error(w, "bad origin", http.StatusForbidden)
		return
	}
	conn, err := wsUpgrade(w, r)
	if err != nil {
		return
	}
	defer conn.Close()

	events := make(chan string, 16)
	send := func(v map[string]string) {
		b, _ := json.Marshal(v)
		select {
		case events <- string(b):
		default:
		}
	}
	// Letting a page go, the writer first sends what it was told: why.
	bye := make(chan struct{}, 1)
	page := &pageLink{send: send, close: func() {
		select {
		case bye <- struct{}{}:
		default:
		}
	}}

	// connectRTC sets up WebRTC audio for the call, replacing any link it
	// had, if the browser offered it.
	connectRTC := func(l *liveCall, offer string) {
		if offer == "" || ws.rtc == nil {
			return
		}
		answer, link, err := ws.rtc.connect(offer, l.bridge, func(up bool) {
			via := "websocket"
			if up {
				via = "webrtc"
			}
			log.Printf("web: %s's call audio is going over %s", s.Name, via)
			l.sendPage(map[string]string{"type": "media", "via": via})
		})
		if err != nil {
			log.Printf("web: WebRTC for %s: %v", s.Name, err)
			return
		}
		if old := l.bridge.rtc.Swap(link); old != nil {
			old.close()
		}
		send(map[string]string{"type": "rtc", "sdp": answer})
	}

	done := make(chan struct{})
	audioFrom := make(chan *Bridge, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // writer
		defer wg.Done()
		var out chan []byte // the call's audio for the WebSocket, once there's a call
		for {
			select {
			case <-done:
				return
			case <-bye:
				for len(events) > 0 {
					if conn.WriteText(<-events) != nil {
						break
					}
				}
				conn.Close()
				return
			case b := <-audioFrom:
				out = b.out
			case e := <-events:
				if conn.WriteText(e) != nil {
					return
				}
			case pcm := <-out:
				if conn.WriteBinary(pcm) != nil {
					return
				}
			}
		}
	}()

	var lc *liveCall
	for {
		op, data, err := conn.Read()
		if err != nil {
			break
		}
		if op == wsBinary {
			if lc != nil && len(data) == 2*chunkSize {
				lc.bridge.push(data)
			}
			continue
		}
		var cmd callCommand
		if json.Unmarshal(data, &cmd) != nil {
			continue
		}
		switch cmd.Type {
		case "dial":
			if lc != nil {
				continue
			}
			bridge := newBridge()
			bridge.onlyRTC.Store(cmd.Media == "webrtc")
			l := ws.newLive(s, page, bridge, cmd.Device, cmd.Number, false)
			l.hidden = cmd.Hidden
			audioFrom <- bridge
			connectRTC(l, cmd.Offer)
			var dialErr error
			ws.phone.do(func() {
				if l.call, dialErr = ws.phone.dial(cmd.Number, bridge, l.notify); l.call != nil {
					l.call.user, l.call.sub = s.Name, s.Sub
					ws.setLive(l)
					ws.phone.publish()
				}
			})
			if dialErr != nil {
				l.end()
				send(map[string]string{"type": "state", "state": "ended", "detail": dialErr.Error()})
				continue
			}
			lc = l
			log.Printf("web: %s is calling %s", s.Name, cmd.Number)
		case "answer":
			if lc != nil {
				continue
			}
			bridge := newBridge()
			bridge.onlyRTC.Store(cmd.Media == "webrtc")
			var number string
			ws.phone.do(func() {
				if c := ws.phone.call; c != nil {
					number = callerNumber(c.caller)
				}
			})
			l := ws.newLive(s, page, bridge, cmd.Device, number, true)
			l.hidden = cmd.Hidden
			audioFrom <- bridge
			connectRTC(l, cmd.Offer)
			var err error
			ws.phone.do(func() {
				if l.call, err = ws.phone.pickUp(bridge, l.notify, s.Name); l.call != nil {
					l.call.sub = s.Sub
					ws.setLive(l)
					ws.phone.publish()
				}
			})
			if err != nil {
				l.end()
				send(map[string]string{"type": "state", "state": "ended", "detail": err.Error()})
				continue
			}
			lc = l
		case "resume":
			if lc != nil {
				continue
			}
			l := ws.rejoin(s, page, cmd.Device, cmd.Take)
			if l == nil {
				send(map[string]string{"type": "state", "state": "ended", "detail": "the call has ended"})
				continue
			}
			l.setHidden(page, cmd.Hidden)
			lc = l
			audioFrom <- l.bridge
			if cmd.Offer != "" {
				l.bridge.onlyRTC.Store(cmd.Media == "webrtc")
				connectRTC(l, cmd.Offer)
			}
			if l.placed != nil {
				l.placed.pageJoined()
			}
			cur, _ := json.Marshal(l.current())
			select {
			case events <- `{"type":"resumed","call":` + string(cur) + `}`:
			default:
			}
		case "visibility":
			if lc != nil {
				lc.setHidden(page, cmd.Hidden)
			}
		case "hangup":
			if lc != nil {
				ws.hangup(lc.call)
			}
		case "record":
			if lc != nil {
				lc.record(cmd.On)
			}
		case "takeover":
			if lc != nil && lc.placed != nil && lc.placed.takeOver() {
				log.Printf("web: %s took the call over from Gemini", s.Name)
			}
		case "key":
			// A page listening in on Gemini can't press keys on its call.
			if len(cmd.Key) == 1 && lc != nil && (lc.placed == nil || lc.placed.whoNow() == "you") {
				k, call := cmd.Key[0], lc.call
				ws.phone.do(func() {
					if ws.phone.call == call && call.media != nil {
						call.media.SendKey(k)
					}
				})
			}
		}
	}
	// The page has gone, but not the call: it can come back to it.
	if lc != nil {
		lc.detach(page)
	}
	close(done)
	wg.Wait()
}

// record starts or stops recording the call, and tells the page attached.
// While an outgoing call still rings, it sets whether recording begins on
// the answer.
func (l *liveCall) record(on bool) {
	call := l.call
	ok := false
	l.ws.phone.do(func() {
		if call == nil || l.ws.phone.call != call {
			return
		}
		switch {
		case (call.state == "active" || call.state == "answered") && call.media != nil:
			call.media.Record(on, l.number, call.connectedAt)
			ok = true
		case call.outgoing && (call.state == "calling" || call.state == "early"):
			call.recordFrom = ""
			if on {
				call.recordFrom = l.number
			}
			ok = true
		}
	})
	if !ok {
		return
	}
	l.mu.Lock()
	l.recording = on
	l.mu.Unlock()
	l.sendPage(map[string]string{"type": "recording", "on": strconv.FormatBool(on)})
}

// hangup ends call if it's still the phone's current call.
func (ws *webServer) hangup(call *Call) {
	if call == nil {
		return
	}
	ws.phone.do(func() {
		if ws.phone.call == call && call.state != "ended" {
			ws.phone.hangup()
		}
	})
}
