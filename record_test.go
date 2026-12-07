package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func alawOf(v int16, n int) []byte { return bytes.Repeat([]byte{linearToAlaw(v)}, n) }

// Both sides are mixed, and only while recording is on.
func TestRecorderMixes(t *testing.T) {
	r := &recorder{}
	r.hear(alawOf(1000, chunkSize))
	r.tick(alawOf(2000, chunkSize))
	if len(r.segments) != 0 || len(r.heard) != 0 {
		t.Fatalf("recorded while off: %d segments, %d held", len(r.segments), len(r.heard))
	}

	r.on = true
	r.segments = []recSegment{{}}
	r.hear(alawOf(1000, chunkSize))
	r.tick(alawOf(2000, chunkSize))
	r.tick(nil) // nothing either way: silence
	track := r.segments[0].track
	if len(track) != 2*chunkSize {
		t.Fatalf("track is %d bytes, want %d", len(track), 2*chunkSize)
	}
	if got := alawToLinear(track[0]); abs(int(got)-3000) > 100 {
		t.Errorf("mixed sample = %d, want about 3000", got)
	}
	if got := alawToLinear(track[chunkSize]); abs(int(got)) > 16 {
		t.Errorf("silent sample = %d", got)
	}

	// Loud on both sides clips rather than wrapping round.
	r.hear(alawOf(30000, chunkSize))
	r.tick(alawOf(30000, chunkSize))
	if got := alawToLinear(r.segments[0].track[2*chunkSize]); got < 30000 {
		t.Errorf("clipped sample = %d", got)
	}

	// A burst from the other side is held only up to heardMax.
	r.hear(alawOf(1000, 20*chunkSize))
	if len(r.heard) != heardMax {
		t.Errorf("held %d bytes, want %d", len(r.heard), heardMax)
	}
}

// recordedMedia is a call's media, connected at from, that recorded
// segments of the given lengths in seconds, and has stopped.
func recordedMedia(t *testing.T, number string, from time.Time, secs ...int) *Media {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	m := &Media{conn: conn, flow: newBridge(), done: make(chan struct{})}
	for _, n := range secs {
		m.Record(true, number, from)
		if !m.Recording() {
			t.Fatal("not recording")
		}
		m.Record(true, number, from) // already on: the same segment
		for range n * 50 {
			m.rec.hear(alawOf(1000, chunkSize))
			m.rec.tick(alawOf(2000, chunkSize))
		}
		m.Record(false, number, from)
		m.rec.tick(alawOf(2000, chunkSize)) // off: not kept
	}
	m.Stop()
	return m
}

func TestRecordingSegmentsSavedWhenAudioStops(t *testing.T) {
	setupDirs(t)
	from := time.Now().Add(-90 * time.Second)
	m := recordedMedia(t, "+92 300 0000123", from, 2, 0, 3)
	saved := m.Saved()
	if len(saved) != 2 {
		t.Fatalf("saved %+v, want the 2 segments long enough to keep", saved)
	}
	if saved[0].Name == saved[1].Name {
		t.Fatalf("segments share a file: %s", saved[0].Name)
	}
	for i, want := range []int{2, 3} {
		if !isRecordingName(saved[i].Name) || saved[i].At != 90 {
			t.Errorf("segment %d = %+v", i, saved[i])
		}
		audio, err := readAlawWAV(filepath.Join(recordingsDir, saved[i].Name))
		if err != nil {
			t.Fatal(err)
		}
		if len(audio) != want*8000 {
			t.Errorf("segment %d is %d samples, want %d", i, len(audio), want*8000)
		}
	}
}

func TestCallRecordingAPI(t *testing.T) {
	setupDirs(t)
	start := time.Now().Add(-time.Minute)
	out := &Call{outgoing: true, number: "03000000123", user: "Sam", started: start, connectedAt: start,
		media: recordedMedia(t, "03000000123", start, 2, 1)}
	out.report("ended", "hung up")
	rec, ok := logCall(out, start.Add(30*time.Second))
	if !ok || len(rec.Recordings) != 2 {
		t.Fatalf("logged %+v", rec)
	}
	// A call without any.
	logCall(&Call{outgoing: true, number: "0510000567", started: start, connectedAt: start}, start.Add(5*time.Second))

	f := newFakeOIDC(t, "Sam")
	ui := httptest.NewUnstartedServer(nil)
	ui.Start()
	defer ui.Close()
	setupWeb(t, f, ui, nil)
	c := signIn(t, ui)

	var list []callRecord
	getJSON(t, c, ui.URL+"/api/calls", &list)
	if len(list) != 2 || len(list[0].Recordings) != 0 || len(list[1].Recordings) != 2 ||
		list[1].Recordings[0].Seconds != 2 || list[1].Recordings[1].Seconds != 1 || list[1].Recordings[0].At != 60 {
		t.Fatalf("call log = %+v", list)
	}
	base := ui.URL + "/api/calls/" + strconv.FormatInt(rec.ID, 10) + "/recordings/"
	first, second := rec.Recordings[0].Name, rec.Recordings[1].Name

	resp, err := c.Get(base + first)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "audio/wav" || resp.ContentLength != 44+2*2*8000 {
		t.Fatalf("recording: %d %s, %d bytes", resp.StatusCode, resp.Header.Get("Content-Type"), resp.ContentLength)
	}
	// Only under its own call.
	if resp, err := c.Get(ui.URL + "/api/calls/" + strconv.FormatInt(rec.ID+1, 10) + "/recordings/" + first); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("recording under another call: %v %v", resp.StatusCode, err)
	}

	del := func(u, origin string) int {
		req, _ := http.NewRequest(http.MethodDelete, u, nil)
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
	if code := del(base+first, "https://evil.example"); code != http.StatusForbidden {
		t.Fatalf("delete from another origin: %d", code)
	}
	if code := del(base+first, ui.URL); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if _, err := os.Stat(filepath.Join(recordingsDir, first)); !os.IsNotExist(err) {
		t.Fatalf("recording still there: %v", err)
	}
	if code := del(base+first, ui.URL); code != http.StatusNotFound {
		t.Fatalf("second delete: %d", code)
	}
	list = nil
	getJSON(t, c, ui.URL+"/api/calls", &list)
	if len(list[1].Recordings) != 1 || list[1].Recordings[0].Name != second || list[1].Seconds != 30 {
		t.Fatalf("call log after the delete = %+v", list)
	}
	// A file gone from the disk drops out of the list too.
	os.Remove(filepath.Join(recordingsDir, second))
	list = nil
	getJSON(t, c, ui.URL+"/api/calls", &list)
	if len(list[1].Recordings) != 0 {
		t.Fatalf("missing file still listed: %+v", list[1])
	}
}
