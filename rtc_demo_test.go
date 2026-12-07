package main

import (
	"cmp"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRTCDemo serves the UI with a real call ringing, for trying WebRTC and
// the WebSocket fallback in a browser. The caller's end echoes back whatever
// it hears, so a page that answers hears its own microphone. It only runs
// with LANDLINE_RTC_DEMO=host:port, and LANDLINE_RTC_PORT=udp-port for
// WebRTC (unset: WebSocket only), e.g.
// LANDLINE_RTC_DEMO=127.0.0.1:8099 LANDLINE_RTC_PORT=8556 go test -run RTCDemo -timeout 0.
// Each POST to /demo/ring rings a new call.
func TestRTCDemo(t *testing.T) {
	addr := os.Getenv("LANDLINE_RTC_DEMO")
	if addr == "" {
		t.Skip("set LANDLINE_RTC_DEMO=host:port to run")
	}
	// The caller's audio end, where the test INVITE's SDP says it is.
	echo, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 30000})
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := echo.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = echo.WriteToUDP(buf[:n], from)
		}
	}()

	p, _ := testPhone(t, 1)
	p.cmds = make(chan func(), 16)
	go func() {
		for f := range p.cmds {
			f()
		}
	}()
	p.registered, p.regSince = true, time.Now().Add(-2*time.Hour)
	// The phone's timers, so finished calls go into the call log.
	go func() {
		for range time.Tick(time.Second) {
			p.do(p.tick)
		}
	}()

	webrtcPort, _ = strconv.Atoi(os.Getenv("LANDLINE_RTC_PORT"))
	defer func() { webrtcPort, webrtcHosts, webrtcSTUN = 0, nil, "stun.l.google.com:19302" }()
	webrtcHosts, webrtcSTUN = strings.Split(cmp.Or(os.Getenv("LANDLINE_RTC_HOSTS"), "127.0.0.1"), ","), ""
	f := newFakeOIDC(t, "Sam")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ui := &httptest.Server{Listener: ln, Config: &http.Server{}}
	ui.Start()
	defer ui.Close()
	publicURL = "http://" + addr
	setupWeb(t, f, ui, p)
	publicURL = strings.TrimSuffix(publicURL, "/")
	h := ui.Config.Handler
	mux := http.NewServeMux()
	mux.Handle("/", h)
	mux.HandleFunc("POST /demo/ring", func(w http.ResponseWriter, r *http.Request) {
		p.do(func() {
			if p.call != nil {
				p.call.stopAudio()
				p.call = nil
			}
			m, _ := parseMsg([]byte(strings.ReplaceAll(testInvite, "10.9.9.9", "127.0.0.1")))
			p.onInvite(m, echo.LocalAddr().(*net.UDPAddr), nil)
			p.call.answerAt = time.Now().Add(time.Hour)
			p.publish()
		})
		w.WriteHeader(http.StatusNoContent)
	})
	ui.Config.Handler = mux
	p.do(func() {
		p.call.answerAt = time.Now().Add(time.Hour)
		p.line = lineState{}
		p.publish()
	})
	t.Logf("RTC demo on %s", publicURL)
	time.Sleep(time.Hour)
}
