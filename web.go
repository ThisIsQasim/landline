package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed web
var webFiles embed.FS

const (
	sessionCookie = "landline_session"
	loginCookie   = "landline_login"
)

type session struct {
	Sub  string `json:"sub"`
	Name string `json:"name"`
	Exp  int64  `json:"exp"`
}

type loginState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Next     string `json:"next,omitempty"`
	Exp      int64  `json:"exp"`
}

type webServer struct {
	phone  *Phone
	oidc   *oidcProvider
	key    []byte
	secure bool       // set Secure on cookies (PUBLIC_URL is https)
	origin string     // scheme://host of PUBLIC_URL, for WebSocket origin checks
	rtc    *rtcServer // nil: call audio only over the WebSocket

	lineMu   sync.Mutex
	line     lineState               // the latest, for pages that open later
	lineSubs map[string]*lineWatcher // open pages, by stream ID

	liveMu sync.Mutex
	live   *liveCall // the call placed or answered from a page, while it lasts
}

func startWeb(p *Phone) *http.Server {
	srv := &http.Server{
		Addr:              ":" + strconv.Itoa(httpPort),
		Handler:           webHandler(p),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("web UI on port %d for %s", httpPort, publicURL)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("web server: %v", err)
		}
	}()
	return srv
}

// webHandler builds the UI and API from the web settings.
func webHandler(p *Phone) http.Handler {
	u, err := url.Parse(publicURL)
	if err != nil || u.Host == "" {
		log.Fatalf("PUBLIC_URL %q is not a URL", publicURL)
	}
	base := strings.TrimSuffix(publicURL, "/")
	ws := &webServer{
		phone:  p,
		oidc:   newOIDC(oidcIssuer, oidcClientID, oidcClientSecret, base+"/auth/callback"),
		key:    []byte(sessionKey),
		secure: u.Scheme == "https",
		origin: u.Scheme + "://" + u.Host,
	}
	ws.rtc = startRTC(webrtcPort, webrtcHosts, webrtcSTUN)
	ws.line = lineState{State: "idle"}
	ws.lineSubs = map[string]*lineWatcher{}
	if p != nil {
		p.onLine = ws.publishLine
		p.onRing = ringing
		p.onLogged = callEnded
	}
	if _, err := callDB(); err != nil {
		log.Printf("call log: %v", err)
	}
	static, _ := fs.Sub(webFiles, "web")
	mux := http.NewServeMux()
	mux.Handle("GET /", staticCache(http.FileServerFS(static)))
	mux.HandleFunc("GET /auth/login", ws.login)
	mux.HandleFunc("GET /auth/callback", ws.callback)
	mux.HandleFunc("POST /auth/logout", ws.logout)
	mux.HandleFunc("GET /api/me", ws.auth(ws.me))
	mux.HandleFunc("GET /api/messages", ws.auth(ws.listMessages))
	mux.HandleFunc("GET /api/messages/{id}", ws.auth(ws.getMessage))
	mux.HandleFunc("DELETE /api/messages/{id}", ws.auth(ws.sameOrigin(ws.deleteMessage)))
	mux.HandleFunc("POST /api/messages/{id}/heard", ws.auth(ws.sameOrigin(ws.heardMessage)))
	mux.HandleFunc("GET /api/messages/{id}/transcript", ws.auth(ws.messageTranscript))
	mux.HandleFunc("POST /api/messages/{id}/transcript", ws.auth(ws.sameOrigin(ws.messageTranscript)))
	mux.HandleFunc("GET /api/calls", ws.auth(ws.callLog))
	mux.HandleFunc("GET /api/calls/voices", ws.auth(ws.callVoices))
	mux.HandleFunc("POST /api/calls/seen", ws.auth(ws.sameOrigin(ws.seeCalls)))
	mux.HandleFunc("GET /api/calls/{id}/recordings/{name}", ws.auth(ws.getRecording))
	mux.HandleFunc("DELETE /api/calls/{id}/recordings/{name}", ws.auth(ws.sameOrigin(ws.deleteRecording)))
	mux.HandleFunc("GET /api/calls/{id}/recordings/{name}/transcript", ws.auth(ws.recordingTranscript))
	mux.HandleFunc("POST /api/calls/{id}/recordings/{name}/transcript", ws.auth(ws.sameOrigin(ws.recordingTranscript)))
	mux.HandleFunc("GET /api/calls/{id}/transcript", ws.auth(ws.getTranscript))
	mux.HandleFunc("GET /api/unread", ws.auth(ws.unread))
	mux.HandleFunc("GET /api/push", ws.auth(ws.pushKey))
	mux.HandleFunc("POST /api/push", ws.auth(ws.sameOrigin(ws.subscribe)))
	mux.HandleFunc("DELETE /api/push", ws.auth(ws.sameOrigin(ws.unsubscribe)))
	mux.HandleFunc("GET /api/contacts", ws.auth(ws.listContacts))
	mux.HandleFunc("POST /api/contacts", ws.auth(ws.sameOrigin(ws.importContacts)))
	mux.HandleFunc("DELETE /api/contacts", ws.auth(ws.sameOrigin(ws.clearContacts)))
	mux.HandleFunc("DELETE /api/contacts/shortcut", ws.auth(ws.sameOrigin(ws.disconnectShortcut)))
	mux.HandleFunc("POST /api/contacts/token", ws.newLinkToken)
	mux.HandleFunc("POST /api/contacts/sync", ws.syncContacts)
	mux.HandleFunc("GET /contacts/link", ws.linkStart)
	mux.HandleFunc("POST /contacts/link", ws.auth(ws.sameOrigin(ws.linkApprove)))
	mux.HandleFunc("GET /api/call", ws.auth(ws.call))
	mux.HandleFunc("GET /api/call/current", ws.auth(ws.currentCall))
	mux.HandleFunc("GET /api/line", ws.auth(ws.watchLine))
	mux.HandleFunc("POST /api/line/alive", ws.auth(ws.sameOrigin(ws.lineAlive)))
	mux.HandleFunc("POST /api/line/register", ws.auth(ws.sameOrigin(ws.reregister)))
	mux.HandleFunc("POST /api/line/voicemail", ws.auth(ws.sameOrigin(ws.toVoicemail)))
	if geminiKey != "" && mcpClientID != "" && p != nil {
		ws.mountMCP(mux, base)
	}
	return securityHeaders(mux)
}

