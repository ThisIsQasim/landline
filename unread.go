package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"path/filepath"
)

// What each person has caught up on, kept with the call log: the messages
// they have played, and the last call they saw in Recents. Someone seen for
// the first time starts with everything already there counted as seen.

func initUnread(d *sql.DB) error {
	_, err := d.Exec(`
		CREATE TABLE IF NOT EXISTS heard (
			user    TEXT NOT NULL,
			message TEXT NOT NULL,
			PRIMARY KEY (user, message)
		);
		CREATE TABLE IF NOT EXISTS seen (
			user  TEXT PRIMARY KEY,
			calls INTEGER NOT NULL
		)`)
	return err
}

// lastCallID is the newest call log entry's ID, 0 with none.
func lastCallID(d *sql.DB) int64 {
	var id sql.NullInt64
	if err := d.QueryRow(`SELECT MAX(id) FROM calls`).Scan(&id); err != nil {
		log.Printf("call log: %v", err)
	}
	return id.Int64
}

// seenCalls returns the last call user has seen, starting them off caught up.
func seenCalls(d *sql.DB, user string) int64 {
	var id int64
	err := d.QueryRow(`SELECT calls FROM seen WHERE user = ?`, user).Scan(&id)
	if err == nil {
		return id
	}
	if err != sql.ErrNoRows {
		log.Printf("unread: %v", err)
		return 0
	}
	// The messages first: a request that finds the seen row must find them
	// heard too.
	id = lastCallID(d)
	for _, f := range listMessages() {
		markHeard(d, user, filepath.Base(f))
	}
	if _, err := d.Exec(`INSERT OR IGNORE INTO seen (user, calls) VALUES (?, ?)`, user, id); err != nil {
		log.Printf("unread: %v", err)
	}
	return id
}

func markHeard(d *sql.DB, user, message string) {
	if _, err := d.Exec(`INSERT OR IGNORE INTO heard (user, message) VALUES (?, ?)`, user, message); err != nil {
		log.Printf("unread: %v", err)
	}
}

// heardBy returns the messages user has played.
func heardBy(d *sql.DB, user string) map[string]bool {
	seenCalls(d, user)
	heard := map[string]bool{}
	rows, err := d.Query(`SELECT message FROM heard WHERE user = ?`, user)
	if err != nil {
		log.Printf("unread: %v", err)
		return heard
	}
	defer rows.Close()
	for rows.Next() {
		var m string
		if rows.Scan(&m) == nil {
			heard[m] = true
		}
	}
	return heard
}

// unread answers how many messages the person hasn't played and how many
// calls they missed since they last looked at Recents.
func (ws *webServer) unread(w http.ResponseWriter, r *http.Request, s *session) {
	d, err := callDB()
	if err != nil {
		log.Printf("unread: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	messages, missed := unreadCounts(d, s.Sub)
	writeJSON(w, map[string]int{"messages": messages, "missed": missed})
}

// unreadCounts is how many messages user hasn't played and how many calls
// they missed since they last looked at Recents.
func unreadCounts(d *sql.DB, user string) (messages, missed int) {
	heard := heardBy(d, user)
	for _, f := range listMessages() {
		name := filepath.Base(f)
		if messageName.MatchString(name) && !heard[name] {
			messages++
		}
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM calls WHERE id > ? AND direction = 'in' AND result = 'missed'`,
		seenCalls(d, user)).Scan(&missed); err != nil {
		log.Printf("unread: %v", err)
	}
	return messages, missed
}

// heardMessage records that the person played a message.
func (ws *webServer) heardMessage(w http.ResponseWriter, r *http.Request, s *session) {
	id := r.PathValue("id")
	if !messageName.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	d, err := callDB()
	if err != nil {
		log.Printf("unread: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	seenCalls(d, s.Sub)
	markHeard(d, s.Sub, id)
	w.WriteHeader(http.StatusNoContent)
}

// seeCalls records that the person saw Recents up to a call.
func (ws *webServer) seeCalls(w http.ResponseWriter, r *http.Request, s *session) {
	var body struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	d, err := callDB()
	if err != nil {
		log.Printf("unread: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	seenCalls(d, s.Sub)
	if _, err := d.Exec(`UPDATE seen SET calls = MAX(calls, ?) WHERE user = ?`, body.ID, s.Sub); err != nil {
		log.Printf("unread: %v", err)
	}
	w.WriteHeader(http.StatusNoContent)
}
