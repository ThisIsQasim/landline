package main

import (
	"database/sql"
	"encoding/json"
	"log"
)

// What the voice AI did on an AI call, kept with the call's log entry: the task it
// was given, what came of it, and what was said.

type savedTranscript struct {
	Task    string `json:"task"`
	Outcome string `json:"outcome,omitempty"`
	Lines   []line `json:"lines"`
}

func initTranscripts(d *sql.DB) error {
	_, err := d.Exec(`CREATE TABLE IF NOT EXISTS transcripts (
		call    INTEGER PRIMARY KEY,
		task    TEXT NOT NULL DEFAULT '',
		outcome TEXT NOT NULL DEFAULT '',
		lines   TEXT NOT NULL DEFAULT '[]'
	)`)
	return err
}

// saveTranscript keeps what the voice AI did on the call logged as id.
func saveTranscript(id int64, t savedTranscript) {
	d, err := callDB()
	if err != nil {
		log.Printf("transcript: %v", err)
		return
	}
	if t.Lines == nil {
		t.Lines = []line{}
	}
	lines, _ := json.Marshal(t.Lines)
	if _, err := d.Exec(`INSERT OR REPLACE INTO transcripts (call, task, outcome, lines) VALUES (?, ?, ?, ?)`,
		id, t.Task, t.Outcome, string(lines)); err != nil {
		log.Printf("transcript: %v", err)
	}
}

// readTranscript is what the voice AI did on the call logged as id; ok is
// false if there's no transcript.
func readTranscript(id int64) (t savedTranscript, ok bool) {
	d, err := callDB()
	if err != nil {
		log.Printf("transcript: %v", err)
		return t, false
	}
	var lines string
	err = d.QueryRow(`SELECT task, outcome, lines FROM transcripts WHERE call = ?`, id).Scan(&t.Task, &t.Outcome, &lines)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("transcript: %v", err)
		}
		return t, false
	}
	if json.Unmarshal([]byte(lines), &t.Lines) != nil || t.Lines == nil {
		t.Lines = []line{}
	}
	return t, true
}

// outcomesOf marks the calls in list that have a transcript, with what came
// of them.
func outcomesOf(d *sql.DB, list []callRecord) {
	if len(list) == 0 {
		return
	}
	rows, err := d.Query(`SELECT call, outcome FROM transcripts WHERE call BETWEEN ? AND ?`, list[len(list)-1].ID, list[0].ID)
	if err != nil {
		log.Printf("transcript: %v", err)
		return
	}
	got := map[int64]string{}
	for rows.Next() {
		var id int64
		var outcome string
		if rows.Scan(&id, &outcome) == nil {
			got[id] = outcome
		}
	}
	rows.Close()
	for i := range list {
		if outcome, ok := got[list[i].ID]; ok {
			list[i].Transcript, list[i].Outcome = true, outcome
		}
	}
}