func init() { _ = mime.AddExtensionType(".webmanifest", "application/manifest+json") }

// staticCache keeps hashed build assets for a year and makes everything else
// (the page, service worker, manifest) revalidate, so updates show up.
func staticCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		h.ServeHTTP(w, r)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; media-src 'self' blob:; "+
			"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("Permissions-Policy", "microphone=(self)")
		h.ServeHTTP(w, r)
	})
}

// ---- login ---------------------------------------------------------------

func (ws *webServer) setCookie(w http.ResponseWriter, name, value, path string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: path, MaxAge: int(maxAge.Seconds()),
		HttpOnly: true, Secure: ws.secure, SameSite: http.SameSiteLaxMode})
}

func (ws *webServer) clearCookie(w http.ResponseWriter, name, path string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: path, MaxAge: -1,
		HttpOnly: true, Secure: ws.secure, SameSite: http.SameSiteLaxMode})
}

func (ws *webServer) login(w http.ResponseWriter, r *http.Request) {
	st := loginState{State: randToken(), Nonce: randToken(), Verifier: randToken(),
		Exp: time.Now().Add(10 * time.Minute).Unix()}
	// Where to go after: only pages that ask for it.
	if r.URL.Query().Get("next") == "/contacts/link" {
		st.Next = "/contacts/link"
	}
	u, err := ws.oidc.authURL(r.Context(), st.State, st.Nonce, st.Verifier)
	if err != nil {
		log.Printf("login: %v", err)
		http.Error(w, "The sign-in service is unavailable.", http.StatusBadGateway)
		return
	}
	v, _ := sign(ws.key, st)
	ws.setCookie(w, loginCookie, v, "/auth", 10*time.Minute)
	http.Redirect(w, r, u, http.StatusFound)
}

