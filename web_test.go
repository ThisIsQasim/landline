package main

import (
	"bytes"
	"cmp"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOIDC is a minimal OIDC provider: authorize redirects straight back
// with a code, and the token endpoint checks PKCE and returns an RS256 ID
// token for the configured user.
type fakeOIDC struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	name   string
	secret string // the client secret the token endpoint expects; empty for a public client
	sub    string // the user's subject; "u1" when empty

	mu    sync.Mutex
	codes map[string]struct{ nonce, challenge string }
}

func newFakeOIDC(t testing.TB, name string) *fakeOIDC {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeOIDC{key: key, name: name, secret: "secret", codes: map[string]struct{ nonce, challenge string }{}}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	iss := f.srv.URL + "/app/"
	mux.HandleFunc("/app/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"issuer": iss, "authorization_endpoint": f.srv.URL + "/authorize",
			"token_endpoint": f.srv.URL + "/token", "jwks_uri": f.srv.URL + "/jwks"})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		code := randToken()
		f.mu.Lock()
		f.codes[code] = struct{ nonce, challenge string }{q.Get("nonce"), q.Get("code_challenge")}
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		c, ok := f.codes[r.Form.Get("code")]
		delete(f.codes, r.Form.Get("code"))
		f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge ||
			r.Form.Get("client_secret") != f.secret {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]string{"id_token": f.token(t, iss, c.nonce)})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes())}}})
	})
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOIDC) token(t testing.TB, iss, nonce string) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signed := enc(map[string]string{"alg": "RS256", "kid": "k1"}) + "." + enc(map[string]any{
		"iss": iss, "sub": cmp.Or(f.sub, "u1"), "aud": "phone", "exp": time.Now().Add(time.Hour).Unix(),
		"nonce": nonce, "name": f.name})
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// setupWeb configures the web settings for a test server and returns the
// running UI.
func setupWeb(t testing.TB, f *fakeOIDC, ui *httptest.Server, p *Phone) {
	publicURL = ui.URL
	oidcIssuer = f.srv.URL + "/app/"
	oidcClientID, oidcClientSecret = "phone", "secret"
	sessionKey = strings.Repeat("k", 32)
	ui.Config.Handler = webHandler(p)
}

func signIn(t *testing.T, ui *httptest.Server) *http.Client {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	resp, err := c.Get(ui.URL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Request.URL.Path != "/" {
		t.Fatalf("login ended at %s (%s)", resp.Request.URL, resp.Status)
	}
	return c
}

func getJSON(t *testing.T, c *http.Client, u string, v any) int {
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if v != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode
}

func TestLoginAndPermissions(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)

	if code := getJSON(t, http.DefaultClient, ui.URL+"/api/me", nil); code != http.StatusUnauthorized {
		t.Fatalf("/api/me without a session: %d", code)
	}
	c := signIn(t, ui)
	var me struct{ Name string }
	if getJSON(t, c, ui.URL+"/api/me", &me); me.Name != "Sam" {
		t.Fatalf("me = %+v", me)
	}

	// A message to list and fetch.
	v := newVoicemail("sip:+923000000123@x")
	drain(v)
	v.next()
	v.audio(bytes.Repeat([]byte{0x12}, 16000))
	v.key('#')
	var list []messageInfo
	if getJSON(t, c, ui.URL+"/api/messages", &list); len(list) != 1 || list[0].Caller != "+923000000123" ||
		math.Abs(list[0].Seconds-2) > 0.01 {
		t.Fatalf("messages = %+v", list)
	}
	resp, err := c.Get(ui.URL + "/api/messages/" + list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "audio/wav" || len(body) != 44+32000 {
		t.Fatalf("audio: %s, %d bytes", resp.Header.Get("Content-Type"), len(body))
	}
	if code := getJSON(t, c, ui.URL+"/api/messages/..%2Fpin", nil); code != http.StatusNotFound {
		t.Fatalf("path traversal: %d", code)
	}

	// The call socket only accepts WebSocket upgrades from our own origin.
	if code := getJSON(t, c, ui.URL+"/api/call", nil); code != http.StatusForbidden {
		t.Fatalf("/api/call without an Origin: %d", code)
	}
}

func TestTamperedSessionRejected(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)

	forged, _ := sign([]byte(strings.Repeat("x", 32)), session{Sub: "u1", Name: "Mallory",
		Exp: time.Now().Add(time.Hour).Unix()})
	req, _ := http.NewRequest(http.MethodGet, ui.URL+"/api/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: forged})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged session: %d", resp.StatusCode)
	}
}

