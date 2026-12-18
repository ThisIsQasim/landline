package main

import (
	"database/sql"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// The call log: one row per finished call, in an SQLite database at callLogPath.

type callRecord struct {
	ID                 int64       `json:"id"`
	Time               string      `json:"time"`      // when the call started, RFC 3339
	Direction          string      `json:"direction"` // in, out
	Number             string      `json:"number"`
	Result             string      `json:"result"` // in: missed, answered, message, no message; out: answered, cancelled, not answered
	Detail             string      `json:"detail,omitempty"`
	Seconds            float64     `json:"seconds"`                      // connected time
	User               string      `json:"user,omitempty"`               // who placed or answered the call on the web
	Message            string      `json:"message,omitempty"`            // the recording an incoming call left
	Recordings         []recording `json:"recordings,omitempty"`         // the call recorded from the web, a segment each
	MessageSeconds     float64     `json:"messageSeconds,omitempty"`     // how long the message plays
	MessageTranscribed bool        `json:"messageTranscribed,omitempty"` // the message has a transcript
	Unheard            bool        `json:"unheard,omitempty"`            // the person hasn't played the message
	New                bool        `json:"new,omitempty"`                // missed since the person last saw Recents
	Agent              string      `json:"agent,omitempty"`              // placed by an assistant over MCP, in this mode
	Voice              string      `json:"voice,omitempty"`              // the voice AI on the call, by name
	Transcript         bool        `json:"transcript,omitempty"`         // the voice AI's transcript is kept
	Outcome            string      `json:"outcome,omitempty"`            // what the voice AI said came of it
}

// callerNumber turns a caller URI into the number part.
func callerNumber(uri string) string {
	n := strings.TrimPrefix(strings.TrimPrefix(uri, "sip:"), "tel:")
	n, _, _ = strings.Cut(n, "@")
	n, _, _ = strings.Cut(n, ";")
	return n
}

// trackCalls logs the previous call once it's no longer the current one.
func (p *Phone) trackCalls() {
	if p.lastCall != nil && p.lastCall != p.call {
		if r, ok := logCall(p.lastCall, time.Now()); ok && p.onLogged != nil {
			p.onLogged(p.lastCall, r)
		}
	}
	p.lastCall = p.call
}

func recordFor(c *Call, end time.Time) callRecord {
	r := callRecord{Time: c.started.Format(time.RFC3339), Detail: c.endDetail}
	if c.media != nil {
		r.Recordings = c.media.Saved()
	}
	if !c.connectedAt.IsZero() {
		r.Seconds = end.Sub(c.connectedAt).Round(time.Second).Seconds()
	}
	if c.outgoing {
		r.Direction, r.Number, r.User, r.Agent, r.Voice = "out", c.number, c.user, c.agent, c.voice
		switch {
		case !c.connectedAt.IsZero():
			r.Result, r.Detail = "answered", ""
		case c.endDetail == "cancelled":
			r.Result, r.Detail = "cancelled", ""
		default:
			r.Result = "not answered"
		}
		return r
	}
	r.Direction, r.Number, r.Detail = "in", callerNumber(c.caller), ""
	vm, _ := c.flow.(*Voicemail)
	switch {
	case c.connectedAt.IsZero():
		r.Result = "missed"
	case c.user != "":
		r.Result, r.User = "answered", c.user
	case vm != nil && vm.saved != "":
		r.Result, r.Message = "message", vm.saved
	default:
		r.Result = "no message"
	}
	return r
}

// logCall logs a finished call, and gives its record; ok is false if it
// wasn't logged. Either way, the call's onLog hears its ID, 0 if none.
func logCall(c *Call, end time.Time) (r callRecord, ok bool) {
	defer func() {
		if c.onLog != nil {
			c.onLog(r.ID)
		}
	}()
	if c.started.IsZero() {
		return r, false
	}
	d, err := callDB()
	if err != nil {
		log.Printf("call log: %v", err)
		return r, false
	}
	r = recordFor(c, end)
	r.ID = insertCall(d, r)
	return r, r.ID != 0
}

func insertCall(d *sql.DB, r callRecord) int64 {
	res, err := d.Exec(`INSERT INTO calls (time, direction, number, result, detail, seconds, user, message, agent, voice)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.Time, r.Direction, r.Number, r.Result, r.Detail, r.Seconds, r.User, r.Message, r.Agent, r.Voice)
	if err != nil {
		log.Printf("call log: %v", err)
		return 0
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0
	}
	for _, rec := range r.Recordings {
		if _, err := d.Exec(`INSERT INTO recordings (name, call, at) VALUES (?, ?, ?)`, rec.Name, id, rec.At); err != nil {
			log.Printf("call log: %v", err)
		}
	}
	logged.Store(id)
	return id
}

// readCallLog returns up to limit records, newest first: with before, only
// ones older than that ID; with after, only newer ones.
func readCallLog(limit int, before, after int64) []callRecord {
	if before <= 0 {
		before = math.MaxInt64
	}
	d, err := callDB()
	if err != nil {
		log.Printf("call log: %v", err)
		return nil
	}
	rows, err := d.Query(`SELECT id, time, direction, number, result, detail, seconds, user, message, agent, voice
		FROM calls WHERE id < ? AND id > ? ORDER BY id DESC LIMIT ?`, before, after, limit)
	if err != nil {
		log.Printf("call log: %v", err)
		return nil
	}
	var out []callRecord
	for rows.Next() {
		var r callRecord
		if err := rows.Scan(&r.ID, &r.Time, &r.Direction, &r.Number, &r.Result, &r.Detail, &r.Seconds, &r.User, &r.Message, &r.Agent, &r.Voice); err != nil {
			log.Printf("call log: %v", err)
			break
		}
		out = append(out, r)
	}
	rows.Close() // before the next query: the database has one connection
	if len(out) > 0 {
		recs := recordingsOf(d, out[len(out)-1].ID, out[0].ID)
		for i := range out {
			out[i].Recordings = recs[out[i].ID]
		}
	}
	return out
}

// logged is the newest call log entry's ID: pages reload their lists when it
// changes.
var logged atomic.Int64

var (
	dbMu   sync.Mutex
	db     *sql.DB
	dbPath string
)

// callDB opens (creating if needed) the call log database at callLogPath.
func callDB() (*sql.DB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if db != nil && dbPath == callLogPath {
		return db, nil
	}
	if db != nil {
		db.Close()
		db = nil
	}
	if err := os.MkdirAll(filepath.Dir(callLogPath), 0o755); err != nil {
		return nil, err
	}
	d, err := sql.Open("sqlite", "file:"+callLogPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	_, err = d.Exec(`CREATE TABLE IF NOT EXISTS calls (
		id        INTEGER PRIMARY KEY,
		time      TEXT NOT NULL,
		direction TEXT NOT NULL,
		number    TEXT NOT NULL,
		result    TEXT NOT NULL,
		detail    TEXT NOT NULL DEFAULT '',
		seconds   REAL NOT NULL DEFAULT 0,
		user      TEXT NOT NULL DEFAULT '',
		message   TEXT NOT NULL DEFAULT ''
	)`)
	// Logs from before calls placed over MCP were marked.
	if err == nil {
		_, err = addColumn(d, "calls", "agent")
	}
	if err == nil {
		err = initRecordings(d)
	}
	if err == nil {
		err = initUnread(d)
	}
	if err == nil {
		err = initPush(d)
	}
	if err == nil {
		err = initTranscripts(d)
	}
	if err == nil {
		err = addVoices(d)
	}
	if err == nil {
		err = initTrackTranscripts(d)
	}
	if err == nil {
		err = initContacts(d)
	}
	if err != nil {
		d.Close()
		return nil, err
	}
	logged.Store(lastCallID(d))
	db, dbPath = d, callLogPath
	return db, nil
}

// withMessages gives the calls in list that left a message how long it plays
// and whether the person has heard it, dropping messages deleted since. A
// message its call doesn't name, saved before calls named theirs, goes with
// the incoming call from that number it ended within ten minutes of.
func withMessages(d *sql.DB, list []callRecord, heard map[string]bool) {
	files := map[string]bool{}
	for _, f := range listMessages() {
		files[filepath.Base(f)] = true
	}
	named := map[string]bool{}
	if rows, err := d.Query(`SELECT message FROM calls WHERE message != ''`); err == nil {
		for rows.Next() {
			var m string
			if rows.Scan(&m) == nil {
				named[m] = true
			}
		}
		rows.Close()
	} else {
		log.Printf("call log: %v", err)
	}
	for i := range list {
		c := &list[i]
		if c.Message == "" && c.Direction == "in" && (c.Result == "missed" || c.Result == "no message") {
			c.Message = unnamedMessage(c, files, named)
			if c.Message != "" {
				c.Result = "message"
				named[c.Message] = true
			}
		}
		if c.Message == "" {
			continue
		}
		if !files[c.Message] {
			c.Message = ""
			continue
		}
		c.MessageSeconds = messageSeconds(c.Message)
		c.Unheard = !heard[c.Message]
	}
}

// unnamedMessage is the message no call names that c left, if any.
func unnamedMessage(c *callRecord, files, named map[string]bool) string {
	start, err := time.Parse(time.RFC3339, c.Time)
	if err != nil {
		return ""
	}
	caller := unsafeChars.ReplaceAllString(c.Number, "_")
	for name := range files {
		m := messageName.FindStringSubmatch(name)
		if m == nil || named[name] || m[2] != caller {
			continue
		}
		saved, err := time.ParseInLocation("20060102-150405", m[1], time.Local)
		if err == nil && !saved.Before(start) && saved.Sub(start) <= time.Duration(c.Seconds)*time.Second+10*time.Minute {
			return name
		}
	}
	return ""
}

// addColumn adds a text column to table, empty for the rows already in it,
// if it doesn't have one; added says whether it did.
func addColumn(d sqlRunner, table, column string) (added bool, err error) {
	var n int
	if err = d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil || n > 0 {
		return false, err
	}
	_, err = d.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`)
	return err == nil, err
}

// voicesInLog are the names of the voice AIs that have been on calls in the
// log, in order.
func voicesInLog(d *sql.DB) []string {
	names := []string{}
	rows, err := d.Query(`SELECT DISTINCT voice FROM calls WHERE voice != '' ORDER BY voice`)
	if err != nil {
		log.Printf("call log: %v", err)
		return names
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			names = append(names, name)
		}
	}
	return names
}

// sqlRunner is a database or a transaction.
type sqlRunner interface {
	QueryRow(query string, args ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
}

// addVoices gives a log from before calls kept the voice AI's name the
// column, and fills it in where it can tell, all at once: if it fails partway,
// it's tried again on the next open. Gemini was the only voice AI then. Calls
// placed in ai mode before the mode was kept are known by their transcripts;
// screened calls from then can't be told apart.
func addVoices(d *sql.DB) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if added, err := addColumn(tx, "calls", "voice"); err != nil || !added {
		return err
	}
	if _, err := tx.Exec(`UPDATE calls SET agent = 'ai' WHERE agent = '' AND id IN (SELECT call FROM transcripts)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE calls SET voice = 'Gemini' WHERE agent IN ('ai', 'screened_hand_over')`); err != nil {
		return err
	}
	return tx.Commit()
}
