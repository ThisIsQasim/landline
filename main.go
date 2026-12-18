// landline registers the SIP line and runs voicemail on incoming calls. It
// stays registered until SIGINT, SIGTERM or SIGHUP, then hangs up any call
// and deregisters. Settings come from the environment; see config.go.
package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type inbound struct {
	msg  *Msg
	addr *net.UDPAddr
}

// Call is the single call in progress, incoming or outgoing.
//
// Incoming states: ringing, answered (200 sent, awaiting ACK), active, ended.
// Outgoing states: calling (INVITE sent), early (ringing or early media),
// active, ended.
type Call struct {
	invite       *Msg
	addr         *net.UDPAddr
	callID       string
	tag          string
	state        string
	lastResp     string
	answerAt     time.Time
	retransAt    time.Time
	retransStep  time.Duration
	ackDeadline  time.Time
	cleanupAt    time.Time
	offer        *sdpOffer
	pt           int
	sessID       string
	localSDP     string
	media        *Media
	rtp          *net.UDPConn // outgoing: the audio socket our offer names, until media takes it
	cseq         int          // our last CSeq in this dialog
	caller       string       // best caller URI for naming recordings
	started      time.Time    // for the call log
	connectedAt  time.Time
	audioAlerted bool           // HEAL_WEBHOOK already told this call has no audio
	talkAt       time.Time      // incoming: when a web user picked up
	endDetail    string         // why the call ended, from the first "ended" report
	number       string         // outgoing: the number dialled
	recordFrom   string         // record from the answer, naming the files after this number
	user         string         // who placed the call, or answered it from the web
	sub          string         // their account, which alone can move the call between devices
	onLog        func(id int64) // called with its log entry's ID once it's logged, 0 if it isn't
	agent        string         // placed by an assistant over MCP, in this mode
	voice        string         // the voice AI on it, by name

	// Dialog, for requests we send within the call (BYE, PRACK, ACK).
	local  string   // our From header value, with our tag
	remote string   // their To header value
	target string   // their Contact URI
	routes []string // Route headers, in sending order

	// Outgoing calls only.
	outgoing       bool
	flow           Flow                       // what the audio connects to
	notify         func(state, detail string) // progress reports, may be nil
	requestURI     string
	inviteText     string
	inviteBranch   string
	inviteCSeq     int
	inviteDeadline time.Time // give up if nothing answers the INVITE by then
	provisional    bool      // a 1xx arrived, so stop retransmitting the INVITE
	authTried      bool
	earlyMedia     bool   // the network sent an SDP before the answer
	ackText        string // our ACK for the 2xx, resent if the 2xx is
}

func (c *Call) report(state, detail string) {
	if state == "ended" && c.endDetail == "" {
		c.endDetail = detail
	}
	if c.notify != nil {
		c.notify(state, detail)
	}
}

type Phone struct {
	conn       *net.UDPConn
	proxy      *net.UDPAddr
	user       string
	pass       string
	digestUser string
	contact    string
	regCallID  string
	regTag     string
	regCSeq    int
	realm      string
	nonce      string
	qop        string
	nc         int
	incoming   chan inbound
	cmds       chan func() // work from other goroutines, run on the phone's loop
	lastCall   *Call       // the call trackCalls last saw, logged once it ends
	call       *Call
	ringFor    time.Duration
	inRequest  bool
	registered bool                    // the line is registered with the provider
	regSince   time.Time               // when registered last changed
	regAt      time.Time               // when to register next
	line       lineState               // last published to web pages
	onLine     func(lineState)         // called on line state changes
	onRing     func(lineState)         // called when an incoming call starts ringing
	onLogged   func(*Call, callRecord) // called when a call goes into the log
	watchers   atomic.Int32            // web pages watching the line
}

