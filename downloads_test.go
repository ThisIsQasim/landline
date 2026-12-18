package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// checkCallLogTools follows an AI call that's ended and gone into the log as
// id: the call log, its transcript and a download of its recording, over MCP
// and on the web.
func checkCallLogTools(t *testing.T, h *harness, id int64, name string) {
	t.Helper()
	var cl callLog
	if failed := h.tool("get_call_log", map[string]any{}, &cl); failed != "" {
		t.Fatalf("get_call_log: %s", failed)
	}
	if len(cl.Calls) != 1 {
		t.Fatalf("get_call_log: %+v", cl)
	}
	e := cl.Calls[0]
	if e.ID != id || e.Direction != "out" || e.Number != "03000000123" || e.Name != name || e.User != "Ann" ||
		!e.Gemini || e.Outcome != "booked for 8" || e.Message != nil || len(e.Recordings) != 1 || e.Recordings[0].Seconds <= 0 {
		t.Fatalf("logged %+v", e)
	}
	if h.tool("get_call_log", map[string]any{"before": id}, &cl) != "" || len(cl.Calls) != 0 {
		t.Fatalf("before the only call: %+v", cl)
	}

	var tr transcriptReport
	if failed := h.tool("get_transcript", map[string]any{"id": id}, &tr); failed != "" {
		t.Fatalf("get_transcript: %s", failed)
	}
	if tr.Task != "Book a table for 8" || tr.Outcome != "booked for 8" ||
		strings.Join(tr.Transcript, "|") != "them: Hello?|you: Is the table free?" {
		t.Fatalf("transcript %+v", tr)
	}
	if failed := h.tool("get_transcript", map[string]any{"id": id + 1}, &tr); !strings.Contains(failed, "no call") {
		t.Fatalf("no such call: %q", failed)
	}

	// The same on the web, for the person's Recents.
	web := signInAs(t, h.f, h.ui, "u1")
	var saved savedTranscript
	if code := getJSON(t, web, h.ui.URL+"/api/calls/"+itoa(id)+"/transcript", &saved); code != 200 ||
		saved.Task != "Book a table for 8" || len(saved.Lines) != 2 || saved.Lines[1] != (line{"you", "Is the table free?"}) {
		t.Fatalf("web transcript %d %+v", code, saved)
	}
	var list []callRecord
	if getJSON(t, web, h.ui.URL+"/api/calls", &list); len(list) != 1 || !list[0].Gemini || list[0].Outcome != "booked for 8" {
		t.Fatalf("web call log %+v", list)
	}
	if code := getJSON(t, http.DefaultClient, h.ui.URL+"/api/calls/"+itoa(id)+"/transcript", nil); code != http.StatusUnauthorized {
		t.Fatalf("transcript signed out: %d", code)
	}

	var dl downloadLink
	if failed := h.tool("download", map[string]any{"id": id, "name": "nope.wav"}, &dl); !strings.Contains(failed, "no message or recording") {
		t.Fatalf("unknown file: %q", failed)
	}
	rec := e.Recordings[0].Name
	if failed := h.tool("download", map[string]any{"id": id, "name": rec}, &dl); failed != "" {
		t.Fatalf("download: %s", failed)
	}
	if !strings.HasPrefix(dl.URL, h.ui.URL+"/download/") || dl.Filename != rec || dl.Seconds != e.Recordings[0].Seconds {
		t.Fatalf("link %+v", dl)
	}
	body, code, disp := fetch(t, dl.URL)
	if code != 200 || !strings.HasPrefix(body, "RIFF") || !strings.Contains(disp, rec) {
		t.Fatalf("download: %d %q %q", code, disp, body[:min(len(body), 4)])
	}
	if _, code, _ := fetch(t, strings.Replace(dl.URL, "sig=", "sig=00", 1)); code != 404 {
		t.Fatalf("tampered link: %d", code)
	}
	if _, code, _ := fetch(t, strings.Replace(dl.URL, "/recording/", "/message/", 1)); code != 404 {
		t.Fatalf("link for another kind: %d", code)
	}
	old := time.Now().Add(-time.Second)
	if _, code, _ := fetch(t, h.ui.URL+downloadPath(id, "recording", rec, old)); code != http.StatusGone {
		t.Fatalf("expired link: %d", code)
	}
}

func fetch(t *testing.T, u string) (body string, code int, disposition string) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), resp.StatusCode, resp.Header.Get("Content-Disposition")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// A link to a voicemail message serves it from the messages, and a link
// for a name that isn't a saved file's is refused.
func TestDownloadMessage(t *testing.T) {
	setupDirs(t)
	if err := os.MkdirAll(messagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "20261218-140500-03214567890.wav"
	if err := os.WriteFile(filepath.Join(messagesDir, name), alawWAV(bytes.Repeat([]byte{0xD5}, 8000)), 0o644); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /download/{id}/{kind}/{name}", download)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	exp := time.Now().Add(time.Minute)
	body, code, _ := fetch(t, srv.URL+downloadPath(3, "message", name, exp))
	if code != 200 || len(body) != 44+16000 {
		t.Fatalf("message: %d, %d bytes", code, len(body))
	}
	if _, code, _ := fetch(t, srv.URL+downloadPath(3, "recording", name, exp)); code != 404 {
		t.Fatalf("as a recording: %d", code)
	}
	if _, code, _ := fetch(t, srv.URL+downloadPath(3, "message", "../calls.db", exp)); code != 404 {
		t.Fatalf("outside the messages: %d", code)
	}
}
