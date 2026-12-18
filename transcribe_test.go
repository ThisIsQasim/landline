package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTranscriber is a Gemini that answers generateContent with lines, after
// checking the request carries the audio, the prompt and the schema. It
// counts the requests, and holds each until release is closed.
func fakeTranscriber(t *testing.T, lines []line, release chan struct{}) (calls *atomic.Int32, prompts chan string) {
	t.Helper()
	calls, prompts = new(atomic.Int32), make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Contents []struct {
				Parts []struct {
					InlineData *struct {
						MimeType string `json:"mime_type"`
						Data     string `json:"data"`
					} `json:"inline_data"`
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"contents"`
			GenerationConfig struct {
				ResponseMimeType string          `json:"responseMimeType"`
				ResponseSchema   json.RawMessage `json:"responseSchema"`
			} `json:"generationConfig"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil || len(req.Contents) != 1 || len(req.Contents[0].Parts) != 2 {
			t.Errorf("request %.200s", body)
			http.Error(w, "bad request", 400)
			return
		}
		audio, prompt := req.Contents[0].Parts[0], req.Contents[0].Parts[1].Text
		wav, _ := base64.StdEncoding.DecodeString(audio.InlineData.Data)
		if r.URL.Path != "/models/"+transcribeModel+":generateContent" || r.Header.Get("X-Goog-Api-Key") != "k" ||
			audio.InlineData.MimeType != "audio/wav" || !bytes.HasPrefix(wav, []byte("RIFF")) ||
			req.GenerationConfig.ResponseMimeType != "application/json" || !bytes.Contains(req.GenerationConfig.ResponseSchema, []byte(`"us"`)) {
			t.Errorf("request to %s: %s, %d bytes of audio, %s", r.URL.Path, audio.InlineData.MimeType, len(wav), req.GenerationConfig.ResponseSchema)
		}
		prompts <- prompt
		if release != nil {
			<-release
		}
		text, _ := json.Marshal(lines)
		json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"parts": []any{map[string]string{"text": string(text)}}}, "finishReason": "STOP"}}})
	}))
	t.Cleanup(srv.Close)
	old := geminiAPI
	geminiAPI = srv.URL
	t.Cleanup(func() { geminiAPI = old })
	return calls, prompts
}

func post(t *testing.T, c *http.Client, origin, u string) (body string, code int) {
	t.Helper()
	req, _ := http.NewRequest("POST", u, nil)
	req.Header.Set("Origin", origin)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b), res.StatusCode
}