func TestIDTokenChecks(t *testing.T) {
	f := newFakeOIDC(t, "Sam")
	o := newOIDC(f.srv.URL+"/app/", "phone", "secret", "http://x/cb")
	d, err := o.discovery(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	good := f.token(t, d.Issuer, "n1")
	if _, err := o.verify(t.Context(), d, good, "n1"); err != nil {
		t.Fatalf("good token: %v", err)
	}
	if _, err := o.verify(t.Context(), d, good, "other"); err == nil {
		t.Fatal("wrong nonce accepted")
	}
	parts := strings.Split(good, ".")
	if _, err := o.verify(t.Context(), d, parts[0]+"."+parts[1]+"x."+parts[2], "n1"); err == nil {
		t.Fatal("tampered token accepted")
	}
	if _, err := o.verify(t.Context(), d, f.token(t, "https://evil/", "n1"), "n1"); err == nil {
		t.Fatal("wrong issuer accepted")
	}
}

// TestUIDemo serves the UI for manual and browser checks, with sample
// messages and a fake sign-in. It only runs with LANDLINE_UI_DEMO=host:port,
// e.g. LANDLINE_UI_DEMO=0.0.0.0:8099 go test -run UIDemo -timeout 0.
func TestUIDemo(t *testing.T) {
	addr := os.Getenv("LANDLINE_UI_DEMO")
	if addr == "" {
		t.Skip("set LANDLINE_UI_DEMO=host:port to run")
	}
	setupDirs(t)
	samples := []struct {
		at     time.Time
		caller string
		secs   int
	}{
		{time.Now().Add(-20 * time.Minute), "+923000000123", 24},
		{time.Now().Add(-40 * time.Minute), "+924200009920", 15},
		{time.Now().Add(-3 * time.Hour), "anonymous", 9},
		{time.Now().Add(-26 * time.Hour), "+924200003512", 61},
		{time.Now().Add(-9 * 24 * time.Hour), "+923450006543", 4},
	}
	// The calls, put in the log in the order they happened once all are made.
	var calls []callRecord
	if err := os.MkdirAll(messagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, s := range samples {
		audio := make([]byte, s.secs*8000)
		for j := range audio {
			audio[j] = linearToAlaw(int16(4000 * math.Sin(2*math.Pi*float64(300+100*i)*float64(j)/8000)))
		}
		name := s.at.Format("20060102-150405") + "-" + s.caller + ".wav"
		if err := os.WriteFile(filepath.Join(messagesDir, name), alawWAV(audio), 0o644); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, callRecord{Direction: "in", Number: s.caller, Result: "message", Seconds: float64(s.secs + 8), Message: name,
			Time: s.at.Add(-time.Duration(s.secs+8) * time.Second).Format(time.RFC3339)})
	}
	// A call from weeks ago, logged first.
	calls = append(calls, callRecord{Direction: "out", Number: "03210000567", Result: "answered", Seconds: 300, Time: time.Now().AddDate(0, 0, -20).Format(time.RFC3339)})
	for i, c := range []callRecord{
		{Direction: "out", Number: "03000000123", Result: "answered", Seconds: 135, User: "Sam"},
		{Direction: "out", Number: "0510001234", Result: "not answered", Detail: "busy", User: "Pat"},
		{Direction: "in", Number: "anonymous", Result: "missed"},
	} {
		c.Time = time.Now().Add(-time.Duration(7-2*i) * 5 * time.Hour).Format(time.RFC3339)
		calls = append(calls, c)
	}
	// A call recorded in two stretches.
	if err := os.MkdirAll(recordingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := callRecord{Direction: "out", Number: "03000000123", Result: "answered", Seconds: 185, User: "Sam", Time: time.Now().Add(-90 * time.Minute).Format(time.RFC3339)}
	for i, s := range []struct{ at, secs int }{{12, 40}, {90, 62}} {
		audio := make([]byte, s.secs*8000)
		for j := range audio {
			audio[j] = linearToAlaw(int16(3000 * math.Sin(2*math.Pi*float64(250+150*i)*float64(j)/8000)))
		}
		name := fmt.Sprintf("%s-03000000123-%d.wav", time.Now().Add(-90*time.Minute).Format("20060102-150405"), i+1)
		if err := os.WriteFile(filepath.Join(recordingsDir, name), alawWAV(audio), 0o644); err != nil {
			t.Fatal(err)
		}
		rec.Recordings = append(rec.Recordings, recording{Name: name, At: float64(s.at)})
	}
	calls = append(calls, rec)
	// And one from a hidden number, which can't be called back.
	anon := callRecord{Direction: "in", Number: "anonymous", Result: "answered", Seconds: 48, User: "Sam", Time: time.Now().Add(-80 * time.Minute).Format(time.RFC3339)}
	anonName := time.Now().Add(-80*time.Minute).Format("20060102-150405") + "-anonymous.wav"
	if err := os.WriteFile(filepath.Join(recordingsDir, anonName), alawWAV(make([]byte, 20*8000)), 0o644); err != nil {
		t.Fatal(err)
	}
	anon.Recordings = []recording{{Name: anonName, At: 5}}
	calls = append(calls, anon)
	// Calls one after another from one number, which Recents shows as one row.
	for _, c := range []callRecord{
		{Direction: "out", Number: "080000123", Result: "answered", Seconds: 31, User: "Pat", Time: time.Now().Add(-40 * time.Minute).Format(time.RFC3339)},
		{Direction: "out", Number: "080000123", Result: "answered", Seconds: 30, User: "Sam", Time: time.Now().Add(-30 * time.Minute).Format(time.RFC3339)},
		{Direction: "in", Number: "+924200009920", Result: "missed", Time: time.Now().Add(-20 * time.Minute).Format(time.RFC3339)},
		{Direction: "in", Number: "+924200009920", Result: "missed", Time: time.Now().Add(-10 * time.Minute).Format(time.RFC3339)},
		{Direction: "in", Number: "+924200009920", Result: "missed", Time: time.Now().Add(-5 * time.Minute).Format(time.RFC3339)},
	} {
		calls = append(calls, c)
	}
	sort.Slice(calls, func(i, j int) bool { return calls[i].Time < calls[j].Time })
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		insertCall(d, c)
	}
	// Sam has looked before: the last few calls and the two newest messages
	// are new to him.
	if _, err := d.Exec(`INSERT INTO seen (user, calls) VALUES (?, ?)`, "u1", lastCallID(d)-3); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if c.Message != "" && !strings.HasPrefix(c.Message, samples[0].at.Format("20060102-150405")) && !strings.HasPrefix(c.Message, samples[1].at.Format("20060102-150405")) {
			markHeard(d, "u1", c.Message)
		}
	}
	f := newFakeOIDC(t, "Sam")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ui := &httptest.Server{Listener: ln, Config: &http.Server{}}
	ui.Start()
	defer ui.Close()
	publicURL = "http://" + addr
	if host := os.Getenv("LANDLINE_UI_DEMO_URL"); host != "" {
		publicURL = host
	}
	setupWeb(t, f, ui, nil)
	publicURL = strings.TrimSuffix(publicURL, "/")
	// POST /demo/call has someone call while the page is open: a missed call
	// and, with ?message=1, a message too. Devices with notifications on hear
	// of it.
	mux := http.NewServeMux()
	mux.Handle("/", webHandler(nil))
	mux.HandleFunc("POST /demo/call", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		c := callRecord{Time: now.Format(time.RFC3339), Direction: "in", Number: "+923330000567", Result: "missed"}
		if r.URL.Query().Get("message") != "" {
			c.Result, c.Seconds = "message", 6
			name := now.Format("20060102-150405") + "-" + c.Number + ".wav"
			c.Message = name
			_ = os.WriteFile(filepath.Join(messagesDir, name), alawWAV(make([]byte, 48000)), 0o644)
		}
		d, _ := callDB()
		c.ID = insertCall(d, c)
		callEnded(&Call{callID: r.URL.Query().Get("id")}, c)
		writeJSON(w, map[string]int64{"log": logged.Load()})
	})
	// POST /demo/ring?id=X notifies devices of a ringing call; /demo/call?id=X
	// then ends it.
	mux.HandleFunc("POST /demo/ring", func(w http.ResponseWriter, r *http.Request) {
		ringing(lineState{ID: r.URL.Query().Get("id"), State: "ringing", Number: "+923330000567"})
		w.WriteHeader(http.StatusNoContent)
	})
	ui.Config.Handler = mux
	t.Logf("UI demo on %s", publicURL)
	time.Sleep(time.Hour)
}