func (ws *webServer) callback(w http.ResponseWriter, r *http.Request) {
	var st loginState
	c, err := r.Cookie(loginCookie)
	if err != nil || unsign(ws.key, c.Value, &st) != nil || time.Now().Unix() > st.Exp {
		http.Error(w, "Sign-in expired. Please start again.", http.StatusBadRequest)
		return
	}
	ws.clearCookie(w, loginCookie, "/auth")
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		log.Printf("login: provider returned %s", e)
		http.Error(w, "Sign-in was not completed.", http.StatusForbidden)
		return
	}
	if q.Get("state") != st.State || q.Get("code") == "" {
		http.Error(w, "Sign-in failed. Please start again.", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	claims, err := ws.oidc.exchange(ctx, q.Get("code"), st.Verifier, st.Nonce)
	if err != nil {
		log.Printf("login: %v", err)
		http.Error(w, "Sign-in failed.", http.StatusForbidden)
		return
	}
	name := claims.Name
	for _, alt := range []string{claims.PreferredUsername, claims.Email, claims.Sub} {
		if name == "" {
			name = alt
		}
	}
	s := session{Sub: claims.Sub, Name: name, Exp: time.Now().Add(sessionTTL).Unix()}
	v, _ := sign(ws.key, s)
	ws.setCookie(w, sessionCookie, v, "/", sessionTTL)
	log.Printf("web login: %s", name)
	next := "/"
	if st.Next == "/contacts/link" {
		next = st.Next
	}
	http.Redirect(w, r, next, http.StatusFound)
}

func (ws *webServer) logout(w http.ResponseWriter, r *http.Request) {
	ws.clearCookie(w, sessionCookie, "/")
	w.WriteHeader(http.StatusNoContent)
}

func (ws *webServer) session(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	var s session
	if unsign(ws.key, c.Value, &s) != nil || time.Now().Unix() > s.Exp {
		return nil
	}
	return &s
}

func (ws *webServer) auth(h func(http.ResponseWriter, *http.Request, *session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := ws.session(r)
		if s == nil {
			http.Error(w, "not signed in", http.StatusUnauthorized)
			return
		}
		h(w, r, s)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func (ws *webServer) me(w http.ResponseWriter, r *http.Request, s *session) {
	// transcribe is how many seconds of audio can be transcribed, 0 if none.
	transcribe := 0
	if geminiKey != "" {
		transcribe = maxTranscribeSeconds
	}
	me := map[string]any{"name": s.Name, "transcribe": transcribe, "transcriber": transcriberName}
	// The models in use, by what they do, for Preferences.
	if geminiKey != "" {
		models := map[string]string{"by": geminiName, "transcription": transcribeModel}
		if mcpClientID != "" {
			models["voice"] = geminiModel
		}
		me["models"] = models
	}
	writeJSON(w, me)
}

// ---- messages ------------------------------------------------------------

var messageName = regexp.MustCompile(`^(\d{8}-\d{6})-([A-Za-z0-9+._-]+)\.wav$`)

type messageInfo struct {
	ID      string  `json:"id"`
	Time    string  `json:"time"`
	Caller  string  `json:"caller"`
	Seconds float64 `json:"seconds"`
	Heard   bool    `json:"heard"` // the person has played it
}

func (ws *webServer) listMessages(w http.ResponseWriter, r *http.Request, s *session) {
	list := []messageInfo{}
	heard := map[string]bool{}
	if d, err := callDB(); err == nil {
		heard = heardBy(d, s.Sub)
	}
	for _, f := range listMessages() {
		name := filepath.Base(f)
		m := messageName.FindStringSubmatch(name)
		info, err := os.Stat(f)
		if m == nil || err != nil {
			continue
		}
		t, err := time.ParseInLocation("20060102-150405", m[1], time.Local)
		if err != nil {
			continue
		}
		list = append(list, messageInfo{ID: name, Time: t.Format(time.RFC3339), Caller: m[2],
			Seconds: wavSeconds(info.Size()), Heard: heard[name]})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID > list[j].ID }) // newest first
	writeJSON(w, list)
}

// deleteMessage removes a voicemail message. The call log keeps its entry.
func (ws *webServer) deleteMessage(w http.ResponseWriter, r *http.Request, s *session) {
	id := r.PathValue("id")
	if !messageName.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	if err := os.Remove(filepath.Join(messagesDir, id)); err != nil {
		if os.IsNotExist(err) {
			http.NotFound(w, r)
			return
		}
		log.Printf("delete message: %v", err)
		http.Error(w, "could not delete the message", http.StatusInternalServerError)
		return
	}
	forgetTrackTranscript("message", id)
	log.Printf("web: %s deleted message %s", s.Name, id)
	w.WriteHeader(http.StatusNoContent)
}

// sameOrigin refuses requests sent from other sites, for anything that
// changes state.
func (ws *webServer) sameOrigin(h func(http.ResponseWriter, *http.Request, *session)) func(http.ResponseWriter, *http.Request, *session) {
	return func(w http.ResponseWriter, r *http.Request, s *session) {
		if r.Header.Get("Origin") != ws.origin {
			http.Error(w, "bad origin", http.StatusForbidden)
			return
		}
		h(w, r, s)
	}
}

// getMessage serves a voicemail message as 16-bit PCM WAV, which every browser plays.
func (ws *webServer) getMessage(w http.ResponseWriter, r *http.Request, s *session) {
	id := r.PathValue("id")
	if !messageName.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	audio, err := readAlawWAV(filepath.Join(messagesDir, id))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, id, time.Time{}, bytes.NewReader(pcmWAV(audio)))
}

// wavSeconds is how long a recording of size bytes plays: 8000 A-law
// samples a second, after a 58-byte header.
func wavSeconds(size int64) float64 { return float64(max(size-58, 0)) / 8000 }

// messageSeconds is how long a saved message plays, 0 if it's gone.
func messageSeconds(name string) float64 { return savedSeconds(messagesDir, name) }

// savedSeconds is how long a recording saved in dir plays, 0 if it's gone.
func savedSeconds(dir, name string) float64 {
	if !messageName.MatchString(name) {
		return 0
	}
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return 0
	}
	return wavSeconds(info.Size())
}