// A recording is transcribed once when asked, however many ask at once, and
// then shows as transcribed in Recents and over MCP, until it's deleted.
func TestTranscribeRecording(t *testing.T) {
	h := newHarness(t, "ws://127.0.0.1:1")
	release := make(chan struct{})
	calls, prompts := fakeTranscriber(t, []line{{"them", "Hello, City Dental Clinic."}, {"us", " Is there a slot tomorrow? "}, {"them", "جی، 8 بجے"}, {"us", "  "}}, release)
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO contacts (user, key, name, number, org) VALUES ('u1', ?, 'City Dental Clinic', '04235761234', '')`, numberKey("04235761234")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(recordingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "20261218-140500-04235761234.wav"
	if err := os.WriteFile(filepath.Join(recordingsDir, name), alawWAV(bytes.Repeat([]byte{0xD5}, 16000)), 0o644); err != nil {
		t.Fatal(err)
	}
	id := insertCall(d, callRecord{Time: "2026-12-18T14:05:00Z", Direction: "out", Number: "04235761234", Result: "answered", User: "Ann",
		Recordings: []recording{{Name: name}}})
	web := signInAs(t, h.f, h.ui, "u1")
	u := h.ui.URL + "/api/calls/" + itoa(id) + "/recordings/" + name + "/transcript"
	if code := getJSON(t, web, u, nil); code != 404 {
		t.Fatalf("before: %d", code)
	}

	// Two pages ask at once: Gemini hears it once.
	var wg sync.WaitGroup
	results := make([]string, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, code := post(t, web, h.ui.URL, u)
			results[i] = itoa(int64(code)) + " " + body
		}()
	}
	prompt := <-prompts
	time.Sleep(100 * time.Millisecond) // the second request waits on the first
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("Gemini asked %d times", n)
	}
	for _, r := range results {
		if !strings.HasPrefix(r, "200 ") || !strings.Contains(r, `"speaker":"us","text":"Is there a slot tomorrow?"`) || strings.Count(r, `"speaker"`) != 3 {
			t.Fatalf("transcribed: %s", r)
		}
	}
	if !strings.Contains(prompt, "Ann made from our line to City Dental Clinic") || !strings.Contains(prompt, "Urdu in Urdu script") {
		t.Fatalf("prompt: %s", prompt)
	}

	var saved struct{ Lines []line }
	if code := getJSON(t, web, u, &saved); code != 200 || len(saved.Lines) != 3 || saved.Lines[2] != (line{"them", "جی، 8 بجے"}) {
		t.Fatalf("saved %d %+v", code, saved)
	}
	var list []callRecord
	if getJSON(t, web, h.ui.URL+"/api/calls", &list); len(list) != 1 || len(list[0].Recordings) != 1 || !list[0].Recordings[0].Transcribed {
		t.Fatalf("Recents %+v", list)
	}
	var cl callLog
	if h.tool("get_call_log", map[string]any{"filters": []string{"transcript"}}, &cl) != "" || len(cl.Calls) != 1 || !cl.Calls[0].Transcript || !cl.Calls[0].Recordings[0].Transcribed {
		t.Fatalf("get_call_log %+v", cl)
	}
	var tr transcriptReport
	if failed := h.tool("get_transcript", map[string]any{"id": id}, &tr); failed != "" || len(tr.Recordings) != 1 || tr.Recordings[0].Name != name ||
		strings.Join(tr.Recordings[0].Transcript, "|") != "them: Hello, City Dental Clinic.|us: Is there a slot tomorrow?|them: جی، 8 بجے" || tr.Transcript != nil {
		t.Fatalf("get_transcript %q %+v", failed, tr)
	}

	// Asked again, it's the saved one.
	if _, code := post(t, web, h.ui.URL, u); code != 200 || calls.Load() != 1 {
		t.Fatalf("again: %d, Gemini asked %d times", code, calls.Load())
	}
	// From another site, nothing happens.
	if _, code := post(t, web, "https://elsewhere.example", u); code != 403 {
		t.Fatalf("from another site: %d", code)
	}
	// Deleted, the transcript goes with it.
	req, _ := http.NewRequest("DELETE", h.ui.URL+"/api/calls/"+itoa(id)+"/recordings/"+name, nil)
	req.Header.Set("Origin", h.ui.URL)
	if res, err := web.Do(req); err != nil || res.StatusCode != 204 {
		t.Fatalf("delete: %v %v", err, res)
	}
	if _, ok := trackTranscript("recording", name); ok {
		t.Fatal("the transcript outlived its recording")
	}
}

// A voicemail message is transcribed as the caller's, and too long a
// recording isn't sent at all.
func TestTranscribeMessage(t *testing.T) {
	h := newHarness(t, "ws://127.0.0.1:1")
	calls, prompts := fakeTranscriber(t, []line{{"us", "Hi, it's Sara, call me back."}}, nil)
	if err := os.MkdirAll(messagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "20261218-150000-03001112222.wav"
	if err := os.WriteFile(filepath.Join(messagesDir, name), alawWAV(bytes.Repeat([]byte{0xD5}, 8000)), 0o644); err != nil {
		t.Fatal(err)
	}
	d, _ := callDB()
	insertCall(d, callRecord{Time: "2026-12-18T15:00:00Z", Direction: "in", Number: "03001112222", Result: "message", Message: name})
	web := signInAs(t, h.f, h.ui, "u1")
	body, code := post(t, web, h.ui.URL, h.ui.URL+"/api/messages/"+name+"/transcript")
	// Everything in a message is the caller's, whatever Gemini says.
	if code != 200 || body != `{"lines":[{"speaker":"them","text":"Hi, it's Sara, call me back."}]}`+"\n" {
		t.Fatalf("message: %d %s", code, body)
	}
	if p := <-prompts; !strings.Contains(p, "voicemail message the other person left") {
		t.Fatalf("prompt: %s", p)
	}
	var list []callRecord
	if getJSON(t, web, h.ui.URL+"/api/calls", &list); len(list) != 1 || !list[0].MessageTranscribed {
		t.Fatalf("Recents %+v", list)
	}
	if _, code := post(t, web, h.ui.URL, h.ui.URL+"/api/messages/20261218-150000-0300.wav/transcript"); code != 404 {
		t.Fatalf("no such message: %d", code)
	}

	long := "20261218-160000-03001112222.wav"
	if err := os.WriteFile(filepath.Join(messagesDir, long), alawWAV(make([]byte, maxTranscribeBytes/2+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, code := post(t, web, h.ui.URL, h.ui.URL+"/api/messages/"+long+"/transcript"); code != 413 || calls.Load() != 1 {
		t.Fatalf("too long: %d, Gemini asked %d times", code, calls.Load())
	}
}

// /api/me says what can be transcribed and which models are in use, by
// what's set up.
func TestMeModels(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)
	c := signIn(t, ui)
	oldKey, oldClient := geminiKey, mcpClientID
	t.Cleanup(func() { geminiKey, mcpClientID = oldKey, oldClient })

	type me struct {
		Transcribe  int
		Transcriber string
		Models      map[string]string
	}
	for _, tc := range []struct {
		key, client string
		want        map[string]string
	}{
		{"", "", nil},
		{"k", "", map[string]string{"by": geminiName, "transcription": transcribeModel}},
		{"k", "landline", map[string]string{"by": geminiName, "transcription": transcribeModel, "voice": geminiModel}},
	} {
		geminiKey, mcpClientID = tc.key, tc.client
		var m me
		getJSON(t, c, ui.URL+"/api/me", &m)
		if !reflect.DeepEqual(m.Models, tc.want) || (m.Transcribe > 0) != (tc.key != "") || m.Transcriber != geminiName {
			t.Errorf("key %q, client %q: %+v", tc.key, tc.client, m)
		}
	}
}

// A busy Gemini is asked again, a few times; still busy, the person is told
// so with a 503, and asking later works.
func TestTranscribeBusy(t *testing.T) {
	h := newHarness(t, "ws://127.0.0.1:1")
	oldWait := transcribeWait
	transcribeWait = time.Millisecond
	t.Cleanup(func() { transcribeWait = oldWait })
	var calls, busyFor atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= busyFor.Load() {
			status := http.StatusServiceUnavailable
			if calls.Load()%2 == 0 {
				status = http.StatusTooManyRequests
			}
			http.Error(w, `{"error":{"message":"This model is currently experiencing high demand."}}`, status)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"parts": []any{map[string]string{"text": `[{"speaker":"them","text":"Call me back."}]`}}}}}})
	}))
	t.Cleanup(srv.Close)
	oldAPI := geminiAPI
	geminiAPI = srv.URL
	t.Cleanup(func() { geminiAPI = oldAPI })

	if err := os.MkdirAll(messagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "20261218-150000-03001112222.wav"
	if err := os.WriteFile(filepath.Join(messagesDir, name), alawWAV(bytes.Repeat([]byte{0xD5}, 8000)), 0o644); err != nil {
		t.Fatal(err)
	}
	web := signInAs(t, h.f, h.ui, "u1")
	u := h.ui.URL + "/api/messages/" + name + "/transcript"

	busyFor.Store(int32(transcribeTries))
	if _, code := post(t, web, h.ui.URL, u); code != http.StatusServiceUnavailable || calls.Load() != int32(transcribeTries) {
		t.Fatalf("busy every try: %d after %d calls", code, calls.Load())
	}
	if code := getJSON(t, web, u, nil); code != http.StatusNotFound {
		t.Fatalf("nothing saved while busy: %d", code)
	}

	calls.Store(0)
	busyFor.Store(int32(transcribeTries - 1))
	if body, code := post(t, web, h.ui.URL, u); code != 200 || !strings.Contains(body, "Call me back.") || calls.Load() != int32(transcribeTries) {
		t.Fatalf("busy, then not: %d %s after %d calls", code, body, calls.Load())
	}
}
