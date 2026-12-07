package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUnread(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)

	leave := func(caller string) string {
		v := newVoicemail(caller)
		drain(v)
		v.next()
		v.audio(bytes.Repeat([]byte{0x12}, 8000))
		v.key('#')
		return v.saved
	}
	miss := func() { logCall(&Call{caller: "sip:03000000123@x", started: time.Now()}, time.Now()) }
	post := func(c *http.Client, path, body string) int {
		req, _ := http.NewRequest(http.MethodPost, ui.URL+path, strings.NewReader(body))
		req.Header.Set("Origin", ui.URL)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	type counts struct{ Messages, Missed int }
	unread := func(c *http.Client) (n counts) {
		getJSON(t, c, ui.URL+"/api/unread", &n)
		return n
	}

	// What was there before someone first looks counts as seen.
	leave("sip:+923001111111@x")
	miss()
	sam := signIn(t, ui)
	if n := unread(sam); n != (counts{}) {
		t.Fatalf("first look: %+v", n)
	}
	f.sub, f.name = "u2", "Ann"
	ann := signIn(t, ui)
	unread(ann)

	// New ones count for everyone.
	m1 := leave("sip:+923002222222@x")
	time.Sleep(1100 * time.Millisecond) // message names are by the second
	m2 := leave("sip:+923003333333@x")
	miss()
	miss()
	if n := unread(sam); n != (counts{2, 2}) {
		t.Fatalf("sam after new calls: %+v", n)
	}
	var msgs []messageInfo
	getJSON(t, sam, ui.URL+"/api/messages", &msgs)
	if len(msgs) != 3 || msgs[0].ID != m2 || msgs[0].Heard || msgs[1].Heard || !msgs[2].Heard {
		t.Fatalf("messages = %+v", msgs)
	}
	var calls []callRecord
	getJSON(t, sam, ui.URL+"/api/calls", &calls)
	if len(calls) != 3 || !calls[0].New || !calls[1].New || calls[2].New {
		t.Fatalf("calls = %+v", calls)
	}

	// Playing a message and seeing Recents is per person.
	if code := post(sam, "/api/messages/"+m1+"/heard", ""); code != http.StatusNoContent {
		t.Fatalf("heard: %d", code)
	}
	if code := post(sam, "/api/calls/seen", `{"id":`+strconv.FormatInt(calls[1].ID, 10)+`}`); code != http.StatusNoContent {
		t.Fatalf("seen: %d", code)
	}
	if n := unread(sam); n != (counts{1, 1}) {
		t.Fatalf("sam after catching up: %+v", n)
	}
	if n := unread(ann); n != (counts{2, 2}) {
		t.Fatalf("ann: %+v", n)
	}
	// Seeing an older point doesn't go back.
	post(sam, "/api/calls/seen", `{"id":1}`)
	if n := unread(sam); n.Missed != 1 {
		t.Fatalf("seen went back: %+v", n)
	}
	// Changes need this site's origin.
	req, _ := http.NewRequest(http.MethodPost, ui.URL+"/api/messages/"+m2+"/heard", nil)
	req.Header.Set("Origin", "https://evil.example")
	if resp, err := sam.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("heard from another origin: %v %v", resp.StatusCode, err)
	}
	// The line stream carries the newest call log entry.
	if logged.Load() != calls[0].ID {
		t.Fatalf("logged = %d, want %d", logged.Load(), calls[0].ID)
	}
}

