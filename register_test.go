package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A fake provider that grants every REGISTER, counting them.
func fakeRegistrar(t *testing.T) (*net.UDPAddr, chan string) {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	got := make(chan string, 16)
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := c.ReadFromUDP(buf)
			if err != nil {
				return
			}
			m, err := parseMsg(buf[:n])
			if err != nil || m.IsResponse || m.Method != "REGISTER" {
				continue
			}
			got <- m.Get("call-id")
			resp := fmt.Sprintf("SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=r\r\nCall-ID: %s\r\nCSeq: %s\r\nExpires: 600\r\nContent-Length: 0\r\n\r\n",
				m.Get("via"), m.Get("from"), m.Get("to"), m.Get("call-id"), m.Get("cseq"))
			_, _ = c.WriteToUDP([]byte(resp), from)
		}
	}()
	return c.LocalAddr().(*net.UDPAddr), got
}

// The menu's refresh registers the line again on the spot.
func TestReregisterFromWeb(t *testing.T) {
	proxy, got := fakeRegistrar(t)
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	p := &Phone{conn: conn, proxy: proxy, user: "u", pass: "p", digestUser: "u", contact: "<sip:u@127.0.0.1>",
		regCallID: "reg@x", regTag: "t", incoming: make(chan inbound, 64), cmds: make(chan func(), 16)}
	go p.readLoop()
	go func() {
		for f := range p.cmds {
			f()
		}
	}()

	f := newFakeOIDC(t, "Ann")
	ui := httptest.NewServer(nil)
	defer ui.Close()
	setupWeb(t, f, ui, p)
	client := signIn(t, ui)

	post := func(origin string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, ui.URL+"/api/line/register", nil)
		req.Header.Set("Origin", origin)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b strings.Builder
		buf := make([]byte, 256)
		n, _ := resp.Body.Read(buf)
		b.Write(buf[:n])
		return resp.StatusCode, strings.TrimSpace(b.String())
	}
	if code, _ := post("https://evil.example"); code != http.StatusForbidden {
		t.Fatalf("from another origin: %d", code)
	}
	code, body := post(ui.URL)
	if code != http.StatusOK || body != `{"registered":true}` {
		t.Fatalf("register: %d %s", code, body)
	}
	select {
	case id := <-got:
		if id != "reg@x" {
			t.Fatalf("REGISTER with call-ID %q", id)
		}
	case <-time.After(time.Second):
		t.Fatal("no REGISTER sent")
	}
	if !p.registered || time.Until(p.regAt) < 5*time.Minute {
		t.Fatalf("registered %v, next in %s", p.registered, time.Until(p.regAt))
	}
}

// A call refused with 403 has the line register again at the next tick.
func TestForbiddenCallReregisters(t *testing.T) {
	p, _ := testPhone(t, 0)
	p.call, p.lastCall = nil, nil
	p.regAt = time.Now().Add(time.Hour)
	c := &Call{outgoing: true, callID: "out@x", inviteCSeq: 1, state: "calling"}
	p.call = c
	m, err := parseMsg([]byte("SIP/2.0 403 Forbidden\r\nCall-ID: out@x\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	p.handleResponse(m)
	if p.regAt.After(time.Now()) {
		t.Fatalf("next registration in %s, want now", time.Until(p.regAt))
	}
}
