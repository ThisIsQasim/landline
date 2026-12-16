package main

import (
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type sdpOffer struct {
	ip     string
	port   int
	pts    []int
	rtpmap map[int]string // payload type -> lowercase "encoding/clock"
	dir    string         // sendrecv, sendonly, recvonly or inactive
}

// parseSDP returns the first audio stream of an SDP body, or nil.
func parseSDP(body string) *sdpOffer {
	o := &sdpOffer{rtpmap: map[int]string{}}
	sessIP, mediaIP := "", ""
	sessDir, mediaDir := "", ""
	inAudio := false
	for _, l := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "m="):
			f := strings.Fields(l[2:])
			inAudio = len(f) >= 3 && f[0] == "audio" && o.port == 0
			if inAudio {
				o.port, _ = strconv.Atoi(f[1])
				for _, x := range f[3:] {
					if n, err := strconv.Atoi(x); err == nil {
						o.pts = append(o.pts, n)
					}
				}
			}
		case strings.HasPrefix(l, "c="):
			f := strings.Fields(l[2:])
			if len(f) < 3 {
				continue
			}
			ip, _, _ := strings.Cut(f[2], "/")
			if inAudio {
				mediaIP = ip
			} else if o.port == 0 {
				sessIP = ip
			}
		case l == "a=sendrecv" || l == "a=sendonly" || l == "a=recvonly" || l == "a=inactive":
			if inAudio {
				mediaDir = l[2:]
			} else if o.port == 0 {
				sessDir = l[2:]
			}
		case inAudio && strings.HasPrefix(l, "a=rtpmap:"):
			ptStr, enc, ok := strings.Cut(strings.TrimPrefix(l, "a=rtpmap:"), " ")
			if pt, err := strconv.Atoi(ptStr); ok && err == nil {
				o.rtpmap[pt] = strings.ToLower(strings.TrimSpace(enc))
			}
		}
	}
	o.ip = mediaIP
	if o.ip == "" {
		o.ip = sessIP
	}
	o.dir = cmp.Or(mediaDir, sessDir, "sendrecv")
	if o.port == 0 || o.ip == "" {
		return nil
	}
	return o
}

// String describes the audio stream for the log.
func (o *sdpOffer) String() string {
	return fmt.Sprintf("SDP audio at %s:%d, payload types %v, %s", o.ip, o.port, o.pts, o.dir)
}

// choosePT picks G.711 A-law, then u-law.
func choosePT(o *sdpOffer) int {
	for _, want := range []int{8, 0} {
		for _, pt := range o.pts {
			if pt == want {
				return pt
			}
		}
	}
	return -1
}

// dtmfPT returns the offered RFC 4733 telephone-event payload type at
// 8 kHz, or -1.
func dtmfPT(o *sdpOffer) int {
	for _, pt := range o.pts {
		if strings.HasPrefix(o.rtpmap[pt], "telephone-event/8000") {
			return pt
		}
	}
	return -1
}

func buildSDP(sessID string, port, pt, dtmf int) string {
	name := "PCMA"
	if pt == 0 {
		name = "PCMU"
	}
	formats := strconv.Itoa(pt)
	events := ""
	if dtmf >= 0 {
		formats += " " + strconv.Itoa(dtmf)
		events = fmt.Sprintf("a=rtpmap:%d telephone-event/8000\r\na=fmtp:%d 0-15\r\n", dtmf, dtmf)
	}
	return fmt.Sprintf("v=0\r\n"+
		"o=- %s %s IN IP4 %s\r\n"+
		"s=-\r\n"+
		"c=IN IP4 %s\r\n"+
		"t=0 0\r\n"+
		"m=audio %d RTP/AVP %s\r\n"+
		"a=rtpmap:%d %s/8000\r\n"+
		"%s"+
		"a=ptime:20\r\n"+
		"a=sendrecv\r\n",
		sessID, sessID, sourceIP, sourceIP, port, formats, pt, name, events)
}

// keyEvent maps a key to its RFC 4733 DTMF event code, or -1.
func keyEvent(k byte) int {
	switch {
	case k >= '0' && k <= '9':
		return int(k - '0')
	case k == '*':
		return 10
	case k == '#':
		return 11
	case k >= 'A' && k <= 'D':
		return int(k-'A') + 12
	}
	return -1
}

// eventKey maps an RFC 4733 DTMF event to its key, or 0.
func eventKey(ev byte) byte {
	switch {
	case ev <= 9:
		return '0' + ev
	case ev == 10:
		return '*'
	case ev == 11:
		return '#'
	case ev <= 15:
		return 'A' + ev - 12
	}
	return 0
}