func TestCallLogPages(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)
	c := signIn(t, ui)

	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	for range callPage + 20 {
		insertCall(d, callRecord{Time: time.Now().Format(time.RFC3339), Direction: "out", Number: "0510000567", Result: "answered"})
	}
	var first, second, newer []callRecord
	getJSON(t, c, ui.URL+"/api/calls", &first)
	if len(first) != callPage || first[0].ID != callPage+20 || first[callPage-1].ID != 21 {
		t.Fatalf("first page: %d rows, %d to %d", len(first), first[0].ID, first[len(first)-1].ID)
	}
	getJSON(t, c, ui.URL+"/api/calls?before=21", &second)
	if len(second) != 20 || second[0].ID != 20 || second[19].ID != 1 {
		t.Fatalf("second page: %d rows", len(second))
	}
	insertCall(d, callRecord{Time: time.Now().Format(time.RFC3339), Direction: "in", Number: "0510000567", Result: "missed"})
	insertCall(d, callRecord{Time: time.Now().Format(time.RFC3339), Direction: "in", Number: "0510000567", Result: "missed"})
	getJSON(t, c, ui.URL+"/api/calls?after="+strconv.Itoa(callPage+20), &newer)
	if len(newer) != 2 || newer[0].ID != callPage+22 || !newer[0].New {
		t.Fatalf("newer: %+v", newer)
	}
}

func TestCallLogMessages(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)
	c := signIn(t, ui)
	getJSON(t, c, ui.URL+"/api/unread", &struct{}{}) // the first look: nothing yet

	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	save := func(at time.Time, caller string, secs int) string {
		if err := os.MkdirAll(messagesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		name := at.Format("20060102-150405") + "-" + caller + ".wav"
		if err := os.WriteFile(filepath.Join(messagesDir, name), alawWAV(make([]byte, secs*8000)), 0o644); err != nil {
			t.Fatal(err)
		}
		return name
	}
	now := time.Now().Truncate(time.Second)
	// A call that names its message; one from before calls named theirs,
	// whose message ended a minute after it started; and a missed call from
	// another number, which a message of a third number is too late for.
	named := save(now.Add(-time.Hour), "+923000000123", 2)
	insertCall(d, callRecord{Time: now.Add(-time.Hour - time.Minute).Format(time.RFC3339), Direction: "in", Number: "+923000000123", Result: "message", Message: named})
	legacy := save(now.Add(-29*time.Minute), "+923005555555", 3)
	insertCall(d, callRecord{Time: now.Add(-30 * time.Minute).Format(time.RFC3339), Direction: "in", Number: "+923005555555", Result: "missed"})
	save(now.Add(-5*time.Minute), "+923009999999", 1)
	insertCall(d, callRecord{Time: now.Add(-20 * time.Minute).Format(time.RFC3339), Direction: "in", Number: "+923009999999", Result: "missed"})

	calls := func() (list []callRecord) {
		getJSON(t, c, ui.URL+"/api/calls", &list)
		if len(list) != 3 {
			t.Fatalf("calls = %+v", list)
		}
		return list
	}
	list := calls()
	if m := list[0]; m.Message != "" || m.Result != "missed" {
		t.Fatalf("too late a message went with a call: %+v", m)
	}
	if m := list[1]; m.Message != legacy || m.Result != "message" || m.MessageSeconds != 3 || !m.Unheard {
		t.Fatalf("legacy message: %+v", m)
	}
	if m := list[2]; m.Message != named || m.MessageSeconds != 2 || !m.Unheard {
		t.Fatalf("named message: %+v", m)
	}

	// Played, it's heard; deleted, the call stays without it.
	req, _ := http.NewRequest(http.MethodPost, ui.URL+"/api/messages/"+named+"/heard", nil)
	req.Header.Set("Origin", ui.URL)
	if resp, err := c.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("heard: %v %v", resp, err)
	}
	req, _ = http.NewRequest(http.MethodDelete, ui.URL+"/api/messages/"+legacy, nil)
	req.Header.Set("Origin", ui.URL)
	if resp, err := c.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %v %v", resp, err)
	}
	list = calls()
	if m := list[2]; m.Unheard {
		t.Fatalf("played message still unheard: %+v", m)
	}
	if m := list[1]; m.Message != "" || m.MessageSeconds != 0 {
		t.Fatalf("deleted message still there: %+v", m)
	}
}