func newPhone(user, pass, digestUser string, ringFor time.Duration) (*Phone, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(localIP), Port: sipPort})
	if err != nil {
		return nil, err
	}
	p := &Phone{
		conn:       conn,
		proxy:      &net.UDPAddr{IP: net.ParseIP(proxyIP), Port: proxyPort},
		user:       user,
		pass:       pass,
		digestUser: digestUser,
		contact:    fmt.Sprintf("<sip:%s@%s:%d>", user, sourceIP, sipPort),
		regCallID:  fmt.Sprintf("%d-%s@%s", time.Now().Unix(), randHex(5), sourceIP),
		regTag:     randHex(4),
		incoming:   make(chan inbound, 64),
		cmds:       make(chan func(), 16),
		ringFor:    ringFor,
	}
	go p.readLoop()
	return p, nil
}

func (p *Phone) readLoop() {
	buf := make([]byte, 65535)
	for {
		n, addr, err := p.conn.ReadFromUDP(buf)
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(buf[:n])) == "" { // keepalive
			continue
		}
		m, err := parseMsg(append([]byte(nil), buf[:n]...))
		if err != nil {
			log.Printf("ignoring unparseable packet from %s: %v", addr, err)
			continue
		}
		p.incoming <- inbound{m, addr}
	}
}

func (p *Phone) send(text string, addr *net.UDPAddr) {
	if _, err := p.conn.WriteToUDP([]byte(text), addr); err != nil {
		log.Printf("send failed: %v", err)
	}
}

// request sends a request to the proxy and waits for its final response,
// retransmitting as UDP requires. Requests arriving meanwhile are handled.
func (p *Phone) request(text, callID string, cseq int, method string) *Msg {
	p.inRequest = true
	defer func() { p.inRequest = false }()
	deadline := time.Now().Add(16 * time.Second)
	step := 500 * time.Millisecond
	nextSend := time.Now()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for time.Now().Before(deadline) {
		if !nextSend.IsZero() && !time.Now().Before(nextSend) {
			p.send(text, p.proxy)
			nextSend = time.Now().Add(step)
			step = min(step*2, 4*time.Second)
		}
		select {
		case in := <-p.incoming:
			if !in.msg.IsResponse {
				p.handleRequest(in.msg, in.addr)
				continue
			}
			n, meth := in.msg.CSeq()
			if in.msg.Get("call-id") == callID && n == cseq && meth == method {
				if in.msg.Code >= 200 {
					return in.msg
				}
				nextSend = time.Time{} // provisional: stop retransmitting
				continue
			}
			p.handleResponse(in.msg)
		case f := <-p.cmds:
			f()
		case <-tick.C:
			p.tick()
		}
	}
	return nil
}

// ---- registration ------------------------------------------------------

func (p *Phone) authorization(method, uri string) string {
	p.nc++
	ha1 := md5hex(p.digestUser + ":" + p.realm + ":" + p.pass)
	ha2 := md5hex(method + ":" + uri)
	if p.qop == "" {
		resp := md5hex(ha1 + ":" + p.nonce + ":" + ha2)
		return fmt.Sprintf(`Digest username="%s",realm="%s",nonce="%s",uri="%s",response="%s",algorithm=MD5`,
			p.digestUser, p.realm, p.nonce, uri, resp)
	}
	nc := fmt.Sprintf("%08x", p.nc)
	cnonce := randHex(8)
	resp := md5hex(ha1 + ":" + p.nonce + ":" + nc + ":" + cnonce + ":" + p.qop + ":" + ha2)
	return fmt.Sprintf(`Digest username="%s",realm="%s",nonce="%s",uri="%s",response="%s",algorithm=MD5,qop=%s,nc=%s,cnonce="%s"`,
		p.digestUser, p.realm, p.nonce, uri, resp, p.qop, nc, cnonce)
}

func (p *Phone) buildRegister(expires int) string {
	p.regCSeq++
	uri := "sip:" + domain
	auth := ""
	if p.nonce != "" {
		auth = "Authorization: " + p.authorization("REGISTER", uri) + "\r\n"
	}
	return fmt.Sprintf("REGISTER %s SIP/2.0\r\n"+
		"Via: SIP/2.0/UDP %s:%d;branch=%s\r\n"+
		"To: <sip:%s@%s>\r\n"+
		"From: <sip:%s@%s>;tag=%s\r\n"+
		"Call-ID: %s\r\n"+
		"CSeq: %d REGISTER\r\n"+
		"Contact: %s\r\n"+
		"Expires: %d\r\n"+
		"Max-Forwards: 70\r\n"+
		"Supported: 100rel\r\n"+
		"User-Agent: %s\r\n"+
		"%s"+
		"Content-Length: 0\r\n\r\n",
		uri, sourceIP, sipPort, newBranch(), p.user, domain, p.user, domain, p.regTag,
		p.regCallID, p.regCSeq, p.contact, expires, userAgent, auth)
}

