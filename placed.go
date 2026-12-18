package main

import (
	"log"
	"slices"
	"sync"
	"time"
)

// Calls placed over MCP. Each belongs to the person who placed it and works
// like a call they dialled: any of their pages can join it, move it, record
// it and hang it up. Who has the call changes as it goes:
//
//   - ai: the voice AI carries out a task. A page that joins listens in, and
//     can take the call over.
//   - screening: the voice AI listens for a person, and gets through menus. A page
//     that joins listens in, and can take the call over.
//   - waiting: the call is for the user, who hasn't joined. Once it's
//     answered, the hold recording plays, then it waits for them until
//     joinWithin from the answer.
//   - you: a page has the call, as any other.

const (
	modeAI       = "ai"
	modeHandOver = "hand_over"
	modeScreened = "screened_hand_over"
)

var (
	ringLimit  = 90 * time.Second // give up on an unanswered call
	joinWithin = 60 * time.Second // from the hold recording starting, for the user to join
)

type placedCall struct {
	id     string
	sub    string // whose call it is
	user   string // their name
	mode   string
	number string
	name   string // the contact's, if they have one
	task   string // for ai: what Gemini was asked to do
	phone  *Phone
	ai     *aiCall // nil for hand_over
	hold   *holdFlow
	bridge *Bridge // to the user's page, listening in or on the call
	live   *liveCall
	call   *Call // only touched on the phone's loop
	done   chan struct{}

	mu        sync.Mutex
	inner     Flow   // what the call's audio connects to now
	who       string // ai, screening, waiting, you
	stage     string // for get_call: waiting, joined, taken-over, missed
	pushed    bool   // the user was told the call was picked up
	state     string // calling, ringing, connected, ended
	detail    string
	connected time.Time
	ended     time.Time
	heard     [][]byte      // the other party's audio, for a page listening in
	changed   chan struct{} // closed, and replaced, when the call changes
	logID     int64         // its call log entry, once it's logged
	kept      bool          // Gemini's transcript is saved with it
	onLogged  chan struct{} // closed once it's logged
}

// newPlaced sets up a call to place in mode, with a, its Gemini session,
// unless it's a hand_over call.
func newPlaced(ws *webServer, mode, sub, user, number, name string, a *aiCall) *placedCall {
	p := &placedCall{id: randHex(8), sub: sub, user: user, mode: mode, number: number, name: name,
		phone: ws.phone, ai: a, hold: &holdFlow{}, bridge: newBridge(), done: make(chan struct{}), state: "calling", changed: make(chan struct{}), onLogged: make(chan struct{})}
	switch mode {
	case modeAI:
		p.inner, p.who = a, "ai"
	case modeScreened:
		p.inner, p.who = a, "screening"
		a.onPerson = p.handOver
	default:
		p.inner, p.who = p.hold, "waiting"
	}
	p.live = ws.newPlaced(p)
	return p
}

// notify takes the call's progress reports. It runs on the phone's loop.
func (p *placedCall) notify(state, detail string) {
	if p.ai != nil {
		p.ai.notify(state, detail)
	}
	p.mu.Lock()
	if p.state == "ended" {
		p.mu.Unlock()
		return
	}
	p.state, p.detail = state, detail
	if state != "ended" {
		p.signal()
	}
	push := ""
	switch state {
	case "connected":
		p.connected = time.Now()
		if p.who == "waiting" {
			p.hold.start()
			p.stage, p.pushed, push = "waiting", true, "pickedup"
		}
	case "ended":
		p.ended = time.Now()
		if p.who == "waiting" && !p.connected.IsZero() {
			// Missed if the wait ran out. If they hung up before, there's
			// nothing left to join, so the pick-up notification is taken back.
			missed := p.hold.Finished()
			if missed {
				p.stage = "missed"
			}
			switch {
			case p.pushed && missed:
				push = "notjoined"
			case p.pushed:
				push = "hungup"
			}
		}
	}
	p.mu.Unlock()
	p.live.notify(state, detail)
	if push != "" {
		p.push(push)
	}
	if state == "ended" {
		go func() {
			if p.ai != nil {
				<-p.ai.done // what came of it, when Gemini was on it to the end
			}
			select { // for get_call to give its log entry
			case <-p.onLogged:
			case <-time.After(3 * time.Second):
			}
			close(p.done)
			p.mu.Lock()
			p.signal()
			p.mu.Unlock()
			p.keepTranscript()
		}()
	}
}

// push tells the user's devices how the call stands.
func (p *placedCall) push(kind string) {
	ttl, urgency := 3600, "normal"
	if kind == "pickedup" {
		ttl, urgency = int(joinWithin.Seconds()), "high"
	}
	queuePush(pushNote{Kind: kind, Tag: "placed-" + p.id, Number: p.number, To: p.sub}, ttl, urgency)
}