// Flow is what a call's audio is connected to: the voicemail, or a browser
// on an outgoing call. All audio is A-law. Media calls these with its lock
// held, so a Flow needs no locking of its own for them.
type Flow interface {
	next() []byte   // next 20 ms to send, nil for silence
	audio(p []byte) // audio received from the other party
	key(k byte)     // key pressed by the other party
	close()         // the call is over
	Finished() bool // the flow wants the call to end
}

// Media runs a call's RTP: it sends whatever the flow plays (20 ms packets
// from the start, silence when there's nothing to play, which also opens the
// path for the other side's RTP), feeds the flow the other side's audio
// and key presses, and sends our key presses as RFC 4733 events.
type Media struct {
	conn       *net.UDPConn
	pt         int
	dtmfPT     int
	silence    byte
	mu         sync.Mutex
	remote     *net.UDPAddr
	flow       Flow
	keys       []int // DTMF events waiting to be sent
	done       chan struct{}
	stopOnce   sync.Once
	received   atomic.Int64
	sent       atomic.Int64
	sendErrs   atomic.Int64
	finishedAt atomic.Int64 // unix nanos when the flow finished
	rec        *recorder    // the call recording, once started
	saved      []recording  // its segments, once saved
}

var (
	rtpMu   sync.Mutex
	rtpNext int // offset into the port range to try next
)

// listenRTP opens an audio socket on the next free port of the range,
// going round it as a ring: each call starts after the last one's port, so
// consecutive calls use different ports.
func listenRTP() (*net.UDPConn, error) {
	rtpMu.Lock()
	defer rtpMu.Unlock()
	n := rtpMax - rtpMin + 1
	var err error
	for i := range n {
		off := (rtpNext + i) % n
		var conn *net.UDPConn
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(localIP), Port: rtpMin + off})
		if err == nil {
			rtpNext = (off + 1) % n
			return conn, nil
		}
	}
	return nil, fmt.Errorf("no free audio port in %d-%d: %w", rtpMin, rtpMax, err)
}

// udpPort is the local port of an audio socket.
func udpPort(conn *net.UDPConn) int {
	return conn.LocalAddr().(*net.UDPAddr).Port
}

// startMedia runs a call's audio on conn, from listenRTP.
func startMedia(conn *net.UDPConn, remote *net.UDPAddr, pt, dtmf int, flow Flow) *Media {
	m := &Media{conn: conn, pt: pt, dtmfPT: dtmf, remote: remote, flow: flow, done: make(chan struct{})}
	m.silence = 0xD5 // A-law silence
	if pt == 0 {
		m.silence = 0xFF // u-law silence
	}
	go m.recvLoop()
	go m.sendLoop()
	return m
}

// SetRemote points the audio at a new address, e.g. when the final answer
// to an outgoing call carries different SDP than its early media.
func (m *Media) SetRemote(addr *net.UDPAddr) {
	m.mu.Lock()
	m.remote = addr
	m.mu.Unlock()
}

// Remote is where the audio is being sent.
func (m *Media) Remote() *net.UDPAddr {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remote
}

// SetFlow connects the call's audio to a different flow, e.g. when a web
// user takes a call over from the voicemail. The old flow is dropped
// without being closed, so it saves nothing.
func (m *Media) SetFlow(f Flow) {
	m.mu.Lock()
	m.flow = f
	m.mu.Unlock()
}

// Unfinish forgets that the flow finished, for a flow that hands the call
// to another within itself, as a placed call does when the user joins it.
// What finished before the hand-over then doesn't end the call.
func (m *Media) Unfinish() {
	m.mu.Lock()
	m.finishedAt.Store(0)
	m.mu.Unlock()
}

// Finished reports whether the flow ended at least `after` ago.
func (m *Media) Finished(after time.Duration) bool {
	t := m.finishedAt.Load()
	return t != 0 && time.Since(time.Unix(0, t)) >= after
}

// Key passes a key pressed by the other party (from RTP events or SIP INFO)
// to the flow.
func (m *Media) Key(k byte) {
	if k == 0 {
		return
	}
	log.Printf("key pressed: %c", k)
	m.mu.Lock()
	m.flow.key(k)
	m.mu.Unlock()
}

// SendKey queues a key press to send to the other party. It's dropped if
// they didn't agree to telephone events.
func (m *Media) SendKey(k byte) {
	ev := keyEvent(k)
	if ev < 0 || m.dtmfPT < 0 {
		return
	}
	m.mu.Lock()
	m.keys = append(m.keys, ev)
	m.mu.Unlock()
}

