package main

import (
	"bytes"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

func freeUDPPort(t *testing.T) int {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func TestWithCandidates(t *testing.T) {
	sdp := "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 8\r\na=candidate:1 1 udp 1 192.0.2.5 4000 typ host\r\na=end-of-candidates\r\na=sendrecv\r\n"
	got := withCandidates(sdp, []string{"a=candidate:1 1 udp 9 192.0.2.46 8556 typ host"})
	want := "v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 8\r\na=sendrecv\r\na=candidate:1 1 udp 9 192.0.2.46 8556 typ host\r\na=end-of-candidates\r\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A browser stand-in calls in over WebRTC: its audio reaches the call, the
// call's reaches it, and the bridge knows the link is up.
func TestRTCCarriesAudio(t *testing.T) {
	port := freeUDPPort(t)
	srv := startRTC(port, []string{"127.0.0.1"}, "")
	if srv == nil {
		t.Fatal("no WebRTC server")
	}
	var me webrtc.MediaEngine
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMA, ClockRate: 8000, Channels: 1}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 8}, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	var se webrtc.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	browser, err := webrtc.NewAPI(webrtc.WithMediaEngine(&me), webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	mic, _ := webrtc.NewTrackLocalStaticSample(codec, "mic", "browser")
	if _, err := browser.AddTrack(mic); err != nil {
		t.Fatal(err)
	}
	heard := make(chan []byte, 100)
	browser.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			heard <- p.Payload
		}
	})
	offer, _ := browser.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(browser)
	_ = browser.SetLocalDescription(offer)
	<-gathered

	b := newBridge()
	changes := make(chan bool, 4)
	answer, link, err := srv.connect(browser.LocalDescription().SDP, b, func(up bool) { changes <- up })
	if err != nil {
		t.Fatal(err)
	}
	defer link.close()
	b.rtc.Store(link)
	if n := strings.Count(answer, "a=candidate:"); n != 1 || !strings.Contains(answer, "127.0.0.1 "+strconv.Itoa(port)+" typ host") {
		t.Fatalf("answer candidates: %q", answer)
	}
	if err := browser.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	select {
	case up := <-changes:
		if !up {
			t.Fatal("link went down")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("WebRTC never connected")
	}
	if !b.viaRTC() {
		t.Fatal("bridge doesn't use WebRTC")
	}

	// The browser speaks; the call gets 20 ms A-law frames.
	frame := bytes.Repeat([]byte{0x55}, chunkSize)
	deadline := time.Now().Add(5 * time.Second)
	var got []byte
	for got == nil && time.Now().Before(deadline) {
		_ = mic.WriteSample(media.Sample{Data: frame, Duration: 20 * time.Millisecond})
		time.Sleep(20 * time.Millisecond)
		got = b.next()
	}
	if !bytes.Equal(got, frame) {
		t.Fatalf("call got %x", got)
	}

	// The call speaks; the browser hears it, and nothing goes to the WebSocket.
	out := bytes.Repeat([]byte{0xd5}, chunkSize)
	deadline = time.Now().Add(5 * time.Second)
	var p []byte
	for p == nil && time.Now().Before(deadline) {
		b.audio(out)
		select {
		case p = <-heard:
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !bytes.Equal(p, out) {
		t.Fatalf("browser heard %x", p)
	}
	if len(b.out) != 0 {
		t.Fatal("audio also went to the WebSocket")
	}
	// WebSocket audio is ignored while WebRTC carries the call.
	for len(b.in) > 0 {
		b.next()
	}
	b.push(make([]byte, 2*chunkSize))
	if b.next() != nil {
		t.Fatal("WebSocket audio used alongside WebRTC")
	}

	// The browser goes away: the link goes down and the WebSocket takes over.
	browser.Close()
	select {
	case up := <-changes:
		if up {
			t.Fatal("link came up again")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("link never went down")
	}
	b.audio(out)
	if len(b.out) != 1 {
		t.Fatal("audio didn't move to the WebSocket")
	}
}

// Asked for WebRTC only, a call whose WebRTC link is down carries no audio
// over the WebSocket.
func TestOnlyRTC(t *testing.T) {
	b := newBridge()
	b.onlyRTC.Store(true)
	b.audio(make([]byte, chunkSize))
	b.push(make([]byte, 2*chunkSize))
	if len(b.out) != 0 || b.next() != nil {
		t.Fatal("WebSocket audio while asked for WebRTC only")
	}
}
