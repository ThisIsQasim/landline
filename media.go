package main

import (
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
}

// parseSDP returns the first audio stream of an SDP body, or nil.
func parseSDP(body string) *sdpOffer {
	o := &sdpOffer{rtpmap: map[int]string{}}
	sessIP, mediaIP := "", ""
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
	if o.port == 0 || o.ip == "" {
		return nil
	}
	return o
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

func buildSDP(sessID string, pt, dtmf int) string {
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
		sessID, sessID, sourceIP, sourceIP, rtpPort, formats, pt, name, events)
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

// Media runs a call's RTP: it sends whatever the voicemail flow plays (20 ms
// packets from the start, silence when there's nothing to play, which also
// opens the path for the caller's RTP), feeds it the caller's audio, and
// passes on key presses.
type Media struct {
	conn       *net.UDPConn
	pt         int
	dtmfPT     int
	silence    byte
	mu         sync.Mutex
	remote     *net.UDPAddr
	vm         *Voicemail
	done       chan struct{}
	stopOnce   sync.Once
	received   atomic.Int64
	sent       atomic.Int64
	finishedAt atomic.Int64 // unix nanos when the voicemail flow finished
}

func startMedia(remote *net.UDPAddr, pt, dtmf int, caller string) (*Media, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(localIP), Port: rtpPort})
	if err != nil {
		return nil, err
	}
	m := &Media{conn: conn, pt: pt, dtmfPT: dtmf, remote: remote,
		vm: newVoicemail(caller), done: make(chan struct{})}
	m.silence = 0xD5 // A-law silence
	if pt == 0 {
		m.silence = 0xFF // u-law silence
	}
	go m.recvLoop()
	go m.sendLoop()
	return m, nil
}

// Finished reports whether the voicemail flow ended at least `after` ago.
func (m *Media) Finished(after time.Duration) bool {
	t := m.finishedAt.Load()
	return t != 0 && time.Since(time.Unix(0, t)) >= after
}

// Key passes a key press (from RTP events or SIP INFO) to the voicemail flow.
func (m *Media) Key(k byte) {
	if k == 0 {
		return
	}
	log.Printf("key pressed: %c", k)
	m.mu.Lock()
	m.vm.key(k)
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
		m.vm.audio(payload)
		m.mu.Unlock()
	}
}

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
			payload = m.vm.next()
		}
		finished := m.vm.Finished()
		m.mu.Unlock()
		if finished && m.finishedAt.Load() == 0 {
			m.finishedAt.Store(time.Now().UnixNano())
		}
		if remote == nil {
			continue
		}
		if payload == nil {
			payload = silence
		} else if m.pt == 0 {
			payload = convert(payload, &alawToUlawTable)
		}
		pkt := make([]byte, 12+len(payload))
		pkt[0] = 0x80
		pkt[1] = byte(m.pt)
		if marker {
			pkt[1] |= 0x80
			marker = false
		}
		binary.BigEndian.PutUint16(pkt[2:], seq)
		binary.BigEndian.PutUint32(pkt[4:], ts)
		binary.BigEndian.PutUint32(pkt[8:], ssrc)
		copy(pkt[12:], payload)
		if _, err := m.conn.WriteToUDP(pkt, remote); err == nil {
			m.sent.Add(1)
		}
		seq++
		ts += uint32(len(payload))
	}
}

func (m *Media) Stop() {
	m.stopOnce.Do(func() {
		close(m.done)
		m.conn.Close()
		m.mu.Lock()
		m.vm.close()
		m.mu.Unlock()
		log.Printf("audio stopped: %d packets received, %d sent", m.received.Load(), m.sent.Load())
	})
}