func pcmWAV(alaw []byte) []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	w := func(v any) { _ = binary.Write(&b, le, v) }
	b.WriteString("RIFF")
	w(uint32(36 + 2*len(alaw)))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1))     // PCM
	w(uint16(1))     // mono
	w(uint32(8000))  // sample rate
	w(uint32(16000)) // byte rate
	w(uint16(2))     // block align
	w(uint16(16))    // bits per sample
	b.WriteString("data")
	w(uint32(2 * len(alaw)))
	for _, a := range alaw {
		w(alawToLinear(a))
	}
	return b.Bytes()
}

// ---- calls ---------------------------------------------------------------

// callPage is how many calls a page of the call log holds.
const callPage = 50

// callLog serves the call log a page at a time, newest first: the latest
// page, ?before=ID for the page older than a call, or ?after=ID for the calls
// since one.
func (ws *webServer) callLog(w http.ResponseWriter, r *http.Request, s *session) {
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	limit := callPage
	if after > 0 {
		limit = 500
	}
	writeJSON(w, callList(s.Sub, limit, before, after))
}

// callList is the call log as the person sub sees it: up to limit calls,
// newest first, older than before or newer than after, with what each has
// to play and whether Gemini was on it.
func callList(sub string, limit int, before, after int64) []callRecord {
	list := readCallLog(limit, before, after)
	if list == nil {
		list = []callRecord{}
	}
	if d, err := callDB(); err == nil {
		withMessages(d, list, heardBy(d, sub))
		seen := seenCalls(d, sub)
		for i := range list {
			list[i].New = list[i].ID > seen && list[i].Direction == "in" && list[i].Result == "missed"
		}
		outcomesOf(d, list)
		markTranscribed(d, list)
	}
	for i := range list {
		// Recordings deleted since go; the rest say how long they play.
		kept := list[i].Recordings[:0]
		for _, rec := range list[i].Recordings {
			if rec.Seconds = savedSeconds(recordingsDir, rec.Name); rec.Seconds > 0 {
				kept = append(kept, rec)
			}
		}
		list[i].Recordings = kept
	}
	return list
}

