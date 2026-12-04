package main

import (
	"os"
	"path/filepath"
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

func TestLoadCreds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "creds.txt")
	data := "=== Other ===\nAuthUserName=x\n=== VoIPSIPLine ===\n-- row 1 --\nAuthUserName=\n" +
		"-- row 2 --\nAuthUserName=u\nAuthPassword=p\nDigestUserName=d@x\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	u, p, d, err := loadCreds(path)
	if err != nil || u != "u" || p != "p" || d != "d@x" {
		t.Fatalf("got %q %q %q %v", u, p, d, err)
	}
}

func TestChallenge(t *testing.T) {
	c := parseChallenge(`Digest realm="ims.example.net",nonce="abc=",algorithm=MD5,qop="auth"`)
	if c["realm"] != "ims.example.net" || c["nonce"] != "abc=" || c["qop"] != "auth" {
		t.Fatalf("%v", c)
	}
}

func TestSipCredsFromEnv(t *testing.T) {
	t.Setenv("SIP_USERNAME", "u")
	t.Setenv("SIP_PASSWORD", "p")
	t.Setenv("SIP_DIGEST_USERNAME", "")
	u, p, d, err := sipCreds()
	if err != nil || u != "u" || p != "p" || d != "u" {
		t.Fatalf("got %q %q %q %v", u, p, d, err)
	}
	t.Setenv("SIP_PASSWORD", "")
	if _, _, _, err := sipCreds(); err == nil {
		t.Fatal("expected error with only SIP_USERNAME set")
	}
}