func (m *Media) recvLoop() {
	buf := make([]byte, 2048)
	first := true
	var lastEventTS uint32
	haveEvent := false
	for {
		n, addr, err := m.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-m.done:
				return
			default:
				continue
			}
		}
		if first {
			first = false
			pt := -1
			if n > 1 {
				pt = int(buf[1] & 0x7f)
			}
			log.Printf("first packet on audio port: %d bytes from %s, payload type %d", n, addr, pt)
		}
		if n < 12 || buf[0]>>6 != 2 {
			continue
		}
		if buf[0]&0x20 != 0 { // padding
			n -= int(buf[n-1])
		}
		hdr := 12 + 4*int(buf[0]&0x0f)
		if buf[0]&0x10 != 0 && n >= hdr+4 { // header extension
			hdr += 4 + 4*int(binary.BigEndian.Uint16(buf[hdr+2:]))
		}
		if hdr >= n {
			continue
		}
		pt := int(buf[1] & 0x7f)
		if pt != m.pt && pt != m.dtmfPT {
			continue
		}
		m.mu.Lock()
		m.remote = addr // symmetric RTP: reply to wherever the audio comes from
		m.mu.Unlock()
		if pt == m.dtmfPT {
			// One key press arrives as several packets sharing a timestamp.
			ts := binary.BigEndian.Uint32(buf[4:])
			if n-hdr >= 4 && (!haveEvent || ts != lastEventTS) {
				haveEvent, lastEventTS = true, ts
				m.Key(eventKey(buf[hdr]))
			}
			continue
		}
		m.received.Add(1)
		payload := buf[hdr:n]
		if m.pt == 0 {
			payload = convert(payload, &ulawToAlawTable)
		}
		m.mu.Lock()
		if m.rec != nil {
			m.rec.hear(payload)
		}
		m.flow.audio(payload)
		m.mu.Unlock()
	}
}

// Each key press is sent as eventPackets packets of a growing event, then
// endPackets copies of its end packet, one per 20 ms tick.
const (
	eventPackets = 5
	endPackets   = 3
)

func (m *Media) sendLoop() {
	var r [10]byte
	_, _ = rand.Read(r[:])
	seq := binary.BigEndian.Uint16(r[0:])
	ts := binary.BigEndian.Uint32(r[2:])
	ssrc := binary.BigEndian.Uint32(r[6:])
	silence := make([]byte, chunkSize)
	for i := range silence {
		silence[i] = m.silence
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	marker := true
	event, eventStep := -1, 0 // key press being sent and how far along
	for {
		select {
		case <-m.done:
			return
		case <-tick.C:
		}
		m.mu.Lock()
		remote := m.remote
		var payload []byte
		if remote != nil {
			payload = m.flow.next()
		}
		if m.rec != nil {
			m.rec.tick(payload)
		}
		// Noted under the lock, so Unfinish can't come between the two.
		if m.flow.Finished() && m.finishedAt.Load() == 0 {
			m.finishedAt.Store(time.Now().UnixNano())
		}
		if event < 0 && len(m.keys) > 0 {
			event, eventStep = m.keys[0], 0
			m.keys = m.keys[1:]
		}
		m.mu.Unlock()
		if remote == nil {
			continue
		}

		pt := m.pt
		if event >= 0 {
			// The event's timestamp stays at its start; its duration grows.
			pt = m.dtmfPT
			end := eventStep >= eventPackets
			dur := min(eventStep+1, eventPackets) * chunkSize
			payload = []byte{byte(event), 10, byte(dur >> 8), byte(dur)} // volume -10 dBm0
			if end {
				payload[1] |= 0x80
			}
			if eventStep == 0 {
				marker = true
			}
			eventStep++
		} else if payload == nil {
			payload = silence
		} else if m.pt == 0 {
			payload = convert(payload, &alawToUlawTable)
		}

		pkt := make([]byte, 12+len(payload))
		pkt[0] = 0x80
		pkt[1] = byte(pt)
		if marker {
			pkt[1] |= 0x80
			marker = false
		}
		binary.BigEndian.PutUint16(pkt[2:], seq)
		binary.BigEndian.PutUint32(pkt[4:], ts)
		binary.BigEndian.PutUint32(pkt[8:], ssrc)
		copy(pkt[12:], payload)
		_, err := m.conn.WriteToUDP(pkt, remote)
		if err == nil && m.sent.Add(1) == 1 {
			log.Printf("first packet sent from audio port %d to %s", udpPort(m.conn), remote)
		} else if err != nil && m.sendErrs.Add(1) == 1 {
			log.Printf("audio send failed: %v", err)
		}
		seq++
		switch {
		case event < 0:
			ts += uint32(len(payload))
		case eventStep >= eventPackets+endPackets:
			ts += uint32(eventPackets * chunkSize)
			event = -1
		}
	}
}

func (m *Media) Stop() {
	m.stopOnce.Do(func() {
		close(m.done)
		m.conn.Close()
		m.mu.Lock()
		m.flow.close()
		rec := m.rec
		m.rec = nil
		m.mu.Unlock()
		saved := rec.save()
		m.mu.Lock()
		m.saved = saved
		m.mu.Unlock()
		log.Printf("audio stopped: %d packets received, %d sent", m.received.Load(), m.sent.Load())
	})
}
