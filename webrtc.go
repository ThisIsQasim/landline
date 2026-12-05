package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// WebRTC carries a browser call's audio when the browser can reach us over
// UDP; the call's WebSocket carries it otherwise, and takes over whenever the
// WebRTC path drops. Both sides use G.711 A-law, the call's own codec, so the
// audio passes through untouched.
//
// Every call shares one UDP port. The browser offers, we answer with our
// addresses as host candidates: the configured ones (such as a local
// network address) and the public one, found by asking a STUN server. The browser's
// own addresses don't matter: its connectivity checks arrive from wherever
// it is, and we answer them there.

type rtcServer struct {
	api    *webrtc.API
	port   int
	hosts  []string
	public atomic.Value // string: our public address, "" while unknown
}

// startRTC opens the WebRTC port, or returns nil when it's turned off or
// can't be opened.
func startRTC(port int, hosts []string, stunServer string) *rtcServer {
	if port <= 0 {
		return nil
	}
	logs := logging.NewDefaultLoggerFactory()
	logs.DefaultLogLevel = logging.LogLevelWarn
	// The port on every address we have, so traffic reaches it whichever
	// address it was sent to.
	mux, err := ice.NewMultiUDPMuxFromPort(port,
		ice.UDPMuxFromPortWithNetworks(ice.NetworkTypeUDP4),
		ice.UDPMuxFromPortWithLoopback(),
		ice.UDPMuxFromPortWithLogger(logs.NewLogger("ice")))
	if err != nil {
		log.Printf("webrtc: can't open UDP port %d, calls use the WebSocket: %v", port, err)
		return nil
	}

	var se webrtc.SettingEngine
	se.LoggerFactory = logs
	se.SetICEUDPMux(mux)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	// Notice a lost path within seconds, so the audio moves to the WebSocket
	// before the call sounds dead.
	se.SetICETimeouts(3*time.Second, 15*time.Second, time.Second)

	var me webrtc.MediaEngine
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMA, ClockRate: 8000, Channels: 1},
		PayloadType:        8,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		log.Printf("webrtc: %v", err)
		return nil
	}
	r := &rtcServer{
		api:   webrtc.NewAPI(webrtc.WithSettingEngine(se), webrtc.WithMediaEngine(&me)),
		port:  port,
		hosts: hosts,
	}
	r.public.Store("")
	if stunServer != "" {
		go r.watchPublicAddress(stunServer)
	}
	log.Printf("webrtc: call audio on UDP port %d", port)
	return r
}

// watchPublicAddress keeps our public address current: on many connections it
// can change at any time.
func (r *rtcServer) watchPublicAddress(server string) {
	for {
		ip, err := publicAddress(server)
		switch {
		case err != nil:
			log.Printf("webrtc: can't find our public address: %v", err)
		case ip != r.public.Load():
			log.Printf("webrtc: public address %s", ip)
			r.public.Store(ip)
		}
		time.Sleep(5 * time.Minute)
	}
}

// publicAddress asks a STUN server which address our packets come from.
func publicAddress(server string) (string, error) {
	conn, err := net.Dial("udp4", server)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	req := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	buf := make([]byte, 1500)
	for try := 0; try < 3; try++ {
		if _, err := conn.Write(req.Raw); err != nil {
			return "", err
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := conn.Read(buf)
		if err != nil {
			continue
		}
		res := &stun.Message{Raw: buf[:n]}
		if res.Decode() != nil || res.TransactionID != req.TransactionID {
			continue
		}
		var addr stun.XORMappedAddress
		if err := addr.GetFrom(res); err != nil {
			return "", err
		}
		return addr.IP.String(), nil
	}
	return "", errors.New("no answer from " + server)
}

// candidates lists the addresses browsers can try, most preferred first.
func (r *rtcServer) candidates() []string {
	ips := append([]string{}, r.hosts...)
	if pub := r.public.Load().(string); pub != "" {
		ips = append(ips, pub)
	}
	var lines []string
	for i, ip := range ips {
		lines = append(lines, fmt.Sprintf("a=candidate:%d 1 udp %d %s %d typ host", i+1, 2130706431-i*256, ip, r.port))
	}
	return lines
}

// rtcLink is one call's WebRTC connection, feeding a Bridge.
type rtcLink struct {
	pc     *webrtc.PeerConnection
	track  *webrtc.TrackLocalStaticSample
	up     atomic.Bool
	closed atomic.Bool // closed by us
}

// connect answers a browser's offer. onChange is told when the link comes
// up or goes down.
func (r *rtcServer) connect(offer string, b *Bridge, onChange func(up bool)) (string, *rtcLink, error) {
	pc, err := r.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", nil, err
	}
	l := &rtcLink{pc: pc}
	fail := func(err error) (string, *rtcLink, error) {
		pc.Close()
		return "", nil, err
	}
	l.track, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMA, ClockRate: 8000, Channels: 1}, "audio", "landline")
	if err != nil {
		return fail(err)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fail(err)
	}
	// Added after the offer, the track goes out on the offer's audio stream.
	sender, err := pc.AddTrack(l.track)
	if err != nil {
		return fail(err)
	}
	go func() { // RTCP from the browser; read so the sender keeps going
		buf := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buf); err != nil {
				return
			}
		}
	}()
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		var frame []byte
		for {
			p, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			if !l.up.Load() {
				continue
			}
			// Pass the audio on in 20 ms frames, however the browser packs it.
			frame = append(frame, p.Payload...)
			for len(frame) >= chunkSize {
				b.pushAlaw(frame[:chunkSize])
				frame = frame[chunkSize:]
			}
		}
	})
	var mu sync.Mutex
	// Up once ICE and DTLS both are: only then does audio get through.
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if l.closed.Load() {
			return // we ended it: the call is over
		}
		mu.Lock()
		defer mu.Unlock()
		up := s == webrtc.PeerConnectionStateConnected
		if l.up.Swap(up) != up {
			onChange(up)
		}
	})

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return fail(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return fail(err)
	}
	<-gathered
	return withCandidates(pc.LocalDescription().SDP, r.candidates()), l, nil
}

// withCandidates replaces an SDP's candidates with ours: the addresses we
// gathered are this host's own, which browsers can't always reach.
func withCandidates(sdp string, cands []string) string {
	var out []string
	for _, line := range strings.Split(strings.TrimRight(sdp, "\r\n"), "\r\n") {
		if strings.HasPrefix(line, "a=candidate:") || line == "a=end-of-candidates" {
			continue
		}
		out = append(out, line)
	}
	out = append(out, cands...)
	out = append(out, "a=end-of-candidates")
	return strings.Join(out, "\r\n") + "\r\n"
}

// send passes 20 ms of A-law to the browser.
func (l *rtcLink) send(alaw []byte) {
	_ = l.track.WriteSample(media.Sample{Data: alaw, Duration: 20 * time.Millisecond})
}

func (l *rtcLink) close() {
	l.closed.Store(true)
	l.pc.Close()
}