// callRecording is the request's recording, {name} of the call {id}; ok is
// false if the call has no such recording.
func callRecording(r *http.Request) (id int64, name string, ok bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	name = r.PathValue("name")
	if err != nil || !hasRecording(id, name) {
		return 0, "", false
	}
	return id, name, true
}

// hasRecording says whether name is a recording of the call logged as id.
func hasRecording(id int64, name string) bool {
	if !isRecordingName(name) {
		return false
	}
	d, err := callDB()
	if err != nil {
		log.Printf("call log: %v", err)
		return false
	}
	var n int
	return d.QueryRow(`SELECT COUNT(*) FROM recordings WHERE call = ? AND name = ?`, id, name).Scan(&n) == nil && n > 0
}

// getRecording serves a recording of a call as 16-bit PCM WAV.
func (ws *webServer) getRecording(w http.ResponseWriter, r *http.Request, s *session) {
	_, name, ok := callRecording(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	audio, err := readAlawWAV(filepath.Join(recordingsDir, name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(pcmWAV(audio)))
}

// deleteRecording removes a recording of a call. The call log keeps the call.
func (ws *webServer) deleteRecording(w http.ResponseWriter, r *http.Request, s *session) {
	id, name, ok := callRecording(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := os.Remove(filepath.Join(recordingsDir, name)); err != nil && !os.IsNotExist(err) {
		log.Printf("delete recording: %v", err)
		http.Error(w, "could not delete the recording", http.StatusInternalServerError)
		return
	}
	if d, err := callDB(); err == nil {
		if _, err := d.Exec(`DELETE FROM recordings WHERE name = ?`, name); err != nil {
			log.Printf("call log: %v", err)
		}
	}
	forgetTrackTranscript("recording", name)
	log.Printf("web: %s deleted recording %s of call %d", s.Name, name, id)
	w.WriteHeader(http.StatusNoContent)
}

// Bridge connects a call's audio to the browser: over WebRTC while that's up,
// otherwise over the WebSocket as 16-bit little-endian PCM at 8 kHz in 20 ms
// frames.
type Bridge struct {
	in       chan []byte  // A-law from the browser, to send
	out      chan []byte  // PCM to the browser, over the WebSocket
	attached atomic.Bool  // a page is attached to the call
	lostAt   atomic.Int64 // since when nothing has connected the call to a browser, Unix ns
	gaveUp   atomic.Bool
	rtc      atomic.Pointer[rtcLink]
	onlyRTC  atomic.Bool // the browser asked for WebRTC only: no WebSocket audio
}

func newBridge() *Bridge {
	return &Bridge{in: make(chan []byte, 16), out: make(chan []byte, 50)}
}

// reachable says whether anything connects the call to a browser: a page
// attached, or WebRTC audio.
func (b *Bridge) reachable() bool {
	return b.attached.Load() || b.viaRTC()
}

// viaRTC says whether the audio is going over WebRTC.
func (b *Bridge) viaRTC() bool {
	l := b.rtc.Load()
	return l != nil && l.up.Load()
}

// push queues a frame of PCM from the WebSocket.
func (b *Bridge) push(pcm []byte) {
	if b.viaRTC() || b.onlyRTC.Load() {
		return
	}
	a := make([]byte, len(pcm)/2)
	for i := range a {
		a[i] = linearToAlaw(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
	}
	b.pushAlaw(a)
}

// pushAlaw queues a frame of A-law from the browser. Under network jitter
// the queue is kept short so the delay doesn't build up.
func (b *Bridge) pushAlaw(a []byte) {
	a = append([]byte(nil), a...)
	for len(b.in) > 8 {
		select {
		case <-b.in:
		default:
		}
	}
	select {
	case b.in <- a:
	default:
	}
}

func (b *Bridge) next() []byte {
	select {
	case a := <-b.in:
		return a
	default:
		return nil
	}
}

func (b *Bridge) audio(p []byte) {
	if l := b.rtc.Load(); l != nil && l.up.Load() {
		l.send(p)
		return
	}
	if b.onlyRTC.Load() {
		return
	}
	pcm := make([]byte, 2*len(p))
	for i, a := range p {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(alawToLinear(a)))
	}
	select {
	case b.out <- pcm:
	default:
	}
}

func (b *Bridge) key(byte) {}
func (b *Bridge) close()   {}

// Finished says the call should end: nothing has connected it to a browser,
// no page and no WebRTC audio, for rejoinWithin.
func (b *Bridge) Finished() bool {
	if b.attached.Load() || b.viaRTC() {
		b.lostAt.Store(0)
		return false
	}
	now := time.Now().UnixNano()
	if b.lostAt.CompareAndSwap(0, now) || time.Duration(now-b.lostAt.Load()) < rejoinWithin {
		return false
	}
	if !b.gaveUp.Swap(true) {
		log.Printf("web: no page or audio came back to the call for %.0fs", rejoinWithin.Seconds())
	}
	return true
}

// ---- the line -------------------------------------------------------------

// serverStarted tells pages which run of the server they're connected to.
// Every deploy and every change to the settings restarts the server, so a
// page that sees it change reloads, into a new version if there is one.
var serverStarted = time.Now().UTC().Format(time.RFC3339Nano)

// linePing is how often the line stream pings an open page. The page treats
// three missed pings as a lost connection.
const linePing = 15 * time.Second

// A page's stream can stay open long after the page is gone: a laptop went to
// sleep, a phone lost its signal or froze the page. So pages say they're
// still there every lineBeat, and a page silent for lineStale stops counting
// as one that can answer calls, and its stream is closed.
var (
	lineBeat  = 10 * time.Second
	lineStale = 30 * time.Second
)

// lineWatcher is one open page's stream.
type lineWatcher struct {
	ch   chan lineState
	seen atomic.Int64 // when the page last said it's there, Unix ns; 0 before it first does
}

// publishLine passes a line state change to every open page. It runs on the
// phone's loop, so it never waits on a slow page: one that falls behind
// skips to the latest state.
func (ws *webServer) publishLine(s lineState) {
	ws.lineMu.Lock()
	defer ws.lineMu.Unlock()
	ws.line = s
	for _, lw := range ws.lineSubs {
		select {
		case <-lw.ch: // drop a state the page hasn't taken yet
		default:
		}
		lw.ch <- s
	}
}

// watchLine streams the line state to a page as server-sent events: the
// stream's ID first (an "id" event, for the page's heartbeats), the current
// state, then every change.
func (ws *webServer) watchLine(w http.ResponseWriter, r *http.Request, s *session) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	id := rand.Text()
	lw := &lineWatcher{ch: make(chan lineState, 1)}
	ws.lineMu.Lock()
	ws.lineSubs[id] = lw
	lw.ch <- ws.line
	ws.lineMu.Unlock()
	if ws.phone != nil {
		ws.phone.watchers.Add(1)
		defer ws.phone.watchers.Add(-1)
	}
	defer func() {
		ws.lineMu.Lock()
		delete(ws.lineSubs, id)
		ws.lineMu.Unlock()
	}()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	// retry: a dropped stream is tried again after a second, not the browser's
	// default of several.
	if _, err := fmt.Fprintf(w, "retry: 1000\nevent: id\ndata: %s\n\nevent: started\ndata: %s\n\n", id, serverStarted); err != nil {
		return
	}
	flusher.Flush()

	// A ping now and then keeps proxies from closing an idle stream, notices
	// a page that went away, and tells the page its link to us still works.
	keepalive := time.NewTicker(linePing)
	defer keepalive.Stop()
	check := time.NewTicker(lineStale / 6)
	defer check.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-check.C:
			// Pages from before heartbeats never send one; they count
			// until their stream closes.
			if seen := lw.seen.Load(); seen != 0 && time.Since(time.Unix(0, seen)) > lineStale {
				log.Printf("web: %s's page went quiet; it no longer answers calls", s.Name)
				return
			}
			continue
		case st := <-lw.ch:
			st.Mine = st.Sub != "" && st.Sub == s.Sub
			b, _ := json.Marshal(st)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
		case <-keepalive.C:
			if _, err := io.WriteString(w, "event: ping\ndata: 1\n\n"); err != nil {
				return
			}
		}
		flusher.Flush()
	}
}

