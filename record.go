package main

import (
	"cmp"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Call recording: while it's on, both sides of a call are mixed into one
// A-law track, 20 ms at a time on the media's send clock. Each stretch from
// Record to Stop is a segment of its own, saved as a WAV file in
// recordingsDir when the call's audio stops, and listed with the call in the
// call log along with where in the call it starts.

// heardMax is how much of the other party's audio is held for mixing, so
// packets that arrive in bursts still line up with ours.
const heardMax = 5 * chunkSize

type recorder struct {
	number   string    // the other party, for the file names
	from     time.Time // when the call connected, which segments are timed from
	on       bool
	heard    []byte // the other party's audio not yet mixed
	segments []recSegment
}

type recSegment struct {
	started time.Time
	track   []byte
}

// recording is a saved segment of a call's recording.
type recording struct {
	Name        string  `json:"name"`
	At          float64 `json:"at"`                    // seconds into the call it starts
	Seconds     float64 `json:"seconds,omitempty"`     // how long it plays
	Transcribed bool    `json:"transcribed,omitempty"` // it has a transcript
}

// hear holds audio from the other party for the next ticks.
func (r *recorder) hear(p []byte) {
	if !r.on {
		return
	}
	r.heard = append(r.heard, p...)
	if extra := len(r.heard) - heardMax; extra > 0 {
		r.heard = r.heard[extra:]
	}
}

// tick mixes 20 ms of what we sent (nil for silence) with what was heard
// into the segment being recorded.
func (r *recorder) tick(sent []byte) {
	if !r.on {
		return
	}
	seg := &r.segments[len(r.segments)-1]
	n := min(len(r.heard), chunkSize)
	for i := range chunkSize {
		var s int32
		if i < len(sent) {
			s += int32(alawToLinear(sent[i]))
		}
		if i < n {
			s += int32(alawToLinear(r.heard[i]))
		}
		seg.track = append(seg.track, linearToAlaw(int16(max(min(s, 32767), -32768))))
	}
	r.heard = r.heard[n:]
}

// Record starts a new segment of the call's recording, or stops the one
// going. number names the files; from is when the call connected.
func (m *Media) Record(on bool, number string, from time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec == nil {
		m.rec = &recorder{number: number, from: from}
	}
	if m.rec.on == on {
		return
	}
	if on {
		m.rec.segments = append(m.rec.segments, recSegment{started: time.Now()})
		log.Printf("call recording on")
	} else {
		log.Printf("call recording off")
	}
	m.rec.on = on
	m.rec.heard = nil
}

// Recording says whether the call is being recorded.
func (m *Media) Recording() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rec != nil && m.rec.on
}

// Saved is the call's recording, once saved.
func (m *Media) Saved() []recording {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saved
}

// save writes each segment long enough to keep.
func (r *recorder) save() []recording {
	if r == nil {
		return nil
	}
	var out []recording
	for _, s := range r.segments {
		if len(s.track) < int(minRecording.Seconds()*8000) {
			continue
		}
		if err := os.MkdirAll(recordingsDir, 0o755); err != nil {
			log.Printf("can't save the call recording: %v", err)
			return out
		}
		// Segments started in the same second get a count after the number.
		base := s.started.Format("20060102-150405") + "-" + unsafeChars.ReplaceAllString(cmp.Or(r.number, "unknown"), "_")
		name := base + ".wav"
		for i := 2; ; i++ {
			if _, err := os.Stat(filepath.Join(recordingsDir, name)); os.IsNotExist(err) {
				break
			}
			name = fmt.Sprintf("%s-%d.wav", base, i)
		}
		path := filepath.Join(recordingsDir, name)
		if err := os.WriteFile(path, alawWAV(s.track), 0o644); err != nil {
			log.Printf("can't save the call recording: %v", err)
			continue
		}
		at := max(s.started.Sub(r.from), 0).Round(time.Second).Seconds()
		log.Printf("call recording saved: %s (%.1fs, from %.0fs into the call)", path, float64(len(s.track))/8000, at)
		out = append(out, recording{Name: name, At: at})
	}
	return out
}

// initRecordings creates the table of the call log's recordings.
func initRecordings(d *sql.DB) error {
	_, err := d.Exec(`CREATE TABLE IF NOT EXISTS recordings (
		name TEXT PRIMARY KEY,
		call INTEGER NOT NULL,
		at   REAL NOT NULL
	)`)
	return err
}

// recordingsOf gives the saved recordings of the calls with IDs from lo to
// hi, by call, each call's in order.
func recordingsOf(d *sql.DB, lo, hi int64) map[int64][]recording {
	rows, err := d.Query(`SELECT call, name, at FROM recordings WHERE call BETWEEN ? AND ? ORDER BY call, at, rowid`, lo, hi)
	if err != nil {
		log.Printf("call log: %v", err)
		return nil
	}
	defer rows.Close()
	out := map[int64][]recording{}
	for rows.Next() {
		var id int64
		var r recording
		if err := rows.Scan(&id, &r.Name, &r.At); err != nil {
			log.Printf("call log: %v", err)
			return out
		}
		out[id] = append(out[id], r)
	}
	return out
}

// isRecordingName says whether name could be a saved recording's file name.
func isRecordingName(name string) bool {
	return messageName.MatchString(name) && !strings.Contains(name, "/")
}
