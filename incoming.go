package main

import (
	"errors"
	"fmt"
	"log"
	"time"
)

// Answering incoming calls from the web UI. Open pages watch the line: they
// ring while a call rings, and can answer it, send it to voicemail, or take
// it over from the voicemail while the caller is listening to the greeting
// or leaving a message.

// browserRing is how long a call rings before the voicemail answers it while
// a web page is open or a device takes notifications, so someone can answer;
// otherwise the voicemail answers after ringFor.
var browserRing = 20 * time.Second

// lineState is what open pages are told about the line: whether it's
// registered, and the call on it.
type lineState struct {
	ID     string `json:"id,omitempty"` // tells calls apart
	State  string `json:"state"`        // idle, ringing, voicemail, answered, calling (out)
	Number string `json:"number,omitempty"`
	User   string `json:"user,omitempty"`  // who answered, or placed the call
	Sub    string `json:"-"`               // their account
	Mine   bool   `json:"mine,omitempty"`  // the call is the page's own user's: set per page
	SIP    string `json:"sip,omitempty"`   // registered or down
	Since  int64  `json:"since,omitempty"` // when SIP last changed, Unix ms
	Talk   int64  `json:"talk,omitempty"`  // when the call was answered, Unix ms
	Log    int64  `json:"log,omitempty"`   // the newest call log entry
	Who    string `json:"who,omitempty"`   // a call placed over MCP: ai, screening, waiting or you
	Voice  string `json:"voice,omitempty"` // what the voice AI on it goes by
}

func (p *Phone) lineNow() lineState {
	s := lineState{State: "idle", SIP: "down", Log: logged.Load()}
	if p.registered {
		s.SIP = "registered"
	}
	if !p.regSince.IsZero() {
		s.Since = p.regSince.UnixMilli()
	}
	c := p.call
	if c == nil || c.state == "ended" {
		return s
	}
	if c.outgoing {
		s.ID, s.State, s.Number, s.User, s.Sub = c.callID, "calling", c.number, c.user, c.sub
		if pc, ok := c.flow.(*placedCall); ok {
			s.Who, s.Voice = pc.whoNow(), pc.voice()
		}
		if !c.connectedAt.IsZero() {
			s.Talk = c.connectedAt.UnixMilli()
		}
		return s
	}
	s.ID, s.Number = c.callID, callerNumber(c.caller)
	switch {
	case c.state == "ringing":
		s.State = "ringing"
	case c.user != "":
		// Picked up from the voicemail, the talk starts then, not when the
		// voicemail answered.
		s.State, s.User, s.Sub, s.Talk = "answered", c.user, c.sub, c.talkAt.UnixMilli()
	default:
		s.State = "voicemail"
	}
	return s
}

// setRegistered records whether the line is registered, and tells open
// pages when that changes.
func (p *Phone) setRegistered(ok bool) {
	if ok == p.registered && !p.regSince.IsZero() {
		return
	}
	p.registered, p.regSince = ok, time.Now()
	if !ok {
		log.Print("the line is not registered: calls can't come in or go out")
	}
	p.publish()
}

// publish tells open pages when the line state changes, and devices that
// take notifications when a call starts ringing.
func (p *Phone) publish() {
	s := p.lineNow()
	if s == p.line {
		return
	}
	if s.State == "ringing" && (p.line.State != "ringing" || p.line.ID != s.ID) && p.onRing != nil {
		p.onRing(s)
	}
	p.line = s
	if p.onLine != nil {
		p.onLine(s)
	}
}

// ringTime is how long an incoming call rings before the voicemail answers.
func (p *Phone) ringTime() time.Duration {
	if p.watchers.Load() > 0 || pushDevices.Load() > 0 {
		return max(p.ringFor, browserRing)
	}
	return p.ringFor
}

// pickUp answers the incoming call for a web user, with its audio connected
// to flow: a ringing call is answered, and one the voicemail answered is
// taken over from it, dropping any message being recorded.
func (p *Phone) pickUp(flow Flow, notify func(state, detail string), user string) (*Call, error) {
	c := p.call
	if c == nil || c.outgoing || c.state == "ended" {
		return nil, errors.New("there's no call to answer")
	}
	if c.user != "" {
		return nil, fmt.Errorf("%s already answered", c.user)
	}
	switch c.state {
	case "ringing":
		c.flow = flow
		p.answer(c)
		if c.state == "ended" {
			return nil, errors.New("couldn't answer the call")
		}
		log.Printf("web: %s answered the call", user)
	default: // the voicemail has it
		if c.media == nil || c.media.Finished(0) {
			return nil, errors.New("the call is ending")
		}
		if vm, ok := c.flow.(*Voicemail); ok && vm.state == stRecording {
			log.Print("message being recorded dropped")
		}
		c.media.SetFlow(flow)
		c.flow = flow
		log.Printf("web: %s took the call over from the voicemail", user)
	}
	c.user, c.notify, c.talkAt = user, notify, time.Now()
	c.report("connected", "")
	p.publish()
	return c, nil
}

// sendToVoicemail has the voicemail answer a ringing call now.
func (p *Phone) sendToVoicemail(user string) {
	c := p.call
	if c == nil || c.outgoing || c.state != "ringing" {
		return
	}
	log.Printf("web: %s sent the call to voicemail", user)
	c.answerAt = time.Now()
}
