package main

import (
	"net"
	"strings"
	"testing"
)

const testInvite = "INVITE sip:user@198.51.100.54:5060 SIP/2.0\r\n" +
	"v: SIP/2.0/UDP 203.0.113.192:5060;branch=z9hG4bKabc\r\n" +
	"Record-Route: <sip:203.0.113.192;lr>, <sip:203.0.113.1;lr>\r\n" +
	"f: <sip:anonymous@anonymous.invalid>;tag=111\r\n" +
	"t: <sip:user@ims.example.net>\r\n" +
	"i: abc@x\r\n" +
	"CSeq: 1 INVITE\r\n" +
	"m: <sip:203.0.113.192:5060;transport=udp>;+g.3gpp.icsi-ref=\"x\"\r\n" +
	"Session-Expires: 1800;refresher=uac\r\n" +
	"Content-Type: application/sdp\r\n\r\n" +
	"v=0\r\no=- 1 1 IN IP4 10.9.9.9\r\ns=-\r\nc=IN IP4 10.9.9.9\r\nt=0 0\r\n" +
	"m=audio 30000 RTP/AVP 104 8 0 101\r\na=rtpmap:104 AMR-WB/16000\r\n"

func TestParseInvite(t *testing.T) {
	m, err := parseMsg([]byte(testInvite))
	if err != nil {
		t.Fatal(err)
	}
	if m.Method != "INVITE" || m.Get("call-id") != "abc@x" || len(m.All("via")) != 1 {
		t.Fatalf("bad parse: %+v", m)
	}
	if n, meth := m.CSeq(); n != 1 || meth != "INVITE" {
		t.Fatal("bad cseq")
	}
	if got := bracketURI(m.Get("contact")); got != "sip:203.0.113.192:5060;transport=udp" {
		t.Fatalf("contact uri %q", got)
	}
	if r := splitRoutes(m.All("record-route")); len(r) != 2 || r[1] != "<sip:203.0.113.1;lr>" {
		t.Fatalf("routes %q", r)
	}
	o := parseSDP(m.Body)
	if o == nil || o.ip != "10.9.9.9" || o.port != 30000 || choosePT(o) != 8 {
		t.Fatalf("sdp %+v", o)
	}
	p := &Phone{contact: "<sip:me@1.2.3.4>"}
	ok := p.response(m, 200, "OK", "tg", true, okExtra(m), "v=0\r\n")
	for _, want := range []string{
		"To: <sip:user@ims.example.net>;tag=tg\r\n",
		"Record-Route: <sip:203.0.113.192;lr>, <sip:203.0.113.1;lr>\r\n",
		"Session-Expires: 1800;refresher=uac\r\n",
		"Content-Length: 5\r\n\r\nv=0\r\n",
	} {
		if !strings.Contains(ok, want) {
			t.Errorf("200 OK missing %q:\n%s", want, ok)
		}
	}
}

func TestNoG711(t *testing.T) {
	o := parseSDP("v=0\r\nc=IN IP4 1.1.1.1\r\nm=audio 5 RTP/AVP 104\r\n")
	if o == nil || choosePT(o) != -1 {
		t.Fatal("expected offer without G.711")
	}
}

func TestChallenge(t *testing.T) {
	c := parseChallenge(`Digest realm="ims.example.net",nonce="abc=",algorithm=MD5,qop="auth"`)
	if c["realm"] != "ims.example.net" || c["nonce"] != "abc=" || c["qop"] != "auth" {
		t.Fatalf("%v", c)
	}
}

func TestFailReason(t *testing.T) {
	for _, tc := range []struct{ msg, want string }{
		{"SIP/2.0 480 Temporarily Unavailable\r\nReason: Q.850;cause=21;text=\"Call rejected\"\r\n\r\n", "declined"},
		{"SIP/2.0 486 Busy Here\r\nReason: SIP;cause=486, Q.850 ; cause=17\r\n\r\n", "busy"},
		{"SIP/2.0 480 Temporarily Unavailable\r\nReason: Q.850;cause=20\r\n\r\n", "phone is off or out of coverage"},
		{"SIP/2.0 603 Decline\r\n\r\n", "declined"},
		{"SIP/2.0 480 Temporarily Unavailable\r\n\r\n", "not available"},
		{"SIP/2.0 480 Temporarily Unavailable\r\nReason: Q.850;cause=16;text=\"Normal call clearing\",SIP;cause=480\r\n\r\n", "not available"},
		{"SIP/2.0 500 Server Internal Error\r\n\r\n", "500 Server Internal Error"},
	} {
		msg := strings.Replace(tc.msg, "\r\n\r\n", "\r\nCall-ID: x\r\nCSeq: 1 INVITE\r\n\r\n", 1)
		m, err := parseMsg([]byte(msg))
		if err != nil {
			t.Fatalf("can't parse %q: %v", tc.msg, err)
		}
		if got := failReason(m); got != tc.want {
			t.Errorf("failReason(%q) = %q, want %q", tc.msg, got, tc.want)
		}
	}
}

func TestRTPPortRing(t *testing.T) {
	oldMin, oldMax, oldNext, oldIP := rtpMin, rtpMax, rtpNext, localIP
	t.Cleanup(func() { rtpMin, rtpMax, rtpNext, localIP = oldMin, oldMax, oldNext, oldIP })
	localIP = "127.0.0.1"
	// Find three free consecutive ports to use as the range.
	for base := 41000; base < 42000; base += 3 {
		ok := true
		for p := base; p < base+3; p++ {
			c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(localIP), Port: p})
			if err != nil {
				ok = false
				break
			}
			c.Close()
		}
		if ok {
			rtpMin, rtpMax = base, base+2
			break
		}
	}
	rtpNext = 0

	open := func() *net.UDPConn {
		t.Helper()
		c, err := listenRTP()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a := open()
	if udpPort(a) != rtpMin {
		t.Fatalf("first port %d, want %d", udpPort(a), rtpMin)
	}
	a.Close()
	b := open() // the next one along, even though the first is free again
	if udpPort(b) != rtpMin+1 {
		t.Fatalf("second port %d, want %d", udpPort(b), rtpMin+1)
	}
	c := open()
	if udpPort(c) != rtpMax {
		t.Fatalf("third port %d, want %d", udpPort(c), rtpMax)
	}
	d := open() // wraps around to the start
	if udpPort(d) != rtpMin {
		t.Fatalf("after wrapping got %d, want %d", udpPort(d), rtpMin)
	}
	// All three are taken now.
	if _, err := listenRTP(); err == nil {
		t.Fatal("expected an error with every port in use")
	}
	c.Close()
	e := open() // skips the busy ones to the free one
	if udpPort(e) != rtpMax {
		t.Fatalf("got %d, want the free port %d", udpPort(e), rtpMax)
	}
	b.Close()
	d.Close()
	e.Close()
}

func TestSDPDirection(t *testing.T) {
	base := "v=0\r\nc=IN IP4 10.1.1.1\r\nt=0 0\r\n"
	for _, tc := range []struct{ sdp, want string }{
		{base + "m=audio 4000 RTP/AVP 8\r\n", "sendrecv"},
		{base + "a=sendonly\r\nm=audio 4000 RTP/AVP 8\r\n", "sendonly"},
		{base + "a=sendonly\r\nm=audio 4000 RTP/AVP 8\r\na=inactive\r\n", "inactive"},
	} {
		if o := parseSDP(tc.sdp); o == nil || o.dir != tc.want {
			t.Errorf("%q: got %+v, want %s", tc.sdp, o, tc.want)
		}
	}
}
