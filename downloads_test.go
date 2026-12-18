package main

import (
	"bytes"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
	if e.ID != id || e.Direction != "out" || e.Number != "03000000123" || e.Name != name || e.User != "Ann" || e.Agent != "ai" ||
		e.VoiceAI != voiceName || !e.Transcript || e.Outcome != "booked for 8" || e.Message != nil || len(e.Recordings) != 1 || e.Recordings[0].Seconds <= 0 {
		t.Fatalf("logged %+v", e)
	}
	if h.tool("get_call_log", map[string]any{"before": id}, &cl) != "" || len(cl.Calls) != 0 {
		t.Fatalf("before the only call: %+v", cl)
	}

	var tr transcriptReport
	if failed := h.tool("get_transcript", map[string]any{"id": id}, &tr); failed != "" {
		t.Fatalf("get_transcript: %s", failed)
	}
	if tr.VoiceAI != voiceName || tr.Task != "Book a table for 8" || tr.Outcome != "booked for 8" ||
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
	if getJSON(t, web, h.ui.URL+"/api/calls", &list); len(list) != 1 || list[0].Voice != voiceName || !list[0].Transcript || list[0].Outcome != "booked for 8" {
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

// A call log from before calls kept the mode they were placed in and the
// voice AI's name gains the columns, filled in where it can tell, and keeps
// its calls.
func TestColumnsAdded(t *testing.T) {
	setupDirs(t)
	old, err := sql.Open("sqlite", "file:"+callLogPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE calls (id INTEGER PRIMARY KEY, time TEXT NOT NULL, direction TEXT NOT NULL,
		number TEXT NOT NULL, result TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', seconds REAL NOT NULL DEFAULT 0,
		user TEXT NOT NULL DEFAULT '', message TEXT NOT NULL DEFAULT '');
		INSERT INTO calls (time, direction, number, result) VALUES ('2026-12-01T10:00:00Z', 'out', '03000000123', 'answered'), ('2026-12-01T11:00:00Z', 'in', '03000000125', 'missed');
		CREATE TABLE transcripts (call INTEGER PRIMARY KEY, task TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT '', lines TEXT NOT NULL DEFAULT '[]');
		INSERT INTO transcripts (call, task, outcome) VALUES (1, 'Ask the hours', 'open till 9')`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	if list := readCallLog(5, 0, 0); len(list) != 2 || list[1].Agent != "ai" || list[1].Voice != "Gemini" || list[1].Number != "03000000123" ||
		list[0].Agent != "" || list[0].Voice != "" {
		t.Fatalf("old log %+v", list)
	}
	if tr, ok := readTranscript(1); !ok || tr.Outcome != "open till 9" {
		t.Fatalf("old transcript %+v", tr)
	}
	d, _ := callDB()
	id := insertCall(d, callRecord{Time: "2026-12-02T10:00:00Z", Direction: "out", Number: "03000000124", Result: "answered", Agent: "screened_hand_over", Voice: "Other"})
	if list := readCallLog(5, 0, 0); len(list) != 3 || list[0].ID != id || list[0].Agent != "screened_hand_over" || list[0].Voice != "Other" {
		t.Fatalf("log %+v", list)
	}
}

// get_call_log searches and filters as Recents does, reading on past a page
// of calls that don't match.
func TestCallLogFilters(t *testing.T) {
	h := newHarness(t, "ws://127.0.0.1:1")
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][]string{{"u1", "03001112222", "Sara Khan", ""}, {"u1", "04235761234", "City Dental Clinic", "City Dental Clinic"}} {
		if _, err := d.Exec(`INSERT INTO contacts (user, key, name, number, org) VALUES (?, ?, ?, ?, ?)`, c[0], numberKey(c[1]), c[2], c[1], c[3]); err != nil {
			t.Fatal(err)
		}
	}
	voices := map[string]string{"ai": voiceName, "screened_hand_over": "Other"}
	add := func(dir, number, result, user, agent string) int64 {
		return insertCall(d, callRecord{Time: "2026-12-18T10:00:00Z", Direction: dir, Number: number, Result: result, User: user, Agent: agent, Voice: voices[agent]})
	}
	sara := add("in", "03001112222", "missed", "", "")
	dentist := add("out", "04235761234", "answered", "Ann", "ai")
	handOver := add("out", "03007776666", "answered", "Ann", "hand_over")
	screened := add("out", "03007776666", "answered", "Ann", "screened_hand_over")
	saveTranscript(dentist, savedTranscript{Task: "Book a cleaning"})
	for range 150 { // a page and a half of calls no filter below wants
		add("in", "03339998888", "answered", "Bob", "")
	}
	ids := func(args map[string]any) (got []int64, failed string) {
		var cl callLog
		if failed = h.tool("get_call_log", args, &cl); failed != "" {
			return nil, failed
		}
		for _, c := range cl.Calls {
			got = append(got, c.ID)
		}
		return got, ""
	}
	for _, tc := range []struct {
		args map[string]any
		want []int64
	}{
		{map[string]any{"search": "sara"}, []int64{sara}},
		{map[string]any{"search": "city den"}, []int64{dentist}},
		{map[string]any{"search": "5761"}, []int64{dentist}},
		{map[string]any{"filters": []string{"agent"}}, []int64{screened, handOver, dentist}},
		{map[string]any{"filters": []string{"ai"}}, []int64{dentist}},
		{map[string]any{"filters": []string{"transcript"}}, []int64{dentist}},
		{map[string]any{"voice_ai": voiceName}, []int64{dentist}},
		{map[string]any{"voice_ai": "other", "filters": []string{"outgoing"}}, []int64{screened}},
		{map[string]any{"voice_ai": "nobody"}, nil},
		{map[string]any{"filters": []string{"hand_over"}}, []int64{handOver}},
		{map[string]any{"filters": []string{"screened_hand_over", "outgoing"}}, []int64{screened}},
		{map[string]any{"filters": []string{"missed", "known"}}, []int64{sara}},
		{map[string]any{"filters": []string{"corporate"}}, []int64{dentist}},
		{map[string]any{"filters": []string{"mine", "outgoing"}}, []int64{screened, handOver, dentist}},
		{map[string]any{"filters": []string{"known"}, "search": "khan"}, []int64{sara}},
		{map[string]any{"filters": []string{"known"}, "before": dentist}, []int64{sara}},
		{map[string]any{"filters": []string{"incoming", "unknown"}, "limit": 3}, []int64{screened + 150, screened + 149, screened + 148}},
	} {
		got, failed := ids(tc.args)
		if failed != "" || !slices.Equal(got, tc.want) {
			t.Errorf("%v: %v %q, want %v", tc.args, got, failed, tc.want)
		}
	}
	if _, failed := ids(map[string]any{"filters": []string{"nope"}}); !strings.Contains(failed, "isn't a filter") {
		t.Errorf("unknown filter: %q", failed)
	}
	// Recents gets the names to filter by.
	var names []string
	if code := getJSON(t, signInAs(t, h.f, h.ui, "u1"), h.ui.URL+"/api/calls/voices", &names); code != 200 || !slices.Equal(names, []string{voiceName, "Other"}) {
		t.Errorf("voices %d %v", code, names)
	}
}