// switchTo gives the call to who, if it's with one of from now.
func (p *placedCall) switchTo(who, stage string, from ...string) bool {
	p.mu.Lock()
	if p.state == "ended" || !slices.Contains(from, p.who) {
		p.mu.Unlock()
		return false
	}
	p.who, p.stage, p.heard = who, stage, nil
	p.signal()
	switch who {
	case "you":
		p.inner = p.bridge
	case "waiting":
		p.inner = p.hold
	}
	p.mu.Unlock()
	log.Printf("placed call: %s has it now", who)
	// What finished, such as the hold's wait running out, no longer ends the call.
	p.phone.do(func() {
		if c := p.call; c != nil && c.media != nil {
			c.media.Unfinish()
		}
	})
	p.live.sendPage(map[string]string{"type": "who", "who": who})
	return true
}

// handOver gives a screened call to the user, now that a person answered:
// straight to their page if it's listening in, else to the hold recording
// while they're told to join.
func (p *placedCall) handOver(string) {
	defer p.ai.release()
	if p.bridge.reachable() && p.switchTo("you", "joined", "screening") {
		if p.bridge.reachable() {
			return
		}
		// The page left as the call came to it: it waits for the user, who
		// is told, as if no page had been there.
		if !p.switchTo("waiting", "waiting", "you") {
			return
		}
	} else if !p.switchTo("waiting", "waiting", "screening") {
		return
	}
	p.hold.start()
	p.mu.Lock()
	p.pushed = true
	p.mu.Unlock()
	p.push("pickedup")
}

// pageJoined gives the call to a page of the user's that joined it, if the
// call was waiting for them. A page joining the voice AI's call listens in.
func (p *placedCall) pageJoined() {
	if !p.switchTo("you", "joined", "waiting") {
		return
	}
	p.mu.Lock()
	pushed := p.pushed
	p.mu.Unlock()
	if pushed {
		p.push("joined")
	}
}

// takeOver gives the user the voice AI's call.
func (p *placedCall) takeOver() bool {
	if !p.switchTo("you", "taken-over", "ai", "screening") {
		return false
	}
	p.ai.release()
	return true
}

// voice is what the voice AI on the call goes by, "" on a hand_over call.
func (p *placedCall) voice() string {
	if p.ai == nil {
		return ""
	}
	return p.ai.name
}

func (p *placedCall) whoNow() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.who
}

// hangup ends the call from our side.
func (p *placedCall) hangup() {
	p.phone.do(func() {
		if c := p.call; c != nil && p.phone.call == c && c.state != "ended" {
			p.phone.hangup()
		}
	})
}

// watchRing gives up on a call nobody answers.
func (p *placedCall) watchRing() {
	select {
	case <-p.done:
		return
	case <-time.After(ringLimit):
	}
	p.phone.do(func() {
		if c := p.call; c != nil && p.phone.call == c && c.connectedAt.IsZero() && c.state != "ended" {
			c.endDetail = "no answer" // logged as not answered
			p.phone.hangup()
		}
	})
}

// signal tells whoever waits for the call to change that it has. It's
// called with p.mu held.
func (p *placedCall) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// reached says whether the call has got as far as until: answered (by a
// person, screening) or ended, with what came of it known.
func (p *placedCall) reached(until string) bool {
	select {
	case <-p.done:
		return true
	default:
	}
	if until != "answered" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mode == modeScreened {
		return p.stage != ""
	}
	return !p.connected.IsZero()
}

// changes is closed when the call next changes.
func (p *placedCall) changes() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

// listening says whether a page can only listen in: the voice AI has the call.
// It's called with p.mu held.
func (p *placedCall) listening() bool { return p.who == "ai" || p.who == "screening" }

// The call's Flow passes to whoever has the call, and while Gemini has it,
// sends a page listening in both sides.

func (p *placedCall) next() []byte {
	p.mu.Lock()
	inner, listen := p.inner, p.listening()
	var them []byte
	if listen && len(p.heard) > 0 {
		them, p.heard = p.heard[0], p.heard[1:]
	}
	p.mu.Unlock()
	out := inner.next()
	if listen && p.bridge.reachable() {
		p.bridge.audio(mixAlaw(out, them))
	}
	return out
}

func (p *placedCall) audio(b []byte) {
	p.mu.Lock()
	inner := p.inner
	if p.listening() && p.bridge.reachable() {
		// A few packets at most, so a stalled send doesn't delay what's heard.
		if p.heard = append(p.heard, append([]byte(nil), b...)); len(p.heard) > 5 {
			p.heard = p.heard[len(p.heard)-5:]
		}
	}
	p.mu.Unlock()
	inner.audio(b)
}

func (p *placedCall) key(k byte) {
	p.mu.Lock()
	inner := p.inner
	p.mu.Unlock()
	inner.key(k)
}