// lineAlive is a page's heartbeat for its line stream. A stream that's gone
// answers 404, telling the page to open a new one.
func (ws *webServer) lineAlive(w http.ResponseWriter, r *http.Request, s *session) {
	ws.lineMu.Lock()
	lw := ws.lineSubs[r.URL.Query().Get("id")]
	ws.lineMu.Unlock()
	if lw == nil {
		http.Error(w, "no such stream", http.StatusNotFound)
		return
	}
	lw.seen.Store(time.Now().UnixNano())
	w.WriteHeader(http.StatusNoContent)
}

// toVoicemail has the voicemail answer the ringing call now.
func (ws *webServer) toVoicemail(w http.ResponseWriter, r *http.Request, s *session) {
	if ws.phone != nil {
		ws.phone.do(func() { ws.phone.sendToVoicemail(s.Name) })
	}
	w.WriteHeader(http.StatusNoContent)
}

// reregister registers the line again now, and says whether that worked.
func (ws *webServer) reregister(w http.ResponseWriter, r *http.Request, s *session) {
	ok := false
	if ws.phone != nil {
		ws.phone.do(func() {
			log.Printf("web: %s asked to register again", s.Name)
			ok = ws.phone.renew()
		})
	}
	writeJSON(w, map[string]bool{"registered": ok})
}

