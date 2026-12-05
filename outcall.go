package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Outgoing calls. Everything here runs on the phone's loop; other goroutines
// reach it through Phone.do.

var dialable = regexp.MustCompile(`^\+?[0-9]{3,20}$`)

// do runs f on the phone's loop and waits for it to finish.
func (p *Phone) do(f func()) {
	done := make(chan struct{})
	p.cmds <- func() { f(); close(done) }
	<-done
}

// dial starts an outgoing call to number, with its audio connected to flow
// and progress reported through notify.
func (p *Phone) dial(number string, flow Flow, notify func(state, detail string)) (*Call, error) {
	if !dialable.MatchString(number) {
		return nil, errors.New("not a phone number")
	}
	if p.call != nil {
		return nil, errors.New("another call is in progress")
	}
	c := &Call{
		outgoing: true,
		callID:   fmt.Sprintf("%s@%s", randHex(10), sourceIP),
		tag:      randHex(4),
		sessID:   strconv.FormatInt(time.Now().Unix(), 10),
		flow:     flow,
		notify:   notify,
		number:   number,
		started:  time.Now(),
	}
	c.requestURI = fmt.Sprintf("sip:%s@%s;user=phone", number, domain)
	c.local = fmt.Sprintf("<sip:%s@%s>;tag=%s", p.user, domain, c.tag)
	c.remote = "<" + c.requestURI + ">"
	conn, err := listenRTP()
	if err != nil {
		return nil, err
	}
	c.rtp = conn
	c.localSDP = buildOffer(c.sessID, udpPort(conn))
	p.call = c
	p.sendInvite(c, "")
	c.state = "calling"
	c.report("calling", number)
	log.Printf("OUTGOING CALL to %s, audio port %d", number, udpPort(conn))
	return c, nil
}

// buildOffer offers both G.711 laws, A-law first, plus telephone events.
func buildOffer(sessID string, port int) string {
	return fmt.Sprintf("v=0\r\n"+
		"o=- %s %s IN IP4 %s\r\n"+
		"s=-\r\n"+
		"c=IN IP4 %s\r\n"+
		"t=0 0\r\n"+
		"m=audio %d RTP/AVP 8 0 101\r\n"+
		"a=rtpmap:8 PCMA/8000\r\n"+
		"a=rtpmap:0 PCMU/8000\r\n"+
		"a=rtpmap:101 telephone-event/8000\r\n"+
		"a=fmtp:101 0-15\r\n"+
		"a=ptime:20\r\n"+
		"a=sendrecv\r\n",
		sessID, sessID, sourceIP, sourceIP, port)
}

