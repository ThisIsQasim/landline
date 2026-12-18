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
	ID             int64       `json:"id"`
	Time           string      `json:"time"`      // when the call started, RFC 3339
	Direction      string      `json:"direction"` // in, out
	Number         string      `json:"number"`
	Result         string      `json:"result"` // in: missed, answered, message, no message; out: answered, cancelled, not answered
	Detail         string      `json:"detail,omitempty"`
	Seconds        float64     `json:"seconds"`                  // connected time
	User           string      `json:"user,omitempty"`           // who placed or answered the call on the web
	Message        string      `json:"message,omitempty"`        // the recording an incoming call left
	Recordings     []recording `json:"recordings,omitempty"`     // the call recorded from the web, a segment each
	MessageSeconds float64     `json:"messageSeconds,omitempty"` // how long the message plays
	Unheard        bool        `json:"unheard,omitempty"`        // the person hasn't played the message
	New            bool        `json:"new,omitempty"`            // missed since the person last saw Recents
	Gemini         bool        `json:"gemini,omitempty"`         // Gemini was on the call: its transcript is kept
	Outcome        string      `json:"outcome,omitempty"`        // what Gemini said came of it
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
		r.Direction, r.Number, r.User = "out", c.number, c.user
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
	res, err := d.Exec(`INSERT INTO calls (time, direction, number, result, detail, seconds, user, message)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, r.Time, r.Direction, r.Number, r.Result, r.Detail, r.Seconds, r.User, r.Message)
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
	rows, err := d.Query(`SELECT id, time, direction, number, result, detail, seconds, user, message
		FROM calls WHERE id < ? AND id > ? ORDER BY id DESC LIMIT ?`, before, after, limit)
	if err != nil {
		log.Printf("call log: %v", err)
		return nil
	}
	var out []callRecord
	for rows.Next() {
		var r callRecord
		if err := rows.Scan(&r.ID, &r.Time, &r.Direction, &r.Number, &r.Result, &r.Detail, &r.Seconds, &r.User, &r.Message); err != nil {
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
