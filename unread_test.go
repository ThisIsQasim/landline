package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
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