// setChallenge stores a digest challenge for the next authorization.
func (p *Phone) setChallenge(challenge string) {
	params := parseChallenge(challenge)
	p.realm, p.nonce, p.nc = params["realm"], params["nonce"], 0
	if p.realm == "" {
		p.realm = domain
	}
	p.qop = ""
	for _, q := range strings.Split(params["qop"], ",") {
		if strings.TrimSpace(q) == "auth" {
			p.qop = "auth"
		}
	}
}

var contactExpires = regexp.MustCompile(`expires=(\d+)`)

// register sends REGISTER (expires 0 deregisters) and returns the granted
// registration time.
func (p *Phone) register(expires int) (int, bool) {
	for range 4 {
		req := p.buildRegister(expires)
		resp := p.request(req, p.regCallID, p.regCSeq, "REGISTER")
		if resp == nil && p.nonce != "" {
			// A REGISTER reusing an earlier nonce can go unanswered: start
			// over without credentials to get a fresh challenge.
			log.Print("REGISTER: no response, retrying for a fresh challenge")
			p.nonce = ""
			continue
		}
		if resp == nil {
			log.Print("REGISTER: no response")
			return 0, false
		}
		log.Printf("REGISTER: %s", resp.First)
		if resp.Code >= 200 && resp.Code < 300 {
			// Where the network sees us: received= and rport= on our Via.
			log.Printf("  via: %s", resp.Get("via"))
		}
		switch {
		case resp.Code == 401 || resp.Code == 407:
			ch := resp.Get("www-authenticate")
			if ch == "" {
				ch = resp.Get("proxy-authenticate")
			}
			p.setChallenge(ch)
		case resp.Code >= 200 && resp.Code < 300:
			granted := expires
			for _, c := range resp.All("contact") {
				if m := contactExpires.FindStringSubmatch(c); m != nil && strings.Contains(c, sourceIP) {
					granted, _ = strconv.Atoi(m[1])
				}
			}
			if e, err := strconv.Atoi(resp.Get("expires")); err == nil && e < granted {
				granted = e
			}
			return granted, true
		default:
			if w := resp.Get("warning"); w != "" {
				log.Printf("REGISTER warning: %s", w)
			}
			return 0, false
		}
	}
	log.Print("REGISTER: still challenged after retries")
	return 0, false
}

// ---- responses ----------------------------------------------------------

func (p *Phone) response(req *Msg, code int, reason, toTag string, dialog bool, extra []string, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SIP/2.0 %d %s\r\n", code, reason)
	for _, v := range req.All("via") {
		fmt.Fprintf(&b, "Via: %s\r\n", v)
	}
	if dialog {
		for _, r := range req.All("record-route") {
			fmt.Fprintf(&b, "Record-Route: %s\r\n", r)
		}
	}
	fmt.Fprintf(&b, "From: %s\r\n", req.Get("from"))
	to := req.Get("to")
	if toTag != "" && !hasTag(to) {
		to += ";tag=" + toTag
	}
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Call-ID: %s\r\n", req.Get("call-id"))
	fmt.Fprintf(&b, "CSeq: %s\r\n", req.Get("cseq"))
	if dialog {
		fmt.Fprintf(&b, "Contact: %s\r\n", p.contact)
	}
	fmt.Fprintf(&b, "User-Agent: %s\r\n", userAgent)
	for _, e := range extra {
		b.WriteString(e + "\r\n")
	}
	if body != "" {
		b.WriteString("Content-Type: application/sdp\r\n")
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(body), body)
	return b.String()
}