func TestCallLog(t *testing.T) {
	setupDirs(t)
	start := time.Now().Add(-time.Minute)

	// Incoming, answered by voicemail, message left.
	in := &Call{caller: "sip:+923000000123@ims;user=phone", started: start, connectedAt: start.Add(3 * time.Second)}
	vm := newVoicemail(in.caller)
	vm.saved = "x.wav"
	in.flow = vm
	logCall(in, start.Add(20*time.Second))
	// Incoming, caller hung up while ringing.
	logCall(&Call{caller: "sip:anonymous@x", started: start}, start.Add(2*time.Second))
	// Outgoing, answered.
	out := &Call{outgoing: true, number: "03000000123", user: "Sam", started: start, connectedAt: start.Add(5 * time.Second)}
	out.report("ended", "hung up")
	logCall(out, start.Add(65*time.Second))
	// Outgoing, busy.
	busy := &Call{outgoing: true, number: "0510000567", started: start}
	busy.report("ended", "busy")
	logCall(busy, start.Add(4*time.Second))

	got := readCallLog(10, 0, 0)
	want := []callRecord{
		{Direction: "out", Number: "0510000567", Result: "not answered", Detail: "busy"},
		{Direction: "out", Number: "03000000123", Result: "answered", Seconds: 60, User: "Sam"},
		{Direction: "in", Number: "anonymous", Result: "missed"},
		{Direction: "in", Number: "+923000000123", Result: "message", Seconds: 17, Message: "x.wav"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d records: %+v", len(got), got)
	}
	for i := range want {
		want[i].Time = start.Format(time.RFC3339)
		got[i].ID = 0
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("record %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Served newest first.
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)
	var list []callRecord
	getJSON(t, signIn(t, ui), ui.URL+"/api/calls", &list)
	if len(list) != 4 || list[0].Number != "0510000567" {
		t.Fatalf("call log = %+v", list)
	}
}

func TestPublicClient(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	f.secret = ""
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)
	oidcClientSecret = ""
	ui.Config.Handler = webHandler(nil)

	c := signIn(t, ui)
	var me struct{ Name string }
	if getJSON(t, c, ui.URL+"/api/me", &me); me.Name != "Sam" {
		t.Fatalf("me = %+v", me)
	}

	// Without a secret, an HS256 token can't be checked and is refused.
	o := newOIDC(f.srv.URL+"/app/", "phone", "", "http://x/cb")
	d, _ := o.discovery(t.Context())
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	hs := enc(map[string]string{"alg": "HS256"}) + "." + enc(map[string]any{"iss": d.Issuer, "sub": "u1",
		"aud": "phone", "exp": time.Now().Add(time.Hour).Unix(), "nonce": "n"}) + ".c2ln"
	if _, err := o.verify(t.Context(), d, hs, "n"); err == nil || !strings.Contains(err.Error(), "signing key") {
		t.Fatalf("HS256 without a secret: %v", err)
	}
}

func TestDeleteMessage(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)
	c := signIn(t, ui)

	v := newVoicemail("sip:+923000000123@x")
	drain(v)
	v.next()
	v.audio(bytes.Repeat([]byte{0x12}, 16000))
	v.key('#')
	id := v.saved

	del := func(origin string) int {
		req, _ := http.NewRequest(http.MethodDelete, ui.URL+"/api/messages/"+id, nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := del("https://evil.example"); code != http.StatusForbidden {
		t.Fatalf("delete from another origin: %d", code)
	}
	if _, err := os.Stat(filepath.Join(messagesDir, id)); err != nil {
		t.Fatalf("message gone after a refused delete: %v", err)
	}
	if code := del(ui.URL); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if _, err := os.Stat(filepath.Join(messagesDir, id)); !os.IsNotExist(err) {
		t.Fatalf("message still there: %v", err)
	}
	if code := del(ui.URL); code != http.StatusNotFound {
		t.Fatalf("second delete: %d", code)
	}
}