// getTranscript gives what the voice AI was asked to do on a call, what came of
// it, and what was said.
func (ws *webServer) getTranscript(w http.ResponseWriter, r *http.Request, s *session) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	t, ok := readTranscript(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	writeJSON(w, t)
}

// callVoices gives the names of the voice AIs that have been on calls in the
// log, for Recents to filter by.
func (ws *webServer) callVoices(w http.ResponseWriter, r *http.Request, s *session) {
	d, err := callDB()
	if err != nil {
		http.Error(w, "the call log is unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	writeJSON(w, voicesInLog(d))
}

// recordingTranscript gives the transcript of a call's recording: the saved
// one, or with POST, one made now if there's none yet.
func (ws *webServer) recordingTranscript(w http.ResponseWriter, r *http.Request, s *session) {
	id, name, ok := callRecording(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	list := readCallLog(1, id+1, 0)
	if len(list) == 0 || list[0].ID != id {
		http.NotFound(w, r)
		return
	}
	ws.trackTranscript(w, r, s, list[0], "recording", name)
}

// messageTranscript is recordingTranscript for a voicemail message.
func (ws *webServer) messageTranscript(w http.ResponseWriter, r *http.Request, s *session) {
	id := r.PathValue("id")
	m := messageName.FindStringSubmatch(id)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	ws.trackTranscript(w, r, s, callRecord{Direction: "in", Number: callerNumber(m[2])}, "message", id)
}

func (ws *webServer) trackTranscript(w http.ResponseWriter, r *http.Request, s *session, c callRecord, kind, name string) {
	w.Header().Set("Cache-Control", "private, no-cache")
	if r.Method != http.MethodPost {
		lines, ok := trackTranscript(kind, name)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"lines": lines})
		return
	}
	lines, err := transcribeTrack(r.Context(), s.Sub, c, kind, name)
	switch {
	case errors.Is(err, errGone):
		http.NotFound(w, r)
	case errors.Is(err, errTooLong):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, errBusy):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		log.Printf("web: transcribing %s %s for %s: %v", kind, name, s.Name, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
	default:
		log.Printf("web: %s had %s %s transcribed", s.Name, kind, name)
		writeJSON(w, map[string]any{"lines": lines})
	}
}