func (p *placedCall) close() {
	p.mu.Lock()
	inner := p.inner
	p.mu.Unlock()
	inner.close()
}

func (p *placedCall) Finished() bool {
	p.mu.Lock()
	inner := p.inner
	p.mu.Unlock()
	return inner.Finished()
}

// mixAlaw adds two 20 ms frames of A-law; either may be missing.
func mixAlaw(a, b []byte) []byte {
	out := make([]byte, max(len(a), len(b), chunkSize))
	for i := range out {
		s := 0
		if i < len(a) {
			s += int(alawToLinear(a[i]))
		}
		if i < len(b) {
			s += int(alawToLinear(b[i]))
		}
		out[i] = linearToAlaw(int16(min(max(s, -32768), 32767)))
	}
	return out
}

// holdFlow plays the hold recording once, from start, then waits silently
// for the user to join, until joinWithin.
type holdFlow struct {
	mu   sync.Mutex
	clip []byte
	from time.Time
}

func (h *holdFlow) start() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.from.IsZero() {
		h.from, h.clip = time.Now(), loadPrompt("hold")
	}
}

func (h *holdFlow) next() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clip) == 0 {
		return nil
	}
	p := slices.Repeat([]byte{0xD5}, chunkSize) // A-law silence pads the last one
	h.clip = h.clip[copy(p, h.clip):]
	return p
}

func (h *holdFlow) audio([]byte) {}
func (h *holdFlow) key(byte)     {}
func (h *holdFlow) close()       {}

func (h *holdFlow) Finished() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.from.IsZero() && time.Since(h.from) >= joinWithin
}

// callReport is what get_call says about a call.
type callReport struct {
	ID         string   `json:"id"`
	Number     string   `json:"number"`
	Name       string   `json:"name,omitempty"`
	Mode       string   `json:"mode"`
	Status     string   `json:"status" jsonschema:"calling, ringing, connected or ended"`
	Detail     string   `json:"detail,omitempty"`
	Stage      string   `json:"stage,omitempty" jsonschema:"waiting: answered, and the user hasn't joined (if the call has ended, they hung up first); joined: the user is on the call; taken-over: the user took the call over from the voice AI; missed: the user didn't join in time"`
	Outcome    string   `json:"outcome,omitempty"`
	Seconds    float64  `json:"seconds" jsonschema:"connected time"`
	Transcript []string `json:"transcript,omitempty" jsonschema:"what was said while the voice AI was on the call"`
	LogID      int64    `json:"log_id,omitempty" jsonschema:"its entry in the call log, once the call has ended: for get_transcript and download"`
}

func (p *placedCall) report() callReport {
	var outcome, why string
	var transcript []string
	if p.ai != nil {
		outcome, why, transcript = p.ai.summary()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	r := callReport{ID: p.id, Number: p.number, Name: p.name, Mode: p.mode, Status: p.state, Detail: p.detail,
		Stage: p.stage, Outcome: outcome, Transcript: transcript, LogID: p.logID}
	switch {
	case p.state == "connected":
		r.Detail = ""
		r.Seconds = time.Since(p.connected).Round(time.Second).Seconds()
	case !p.connected.IsZero():
		r.Seconds = p.ended.Sub(p.connected).Round(time.Second).Seconds()
	}
	switch {
	case p.state != "ended":
	case p.stage == "missed":
		r.Detail = "the user didn't join in time"
	case why != "" && p.listening():
		r.Detail = why
	}
	return r
}

// logged takes the call's log entry, 0 if it wasn't logged, which Gemini's
// transcript is kept with. It runs on the phone's loop. What Gemini did so
// far is saved at once, so the entry shows as Gemini's from the start; it's
// saved again once Gemini is done.
func (p *placedCall) logged(id int64) {
	if id != 0 && p.mode == modeAI {
		p.saveTranscript(id) // before logID is set, so it can't overwrite the final one
	}
	p.mu.Lock()
	p.logID = id
	p.mu.Unlock()
	close(p.onLogged)
	p.keepTranscript()
}

func (p *placedCall) saveTranscript(id int64) {
	outcome, _, _ := p.ai.summary()
	saveTranscript(id, savedTranscript{Task: p.task, Outcome: outcome, Lines: p.ai.lines()})
}

// keepTranscript saves what Gemini did on the call with its log entry, once
// the call is logged and Gemini is done with it.
func (p *placedCall) keepTranscript() {
	if p.mode != modeAI {
		return
	}
	select {
	case <-p.done:
	default:
		return
	}
	p.mu.Lock()
	id, kept := p.logID, p.kept
	p.kept = p.kept || id != 0
	p.mu.Unlock()
	if id != 0 && !kept {
		p.saveTranscript(id)
	}
}