// okExtra returns headers for a 200 OK to INVITE, including session timer
// acceptance when the caller asked for one (the caller does the refreshing).
func okExtra(invite *Msg) []string {
	extra := []string{
		"Allow: INVITE, ACK, CANCEL, BYE, PRACK, OPTIONS, NOTIFY, MESSAGE, INFO, UPDATE",
		"Supported: 100rel, timer",
	}
	if se := invite.Get("session-expires"); se != "" {
		secs, _, _ := strings.Cut(se, ";")
		extra = append(extra, "Session-Expires: "+strings.TrimSpace(secs)+";refresher=uac", "Require: timer")
	}
	return extra
}

// ---- incoming requests --------------------------------------------------

func (p *Phone) handleRequest(m *Msg, addr *net.UDPAddr) {
	c := p.call
	if c != nil && c.callID != m.Get("call-id") {
		c = nil
	}
	switch m.Method {
	case "INVITE":
		p.onInvite(m, addr, c)
	case "ACK":
		if c == nil {
			return
		}
		switch c.state {
		case "answered":
			c.state = "active"
			log.Print("call connected")
		case "ended":
			p.call = nil
		}
	case "CANCEL":
		tag := ""
		if c != nil {
			tag = c.tag
		}
		p.send(p.response(m, 200, "OK", tag, false, nil, ""), addr)
		if c != nil && !c.outgoing && c.state == "ringing" {
			p.reject(c, 487, "Request Terminated")
			log.Print("caller hung up before the call was answered")
		}
	case "BYE":
		if c == nil {
			p.send(p.response(m, 481, "Call/Transaction Does Not Exist", "", false, nil, ""), addr)
			return
		}
		p.send(p.response(m, 200, "OK", "", false, nil, ""), addr)
		log.Print("other side hung up")
		c.stopAudio()
		c.report("ended", "the other side hung up")
		p.call = nil
	case "UPDATE":
		body := ""
		if c != nil && m.Body != "" {
			body = c.localSDP
		}
		p.send(p.response(m, 200, "OK", "", body != "", nil, body), addr)
	case "INFO":
		p.send(p.response(m, 200, "OK", "", false, nil, ""), addr)
		if k := infoKey(m.Body); c != nil && c.media != nil && k != 0 {
			c.media.Key(k)
		}
	case "PRACK", "OPTIONS", "NOTIFY", "MESSAGE":
		p.send(p.response(m, 200, "OK", "", false, nil, ""), addr)
	default:
		p.send(p.response(m, 405, "Method Not Allowed", "", false,
			[]string{"Allow: INVITE, ACK, CANCEL, BYE, PRACK, OPTIONS, NOTIFY, MESSAGE, INFO, UPDATE"}, ""), addr)
	}
}

func (p *Phone) onInvite(m *Msg, addr *net.UDPAddr, c *Call) {
	if c != nil {
		if hasTag(m.Get("to")) { // re-INVITE (e.g. session refresh): same SDP
			p.send(p.response(m, 200, "OK", "", true, okExtra(m), c.localSDP), addr)
		} else if c.lastResp != "" { // retransmitted INVITE
			p.send(c.lastResp, c.addr)
		}
		return
	}
	if p.call != nil {
		p.send(p.response(m, 486, "Busy Here", randHex(4), false, nil, ""), addr)
		log.Print("second call rejected: busy")
		return
	}

	// The network decides which headers say who's calling; log them all so
	// a withheld or oddly placed number shows up.
	for _, h := range m.Headers {
		log.Printf("  %s: %s", h.name, h.value)
	}
	caller := bracketURI(m.Get("from"))
	bestCaller := caller
	if pai := m.Get("p-asserted-identity"); pai != "" {
		bestCaller = bracketURI(pai)
		caller += " (asserted: " + bestCaller + ")"
	}
	c = &Call{invite: m, addr: addr, callID: m.Get("call-id"), tag: randHex(4),
		sessID: strconv.FormatInt(time.Now().Unix(), 10), pt: 8, caller: bestCaller, started: time.Now()}
	if m.Body != "" {
		c.offer = parseSDP(m.Body)
		if c.offer == nil || choosePT(c.offer) < 0 {
			p.send(p.response(m, 488, "Not Acceptable Here", c.tag, false, nil, ""), addr)
			log.Printf("INCOMING CALL from %s rejected: no G.711 audio offered", caller)
			return
		}
		c.pt = choosePT(c.offer)
	}
	p.call = c
	p.trackCalls() // so a call that ends before the next tick is still logged

	require := strings.ToLower(m.Get("require"))
	var extra []string
	if strings.Contains(require, "100rel") {
		extra = []string{"Require: 100rel", "RSeq: 1"}
	}
	p.send(p.response(m, 100, "Trying", "", false, nil, ""), addr)
	c.lastResp = p.response(m, 180, "Ringing", c.tag, true, extra, "")
	p.send(c.lastResp, addr)
	c.state = "ringing"
	ring := p.ringTime()
	c.answerAt = time.Now().Add(ring)
	log.Printf("INCOMING CALL from %s -> ringing, voicemail answers in %s", caller, ring)
	if strings.Contains(require, "precondition") {
		log.Print("note: caller requires preconditions, which this client doesn't support")
	}
}