// sendInvite sends a new INVITE transaction, with authHeader (a complete
// "Authorization: ..." line) when answering a challenge.
func (p *Phone) sendInvite(c *Call, authHeader string) {
	c.cseq++
	c.inviteCSeq = c.cseq
	c.inviteBranch = newBranch()
	var b strings.Builder
	fmt.Fprintf(&b, "INVITE %s SIP/2.0\r\n", c.requestURI)
	fmt.Fprintf(&b, "Via: SIP/2.0/UDP %s:%d;branch=%s\r\n", sourceIP, sipPort, c.inviteBranch)
	fmt.Fprintf(&b, "Max-Forwards: 70\r\n")
	fmt.Fprintf(&b, "From: %s\r\n", c.local)
	fmt.Fprintf(&b, "To: <%s>\r\n", c.requestURI)
	fmt.Fprintf(&b, "Call-ID: %s\r\n", c.callID)
	fmt.Fprintf(&b, "CSeq: %d INVITE\r\n", c.inviteCSeq)
	fmt.Fprintf(&b, "Contact: %s\r\n", p.contact)
	fmt.Fprintf(&b, "P-Preferred-Identity: <sip:%s@%s>\r\n", p.user, domain)
	// Without an explicit Privacy header, IMS cores fall back to the
	// account's provisioned default privacy setting rather than trusting
	// P-Preferred-Identity -- which is how a call can complete fine while
	// still showing up as "Anonymous" <sip:anonymous@anonymous.invalid> on
	// the far end, even on an account with CLI enabled.
	fmt.Fprintf(&b, "Privacy: none\r\n")
	fmt.Fprintf(&b, "Allow: INVITE, ACK, CANCEL, BYE, PRACK, OPTIONS, NOTIFY, MESSAGE, INFO, UPDATE\r\n")
	fmt.Fprintf(&b, "Supported: 100rel\r\n")
	// IMS networks only send early media (ringback, caller tunes) to phones that
	// say they support it.
	fmt.Fprintf(&b, "P-Early-Media: supported\r\n")
	fmt.Fprintf(&b, "User-Agent: %s\r\n", userAgent)
	b.WriteString(authHeader)
	fmt.Fprintf(&b, "Content-Type: application/sdp\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(c.localSDP), c.localSDP)
	c.inviteText = b.String()
	p.send(c.inviteText, p.proxy)
	c.provisional = false
	c.retransStep = 500 * time.Millisecond
	c.retransAt = time.Now().Add(c.retransStep)
	c.inviteDeadline = time.Now().Add(32 * time.Second)
}

// inDialog builds a request within the call's dialog.
func (p *Phone) inDialog(c *Call, method string, cseq int, extra ...string) string {
	target := c.target
	if target == "" {
		target = c.requestURI
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s SIP/2.0\r\n", method, target)
	fmt.Fprintf(&b, "Via: SIP/2.0/UDP %s:%d;branch=%s\r\n", sourceIP, sipPort, newBranch())
	for _, r := range c.routes {
		fmt.Fprintf(&b, "Route: %s\r\n", r)
	}
	fmt.Fprintf(&b, "Max-Forwards: 70\r\n")
	fmt.Fprintf(&b, "From: %s\r\n", c.local)
	fmt.Fprintf(&b, "To: %s\r\n", c.remote)
	fmt.Fprintf(&b, "Call-ID: %s\r\n", c.callID)
	fmt.Fprintf(&b, "CSeq: %d %s\r\n", cseq, method)
	for _, e := range extra {
		b.WriteString(e + "\r\n")
	}
	fmt.Fprintf(&b, "User-Agent: %s\r\n", userAgent)
	fmt.Fprintf(&b, "Content-Length: 0\r\n\r\n")
	return b.String()
}

// learnDialog takes the remote tag, target and route set from a response
// to our INVITE. As the caller we use the Record-Route in reverse.
func (c *Call) learnDialog(m *Msg) {
	if to := m.Get("to"); hasTag(to) {
		c.remote = to
	}
	if ct := m.Get("contact"); ct != "" {
		c.target = bracketURI(ct)
	}
	if rr := splitRoutes(m.All("record-route")); len(rr) > 0 {
		c.routes = make([]string, len(rr))
		for i, r := range rr {
			c.routes[len(rr)-1-i] = r
		}
	}
}

// handleResponse deals with responses that aren't awaited by request(),
// which are those to an outgoing call's INVITE.
func (p *Phone) handleResponse(m *Msg) {
	c := p.call
	if c == nil || !c.outgoing || m.Get("call-id") != c.callID {
		return
	}
	n, method := m.CSeq()
	if method != "INVITE" || n != c.inviteCSeq {
		return // e.g. 200 OK to a PRACK or CANCEL
	}
	switch {
	case m.Code < 200:
		p.onProvisional(c, m)
	case m.Code < 300:
		p.onAnswered(c, m)
	default:
		p.onFailed(c, m)
	}
}

func (p *Phone) onProvisional(c *Call, m *Msg) {
	c.provisional = true
	if m.Code == 100 || c.state != "calling" && c.state != "early" {
		return
	}
	sdp := "no SDP"
	if o := parseSDP(m.Body); o != nil {
		sdp = o.String()
	}
	log.Printf("outgoing call: %s (%s, P-Early-Media: %q)", m.First, sdp, m.Get("p-early-media"))
	if c.state == "calling" {
		c.state = "early"
		c.report("ringing", "")
	}
	c.learnDialog(m)
	if m.Body != "" {
		p.connectMedia(c, m.Body) // early media: the ringback tone or a caller tune
		if !c.earlyMedia {
			c.earlyMedia = true
			c.report("ringing", "early media")
		}
	}
	if rseq := m.Get("rseq"); rseq != "" && strings.Contains(strings.ToLower(m.Get("require")), "100rel") {
		c.cseq++
		p.send(p.inDialog(c, "PRACK", c.cseq, fmt.Sprintf("RAck: %s %d INVITE", rseq, c.inviteCSeq)), p.proxy)
	}
}

func (p *Phone) onAnswered(c *Call, m *Msg) {
	if c.ackText != "" { // a retransmitted 2xx: our ACK was lost
		p.send(c.ackText, p.proxy)
		return
	}
	c.learnDialog(m)
	c.ackText = p.inDialog(c, "ACK", c.inviteCSeq)
	p.send(c.ackText, p.proxy)
	if c.state == "ended" {
		// We hung up before the answer, and it crossed our CANCEL.
		log.Print("outgoing call answered after we hung up, ending it")
		c.state = "active"
		p.hangup()
		return
	}
	sdp := "no SDP"
	if o := parseSDP(m.Body); o != nil {
		sdp = o.String()
	}
	log.Printf("outgoing call answered: %s (%s)", m.First, sdp)
	if m.Body != "" {
		p.connectMedia(c, m.Body)
	}
	if c.media == nil {
		log.Print("outgoing call answered without usable audio, hanging up")
		c.report("ended", "no audio")
		c.state = "active"
		p.hangup()
		return
	}
	c.connectedAt = time.Now()
	c.state = "active"
	c.report("connected", "")
	log.Print("outgoing call connected")
}

func (p *Phone) onFailed(c *Call, m *Msg) {
	// Every final error response to an INVITE is acknowledged in its own
	// transaction (same branch as the INVITE).
	var b strings.Builder
	fmt.Fprintf(&b, "ACK %s SIP/2.0\r\n", c.requestURI)
	fmt.Fprintf(&b, "Via: SIP/2.0/UDP %s:%d;branch=%s\r\n", sourceIP, sipPort, c.inviteBranch)
	fmt.Fprintf(&b, "Max-Forwards: 70\r\n")
	fmt.Fprintf(&b, "From: %s\r\n", c.local)
	fmt.Fprintf(&b, "To: %s\r\n", m.Get("to"))
	fmt.Fprintf(&b, "Call-ID: %s\r\n", c.callID)
	fmt.Fprintf(&b, "CSeq: %d ACK\r\n", c.inviteCSeq)
	fmt.Fprintf(&b, "Content-Length: 0\r\n\r\n")
	p.send(b.String(), p.proxy)

	if (m.Code == 401 || m.Code == 407) && !c.authTried && c.state != "ended" {
		c.authTried = true
		header := "Authorization"
		challenge := m.Get("www-authenticate")
		if m.Code == 407 {
			header, challenge = "Proxy-Authorization", m.Get("proxy-authenticate")
		}
		p.setChallenge(challenge)
		p.sendInvite(c, header+": "+p.authorization("INVITE", c.requestURI)+"\r\n")
		return
	}
	if c.state != "ended" {
		reason := strings.TrimPrefix(m.First, "SIP/2.0 ")
		log.Printf("outgoing call failed: %s", reason)
		for _, h := range []string{"reason", "warning", "p-asserted-identity"} {
			if v := m.Get(h); v != "" {
				log.Printf("  %s: %s", h, v)
			}
		}
		c.report("ended", failReason(m))
	}
	p.endCall(c)
	if m.Code == 403 {
		// The network refusing a call can mean it lost our registration.
		log.Print("call refused with 403: registering again")
		p.regAt = time.Now()
	}
}

// Q.850 cause codes, as carried in a Reason header, in plain words.
var q850 = map[int]string{
	1:  "number does not exist",
	3:  "number can't be reached",
	16: "call ended",
	17: "busy",
	18: "no answer",
	19: "no answer",
	20: "phone is off or out of coverage",
	21: "declined",
	22: "number has changed",
	27: "number is out of service",
	28: "invalid number",
	31: "not reachable",
	34: "network busy",
	38: "network problem",
	41: "network problem",
	42: "network busy",
}

var reasonCause = regexp.MustCompile(`(?i)Q\.850\s*;.*?cause\s*=\s*(\d+)`)

// failReason says why a call failed, from the Q.850 cause if the network
// gave one, otherwise from the SIP status.
func failReason(m *Msg) string {
	for _, r := range m.All("reason") {
		if sub := reasonCause.FindStringSubmatch(r); sub != nil {
			if n, err := strconv.Atoi(sub[1]); err == nil && q850[n] != "" {
				return q850[n]
			}
		}
	}
	switch m.Code {
	case 486, 600:
		return "busy"
	case 603:
		return "declined"
	case 480:
		return "not available"
	case 404, 484, 604:
		return "number does not exist"
	case 408:
		return "no answer"
	case 487:
		return "cancelled"
	case 503:
		return "network busy"
	}
	return strings.TrimPrefix(m.First, "SIP/2.0 ")
}

// connectMedia starts the audio, or redirects it, from an SDP answer.
func (p *Phone) connectMedia(c *Call, body string) {
	o := parseSDP(body)
	if o == nil {
		return
	}
	pt := choosePT(o)
	if pt < 0 {
		log.Print("outgoing call: answer has no G.711 audio")
		return
	}
	remote := &net.UDPAddr{IP: net.ParseIP(o.ip), Port: o.port}
	if c.media != nil {
		if !c.media.Remote().IP.Equal(remote.IP) || c.media.Remote().Port != remote.Port {
			log.Printf("audio: now sending to %s", remote)
		}
		c.media.SetRemote(remote)
		return
	}
	if c.rtp == nil {
		return
	}
	log.Printf("audio: sending payload type %d from port %d to %s", pt, udpPort(c.rtp), remote)
	c.media = startMedia(c.rtp, remote, pt, dtmfPT(o), c.flow)
	c.rtp, c.pt = nil, pt // the media owns the socket now
}

// cancel abandons an outgoing call that hasn't been answered. The call stays
// around briefly so the 487, or an answer that crosses the CANCEL, can be
// handled.
func (p *Phone) cancel(c *Call) {
	var b strings.Builder
	fmt.Fprintf(&b, "CANCEL %s SIP/2.0\r\n", c.requestURI)
	fmt.Fprintf(&b, "Via: SIP/2.0/UDP %s:%d;branch=%s\r\n", sourceIP, sipPort, c.inviteBranch)
	fmt.Fprintf(&b, "Max-Forwards: 70\r\n")
	fmt.Fprintf(&b, "From: %s\r\n", c.local)
	fmt.Fprintf(&b, "To: <%s>\r\n", c.requestURI)
	fmt.Fprintf(&b, "Call-ID: %s\r\n", c.callID)
	fmt.Fprintf(&b, "CSeq: %d CANCEL\r\n", c.inviteCSeq)
	fmt.Fprintf(&b, "Content-Length: 0\r\n\r\n")
	p.send(b.String(), p.proxy)
	log.Print("outgoing call cancelled")
	c.report("ended", "cancelled")
	p.endCall(c)
}

// endCall stops the call's audio and keeps it for a few seconds to absorb
// late messages.
func (p *Phone) endCall(c *Call) {
	c.stopAudio()
	c.state = "ended"
	c.cleanupAt = time.Now().Add(10 * time.Second)
}

// tickOutgoing retransmits the INVITE until something answers it, and gives
// up if nothing does.
func (p *Phone) tickOutgoing(c *Call, now time.Time) {
	if c.state != "calling" || c.provisional {
		return
	}
	if now.After(c.inviteDeadline) {
		log.Print("outgoing call: no response to INVITE")
		c.report("ended", "no response from the network")
		p.endCall(c)
		return
	}
	if !now.Before(c.retransAt) {
		p.send(c.inviteText, p.proxy)
		c.retransStep = min(c.retransStep*2, 4*time.Second)
		c.retransAt = now.Add(c.retransStep)
	}
}
