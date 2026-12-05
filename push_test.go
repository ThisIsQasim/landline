package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"crypto/hkdf"
)

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The example in RFC 8291, appendix A.
func TestEncryptPushRFC8291(t *testing.T) {
	eph, err := ecdh.P256().NewPrivateKey(mustB64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := encryptPush([]byte("When I grow up, I want to be a watermelon"),
		mustB64(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"),
		mustB64(t, "BTBZMqHH6r4Tts7J_aSIgg"), eph, mustB64(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if b64.EncodeToString(got) != want {
		t.Fatalf("got  %s\nwant %s", b64.EncodeToString(got), want)
	}
}

// decryptPush is what the browser does with a message.
func decryptPush(t *testing.T, body []byte, ua *ecdh.PrivateKey, authSecret []byte) []byte {
	t.Helper()
	salt, rs, idLen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	asPub, err := ecdh.P256().NewPublicKey(body[21 : 21+idLen])
	if err != nil {
		t.Fatal(err)
	}
	if rs != 4096 {
		t.Fatalf("record size %d", rs)
	}
	shared, _ := ua.ECDH(asPub)
	ikm, _ := hkdf.Key(sha256.New, shared, authSecret, "WebPush: info\x00"+string(ua.PublicKey().Bytes())+string(asPub.Bytes()), 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, body[21+idLen:], nil)
	if err != nil {
		t.Fatal(err)
	}
	if plain[len(plain)-1] != 2 {
		t.Fatalf("no last-record delimiter")
	}
	return plain[:len(plain)-1]
}

// A device: its key pair, auth secret and subscription to a push service.
type testDevice struct {
	key  *ecdh.PrivateKey
	auth []byte
	sub  pushSub
}

func newTestDevice(t *testing.T, endpoint string) testDevice {
	k, _ := ecdh.P256().GenerateKey(rand.Reader)
	d := testDevice{key: k, auth: make([]byte, 16)}
	rand.Read(d.auth)
	d.sub.Endpoint = endpoint
	d.sub.Keys.P256dh = b64.EncodeToString(k.PublicKey().Bytes())
	d.sub.Keys.Auth = b64.EncodeToString(d.auth)
	return d
}

func TestSendPush(t *testing.T) {
	publicURL = "https://landline.example.com"
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	var got *http.Request
	var body []byte
	status := http.StatusCreated
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, body = r, must(io.ReadAll(r.Body))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	dev := newTestDevice(t, srv.URL+"/push/abc")

	gone, err := sendPush(key, dev.sub, []byte(`{"kind":"ring"}`), 30, "high")
	if gone || err != nil {
		t.Fatalf("gone %v, err %v", gone, err)
	}
	if got.Method != "POST" || got.URL.Path != "/push/abc" {
		t.Fatalf("sent %s %s", got.Method, got.URL.Path)
	}
	for h, v := range map[string]string{"Content-Encoding": "aes128gcm", "TTL": "30", "Urgency": "high"} {
		if got.Header.Get(h) != v {
			t.Errorf("%s: %q, want %q", h, got.Header.Get(h), v)
		}
	}
	if m := decryptPush(t, body, dev.key, dev.auth); string(m) != `{"kind":"ring"}` {
		t.Fatalf("message %q", m)
	}
	checkVAPID(t, got.Header.Get("Authorization"), key, srv.URL)

	status = http.StatusGone
	if gone, err := sendPush(key, dev.sub, []byte("x"), 30, "high"); !gone || err != nil {
		t.Fatalf("410: gone %v, err %v", gone, err)
	}
	status = http.StatusForbidden
	if gone, err := sendPush(key, dev.sub, []byte("x"), 30, "high"); gone || err == nil {
		t.Fatalf("403: gone %v, err %v", gone, err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// checkVAPID verifies the Authorization header as a push service does.
func checkVAPID(t *testing.T, h string, key *ecdsa.PrivateKey, aud string) {
	t.Helper()
	var tok, k string
	for _, part := range strings.Split(strings.TrimPrefix(h, "vapid "), ", ") {
		if v, ok := strings.CutPrefix(part, "t="); ok {
			tok = v
		}
		if v, ok := strings.CutPrefix(part, "k="); ok {
			k = v
		}
	}
	pub, _ := key.PublicKey.Bytes()
	if k != b64.EncodeToString(pub) {
		t.Fatalf("k=%s", k)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", tok)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig := mustB64(t, parts[2])
	if !ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("bad signature")
	}
	var c struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	json.Unmarshal(mustB64(t, parts[1]), &c)
	if c.Aud != aud || c.Sub != "https://landline.example.com" {
		t.Fatalf("claims %+v", c)
	}
	if left := time.Until(time.Unix(c.Exp, 0)); left < 11*time.Hour || left > 24*time.Hour {
		t.Fatalf("expires in %v", left)
	}
}

func TestPushSubCheck(t *testing.T) {
	good := newTestDevice(t, "https://fcm.googleapis.com/fcm/send/abc").sub
	if err := good.check(); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []string{
		"https://web.push.apple.com/QGx", "https://push.google.com/fcm/send/x", "https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://wns.notify.windows.com/w/?token=x",
	} {
		s := good
		s.Endpoint = ep
		if err := s.check(); err != nil {
			t.Errorf("%s: %v", ep, err)
		}
	}
	for _, ep := range []string{
		"http://fcm.googleapis.com/x", "https://10.0.0.1/x", "https://landline:8080/api", "https://evilgoogleapis.com/x",
		"https://user@fcm.googleapis.com/x", "https://fcm.googleapis.com.evil.com/x",
	} {
		s := good
		s.Endpoint = ep
		if s.check() == nil {
			t.Errorf("%s allowed", ep)
		}
	}
	s := good
	s.Keys.Auth = "short"
	if s.check() == nil {
		t.Error("bad auth secret allowed")
	}
	s = good
	s.Keys.P256dh = b64.EncodeToString(bytes.Repeat([]byte{4}, 65))
	if s.check() == nil {
		t.Error("bad public key allowed")
	}
}

func TestVAPIDKeyKept(t *testing.T) {
	setupDirs(t)
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	a, err := vapidKey(d)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := vapidKey(d)
	if !a.Equal(b) {
		t.Fatal("the key changed")
	}
}

// Subscribing and unsubscribing through the API, and how long calls ring.
func TestPushAPI(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ts := httptest.NewUnstartedServer(nil)
	ts.Start()
	defer ts.Close()
	setupWeb(t, f, ts, nil)
	client := signIn(t, ts)
	r, err := client.Get(ts.URL + "/api/push")
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("key: %v %v", r.Status, err)
	}
	var k struct{ Key string }
	json.NewDecoder(r.Body).Decode(&k)
	r.Body.Close()
	if _, err := ecdh.P256().NewPublicKey(mustB64(t, k.Key)); err != nil {
		t.Fatalf("key %q: %v", k.Key, err)
	}

	p := &Phone{ringFor: 3 * time.Second}
	if p.ringTime() != 3*time.Second {
		t.Fatalf("ring time %v with no devices", p.ringTime())
	}
	dev := newTestDevice(t, "https://fcm.googleapis.com/fcm/send/abc")
	send := func(method string, v any) int {
		b, _ := json.Marshal(v)
		req, _ := http.NewRequest(method, ts.URL+"/api/push", bytes.NewReader(b))
		req.Header.Set("Origin", ts.URL)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if c := send("POST", map[string]any{"endpoint": "https://10.0.0.1/x", "keys": dev.sub.Keys}); c != 400 {
		t.Fatalf("bad endpoint: %d", c)
	}
	if c := send("POST", dev.sub); c != 204 {
		t.Fatalf("subscribe: %d", c)
	}
	send("POST", dev.sub) // again, as each page load does
	if n := pushDevices.Load(); n != 1 {
		t.Fatalf("%d devices", n)
	}
	if p.ringTime() != browserRing {
		t.Fatalf("ring time %v with a device", p.ringTime())
	}
	if c := send("DELETE", map[string]string{"endpoint": dev.sub.Endpoint}); c != 204 {
		t.Fatalf("unsubscribe: %d", c)
	}
	if n := pushDevices.Load(); n != 0 {
		t.Fatalf("%d devices after unsubscribing", n)
	}
}

// The ringing hook fires once per call.
func TestRingHook(t *testing.T) {
	p, c := testPhone(t, 0)
	var rang []string
	p.onRing = func(s lineState) { rang = append(rang, s.ID) }
	p.publish()
	p.publish()
	c.state = "answered"
	c.user = "Ann"
	p.publish()
	if len(rang) != 1 || rang[0] != c.callID {
		t.Fatalf("rang %v", rang)
	}
}