func (p *Phone) answer(c *Call) {
	var remote *net.UDPAddr
	if c.offer != nil {
		remote = &net.UDPAddr{IP: net.ParseIP(c.offer.ip), Port: c.offer.port}
	}
	dtmf := 101 // late offer: we make the offer, so pick the usual type
	if c.offer != nil {
		dtmf = dtmfPT(c.offer)
	}
	conn, err := listenRTP()
	if err != nil {
		log.Printf("can't answer: %v", err)
		p.reject(c, 480, "Temporarily Unavailable")
		return
	}
	if c.flow == nil { // not answered from the web
		c.flow = newVoicemail(c.caller)
	}
	c.media = startMedia(conn, remote, c.pt, dtmf, c.flow)
	c.local = c.invite.Get("to")
	if !hasTag(c.local) {
		c.local += ";tag=" + c.tag
	}
	c.remote = c.invite.Get("from")
	c.target = bracketURI(c.invite.Get("contact"))
	c.routes = splitRoutes(c.invite.All("record-route")) // as the callee, in order
	c.localSDP = buildSDP(c.sessID, udpPort(conn), c.pt, dtmf)
	c.lastResp = p.response(c.invite, 200, "OK", c.tag, true, okExtra(c.invite), c.localSDP)
	p.send(c.lastResp, c.addr)
	c.state = "answered"
	c.connectedAt = time.Now()
	c.retransStep = 500 * time.Millisecond
	c.retransAt = time.Now().Add(c.retransStep)
	c.ackDeadline = time.Now().Add(32 * time.Second)
	codec := "PCMA"
	if c.pt == 0 {
		codec = "PCMU"
	}
	if remote != nil {
		log.Printf("answered (%s) on audio port %d, sending audio to %s", codec, udpPort(conn), remote)
	} else {
		log.Printf("answered (%s) on audio port %d", codec, udpPort(conn))
	}
}

// reject sends a final error response to a call that isn't answered yet.
func (p *Phone) reject(c *Call, code int, reason string) {
	c.lastResp = p.response(c.invite, code, reason, c.tag, false, nil, "")
	p.send(c.lastResp, c.addr)
	c.state = "ended"
	c.cleanupAt = time.Now().Add(5 * time.Second)
}

// audioUnreachableAfter is how long a connected call can go without a
// single RTP packet arriving before it's treated as a sign the audio path
// (not just this one call) is broken, worth reporting to HEAL_WEBHOOK.
const audioUnreachableAfter = 5 * time.Second

// tick drives call timers: answering after the ring time, retransmitting
// 200 OK until ACK, and cleaning up ended calls.
func (p *Phone) tick() {
	p.trackCalls()
	defer p.publish()
	c := p.call
	if c == nil {
		return
	}
	now := time.Now()
	if c.media != nil && !c.connectedAt.IsZero() && !c.audioAlerted &&
		now.Sub(c.connectedAt) > audioUnreachableAfter && c.media.received.Load() == 0 {
		c.audioAlerted = true
		notifyHeal("no audio received on a connected call")
	}
	if c.outgoing {
		p.tickOutgoing(c, now)
	}
	switch c.state {
	case "ringing":
		if !now.Before(c.answerAt) {
			p.answer(c)
		}
	case "answered":
		if now.After(c.ackDeadline) {
			if !p.inRequest {
				log.Print("no ACK for our answer, hanging up")
				p.hangup()
			}
		} else if !now.Before(c.retransAt) {
			p.send(c.lastResp, c.addr)
			c.retransStep = min(c.retransStep*2, 4*time.Second)
			c.retransAt = now.Add(c.retransStep)
		}
	case "active":
		// Hang up once the flow is over (voicemail done, or the browser
		// left), with a second of slack so a last prompt can finish.
		if c.media != nil && c.media.Finished(time.Second) && !p.inRequest {
			log.Print("call flow finished, hanging up")
			p.hangup()
		}
	case "ended":
		if now.After(c.cleanupAt) {
			p.call = nil
		}
	}
}

// hangup ends the current call from our side.
func (p *Phone) hangup() {
	c := p.call
	if c == nil {
		return
	}
	switch {
	case c.state == "ended":
		p.call = nil
		return
	case !c.outgoing && c.state == "ringing":
		p.reject(c, 487, "Request Terminated")
		p.call = nil
		return
	case c.outgoing && (c.state == "calling" || c.state == "early"):
		p.cancel(c)
		return
	}
	c.stopAudio()
	c.report("ended", "hung up")
	p.call = nil
	c.cseq++
	resp := p.request(p.inDialog(c, "BYE", c.cseq), c.callID, c.cseq, "BYE")
	if resp == nil {
		log.Print("hung up (BYE): no response")
	} else {
		log.Printf("hung up (BYE): %s", resp.First)
	}
}

// renew registers (again), and sets when to next: before the registration
// runs out, or after regRetry if it failed.
func (p *Phone) renew() bool {
	g, ok := p.register(regExpires)
	if ok {
		log.Printf("registered for %ds", g)
		p.regAt = time.Now().Add(refreshDelay(g))
	} else {
		log.Printf("registration failed, retrying in %s", regRetry)
		p.regAt = time.Now().Add(regRetry)
		notifyHeal("SIP registration failed")
	}
	p.setRegistered(ok)
	return ok
}

func refreshDelay(granted int) time.Duration {
	d := max(granted-60, granted/2)
	return time.Duration(d) * time.Second
}

func main() {
	log.SetFlags(log.Ltime)
	loadConfig()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	p, err := newPhone(sipUser, sipPass, sipDigestUser, ringFor)
	if err != nil {
		log.Fatalf("can't open SIP port: %v", err)
	}
	if publicURL != "" {
		if _, err := callDB(); err != nil {
			log.Printf("call log: %v", err)
		}
		startWeb(p)
	}
	// Without a registration the web UI stays up to say so, and registering
	// is retried until it works.
	p.renew()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	reason := ""
	for reason == "" {
		select {
		case s := <-sigs:
			reason = s.String() + " received"
		case in := <-p.incoming:
			if in.msg.IsResponse {
				p.handleResponse(in.msg)
			} else {
				p.handleRequest(in.msg, in.addr)
			}
		case f := <-p.cmds:
			f()
		case <-tick.C:
			p.tick()
			if !p.regAt.After(time.Now()) {
				p.renew()
			}
		}
	}

	log.Printf("%s: hanging up any call and deregistering", reason)
	p.hangup()
	if !p.registered {
		log.Print("not registered, nothing to undo")
		return
	}
	if _, ok := p.register(0); ok {
		log.Print("deregistered cleanly")
	} else {
		log.Print("deregistration failed; the registration will lapse on its own")
		os.Exit(1)
	}
}

// stopAudio ends the call's audio and frees its port, including one an
// outgoing call reserved but never used.
func (c *Call) stopAudio() {
	if c.media != nil {
		c.media.Stop()
	}
	if c.rtp != nil {
		c.rtp.Close()
		c.rtp = nil
	}
}
