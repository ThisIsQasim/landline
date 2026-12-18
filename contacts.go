package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Contacts give callers their names. Each person has their own, which only
// they see: in their lists, on their incoming call screen and in the
// notifications sent to their devices.
//
// They arrive as vCards, uploaded from the menu or sent by a Shortcut on the
// person's phone. A Shortcut connects the way a TV app signs in: it asks for
// a token, opens the link page with it, and the person signs in there and
// approves it. From then on the token is the Shortcut's key, good only for
// replacing that person's contacts. The server keeps a hash of it, never the
// token itself.

const (
	linkCookie   = "landline_link"
	linkTTL      = 10 * time.Minute // to approve a new token
	maxPending   = 50               // tokens waiting for approval at once
	maxContacts  = 20000
	maxVCardBody = 32 << 20 // photos make vCards big
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)

func initContacts(d *sql.DB) error {
	_, err := d.Exec(`
		CREATE TABLE IF NOT EXISTS contacts (
			user   TEXT NOT NULL,
			key    TEXT NOT NULL,
			name   TEXT NOT NULL,
			number TEXT NOT NULL,
			label  TEXT NOT NULL DEFAULT '',
			org    TEXT NOT NULL DEFAULT '',
			related TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (user, key)
		);
		CREATE TABLE IF NOT EXISTS contact_links (
			hash    TEXT PRIMARY KEY,
			user    TEXT NOT NULL DEFAULT '',
			created INTEGER NOT NULL,
			synced  INTEGER NOT NULL DEFAULT 0
		)`)
	if err != nil {
		return err
	}
	// Tables from before numbers had labels, companies and related people.
	for _, col := range []string{"label", "org", "related"} {
		var n int
		if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('contacts') WHERE name = ?`, col).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := d.Exec(`ALTER TABLE contacts ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
	}
	return nil
}

func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// numberKey is a number as contacts are matched by: Pakistani numbers as
// their national digits without the 0 (3000000123, 4255501111), others with
// a + and their country code.
func numberKey(s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(s, "tel:"))
	plus := strings.HasPrefix(s, "+")
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	switch {
	case d == "":
		return ""
	case plus && strings.HasPrefix(d, "92"):
		return d[2:]
	case plus:
		return "+" + d
	case strings.HasPrefix(d, "0092"):
		return d[4:]
	case strings.HasPrefix(d, "00"):
		return "+" + d[2:]
	case strings.HasPrefix(d, "0"):
		return d[1:]
	case len(d) == 12 && strings.HasPrefix(d, "92"):
		return d[2:]
	}
	return d
}

// contactName is the name user has for a number, "" if none.
func contactName(d *sql.DB, user, number string) string {
	name, _ := contactCard(d, user, number)
	return name
}

// contactCard is the name and company user has for a number, "" if none. A
// local number called without its area code matches a contact saved with one.
func contactCard(d *sql.DB, user, number string) (name, org string) {
	key := numberKey(number)
	if key == "" || user == "" {
		return "", ""
	}
	err := d.QueryRow(`SELECT name, org FROM contacts WHERE user = ? AND key = ?`, user, key).Scan(&name, &org)
	if err == nil {
		return name, org
	}
	if err != sql.ErrNoRows {
		log.Printf("contacts: %v", err)
		return "", ""
	}
	if n := len(key); n < 6 || n > 8 || key[0] == '+' {
		return "", ""
	}
	err = d.QueryRow(`SELECT name, org FROM contacts WHERE user = ? AND key LIKE '%' || ?
		AND length(key) BETWEEN ? AND ? LIMIT 1`, user, key, len(key)+2, len(key)+3).Scan(&name, &org)
	if err != nil && err != sql.ErrNoRows {
		log.Printf("contacts: %v", err)
	}
	return name, org
}

// ---- vCards ---------------------------------------------------------------

type contact struct {
	Name   string `json:"name"`
	Number string `json:"number"`
	Label  string `json:"label,omitempty"` // mobile, home, work, or the person's own
	Org    string `json:"org,omitempty"`   // the company, when the card has a name too
	// The card's related people, a "relationship: name" line each.
	Related string `json:"-"`
}

// cardRelated is a related name on a card, labelled by its group's X-ABLabel.
type cardRelated struct{ group, name string }

// cardTel is a card's phone number with what labels it: its TYPE
// parameters, or the X-ABLabel of its group (item1.TEL, item1.X-ABLabel), as
// iPhones write them.
type cardTel struct {
	number, group string
	types         []string
}

// parseVCards reads every card in r, giving each phone number of each one
// with the card's name, the number's label and the company. Pictures and
// other binary values are skipped without being kept.
func parseVCards(r io.Reader, add func(contact)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		name, n, org string
		tels         []cardTel
		related      []cardRelated
		labels       map[string]string // by group
		inCard       bool
		cur          strings.Builder
		skip         bool // the current property is one to ignore
		qpMore       bool // a quoted-printable value goes on on the next line
	)
	property := func(line string) {
		left, value, ok := strings.Cut(line, ":")
		if !ok {
			return
		}
		params := strings.Split(left, ";")
		prop, group := strings.ToUpper(params[0]), ""
		if i := strings.LastIndex(prop, "."); i >= 0 {
			prop, group = prop[i+1:], prop[:i] // item1.TEL
		}
		for _, p := range params[1:] {
			if strings.EqualFold(p, "ENCODING=QUOTED-PRINTABLE") || strings.EqualFold(p, "QUOTED-PRINTABLE") {
				if b, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(value))); err == nil {
					value = string(b)
				}
			}
		}
		switch prop {
		case "BEGIN":
			if strings.EqualFold(value, "VCARD") {
				inCard, name, n, org, tels, related, labels = true, "", "", "", nil, nil, map[string]string{}
			}
		case "END":
			if !strings.EqualFold(value, "VCARD") || !inCard {
				return
			}
			inCard = false
			who := name
			if who == "" {
				who = n
			}
			// A company's own card is named after it, by the phone or here: its
			// company is then the same as its name, which marks it as a business.
			company := org
			if who == "" {
				who = org
			}
			if who == "" {
				return
			}
			var relations []string
			for _, r := range related {
				relations = append(relations, cmp.Or(labels[r.group], "related")+": "+r.name)
			}
			for _, t := range tels {
				label := telLabel(t.types)
				if l := labels[t.group]; t.group != "" && l != "" {
					label = l
				}
				add(contact{Name: who, Number: t.number, Label: label, Org: company, Related: strings.Join(relations, "\n")})
			}
		case "FN":
			name = strings.TrimSpace(unescapeVCard(value))
		case "N":
			// Family;Given;Middle;Prefix;Suffix
			parts := splitVCard(value)
			for len(parts) < 5 {
				parts = append(parts, "")
			}
			n = strings.Join(strings.Fields(strings.Join([]string{parts[3], parts[1], parts[2], parts[0], parts[4]}, " ")), " ")
		case "ORG":
			org = strings.TrimSpace(splitVCard(value)[0])
		case "TEL":
			if t := strings.TrimSpace(strings.TrimPrefix(unescapeVCard(value), "tel:")); t != "" {
				tels = append(tels, cardTel{number: t, group: group, types: telTypes(params[1:])})
			}
		case "X-ABRELATEDNAMES":
			if v := strings.Join(strings.Fields(unescapeVCard(value)), " "); v != "" {
				related = append(related, cardRelated{group: group, name: v})
			}
		case "X-ABLABEL":
			if group != "" {
				labels[group] = abLabel(unescapeVCard(value))
			}
		}
	}
	flush := func() {
		if !skip && cur.Len() > 0 {
			property(cur.String())
		}
		cur.Reset()
		skip = false
	}
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line != "" || err == nil {
			switch {
			case qpMore:
				// A soft line break: the value carries on.
				s := cur.String()
				cur.Reset()
				cur.WriteString(strings.TrimSuffix(s, "="))
				cur.WriteString(line)
			case line != "" && (line[0] == ' ' || line[0] == '\t'):
				if !skip {
					cur.WriteString(line[1:])
				}
			default:
				flush()
				prop, _, _ := strings.Cut(line, ":")
				prop, _, _ = strings.Cut(strings.ToUpper(prop), ";")
				if i := strings.LastIndex(prop, "."); i >= 0 {
					prop = prop[i+1:]
				}
				switch prop {
				case "PHOTO", "LOGO", "SOUND", "KEY":
					skip = true
				default:
					cur.WriteString(line)
				}
			}
			s := cur.String()
			qpMore = !skip && strings.HasSuffix(s, "=") && strings.Contains(strings.ToUpper(s), "QUOTED-PRINTABLE")
		}
		if err == io.EOF {
			flush()
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// telTypes gives a TEL line's types, in capitals: TYPE=CELL, TYPE=HOME,FAX,
// or version 2.1's bare CELL.
func telTypes(params []string) []string {
	var types []string
	for _, p := range params {
		k, v, ok := strings.Cut(p, "=")
		switch {
		case ok && strings.EqualFold(k, "TYPE"):
			for _, t := range strings.Split(strings.Trim(v, `"`), ",") {
				types = append(types, strings.ToUpper(strings.TrimSpace(t)))
			}
		case !ok:
			types = append(types, strings.ToUpper(strings.TrimSpace(p)))
		}
	}
	return types
}

// telLabel names a number from its types the way an iPhone shows it, or ""
// when they say nothing useful (VOICE, PREF).
func telLabel(types []string) string {
	has := map[string]bool{}
	for _, t := range types {
		has[t] = true
	}
	switch {
	case has["FAX"] && has["HOME"]:
		return "home fax"
	case has["FAX"] && has["WORK"]:
		return "work fax"
	case has["FAX"]:
		return "fax"
	case has["IPHONE"]:
		return "iPhone"
	case has["CELL"]:
		return "mobile"
	case has["MAIN"]:
		return "main"
	case has["HOME"]:
		return "home"
	case has["WORK"]:
		return "work"
	case has["PAGER"]:
		return "pager"
	case has["OTHER"]:
		return "other"
	}
	return ""
}

// abLabel reads an iPhone's X-ABLabel: one of its own, written _$!<Mobile>!$_,
// or the person's own words.
var abLabels = map[string]string{"Mobile": "mobile", "iPhone": "iPhone", "Home": "home", "Work": "work",
	"Main": "main", "HomeFAX": "home fax", "WorkFAX": "work fax", "OtherFAX": "other fax", "Pager": "pager", "Other": "other"}

func abLabel(v string) string {
	v = strings.TrimSpace(v)
	if inner, ok := strings.CutPrefix(v, "_$!<"); ok {
		inner = strings.TrimSuffix(inner, ">!$_")
		if l, ok := abLabels[inner]; ok {
			return l
		}
		return strings.ToLower(inner)
	}
	if len(v) > 40 {
		v = v[:40]
	}
	return v
}

// splitVCard splits a structured value at its unescaped semicolons.
func splitVCard(v string) []string {
	var parts []string
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		switch {
		case v[i] == '\\' && i+1 < len(v):
			b.WriteByte('\\')
			b.WriteByte(v[i+1])
			i++
		case v[i] == ';':
			parts = append(parts, unescapeVCard(b.String()))
			b.Reset()
		default:
			b.WriteByte(v[i])
		}
	}
	return append(parts, unescapeVCard(b.String()))
}

func unescapeVCard(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '\\' && i+1 < len(v) {
			i++
			switch v[i] {
			case 'n', 'N':
				b.WriteByte(' ')
			default:
				b.WriteByte(v[i])
			}
			continue
		}
		b.WriteByte(v[i])
	}
	return b.String()
}

// readContacts reads the vCards in a request: its body, every part or field
// of a form, or the files in a zip, which is how a Shortcut sends them. shape
// describes what came, without any of the contacts themselves, for the log.
func readContacts(w http.ResponseWriter, r *http.Request) (list []contact, shape string, err error) {
	body := http.MaxBytesReader(w, r.Body, maxVCardBody)
	add := func(c contact) { list = append(list, c) }
	ct := r.Header.Get("Content-Type")
	var shapes []string
	read := func(what string, src io.Reader) error {
		b, err := io.ReadAll(src)
		if err != nil {
			return err
		}
		if bytes.HasPrefix(b, []byte("PK\x03\x04")) {
			// A zip, as the Shortcuts app's Make Archive gives: a vCard a contact.
			files, cards, tels, err := readZip(b, add)
			shapes = append(shapes, fmt.Sprintf("%s: zip of %d files, %d cards, %d phone lines", what, files, cards, tels))
			return err
		}
		b = textOf(b)
		shapes = append(shapes, fmt.Sprintf("%s: %d bytes, %d cards, %d phone lines, looks like %q", what, len(b),
			countLines(b, "BEGIN:VCARD"), countLines(b, "TEL"), layout(string(b), 400)))
		return parseVCards(bytes.NewReader(b), add)
	}
	mt, params, _ := mime.ParseMediaType(ct)
	if mt == "multipart/form-data" {
		mr := multipart.NewReader(body, params["boundary"])
		for i := 0; ; i++ {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, "", err
			}
			what := fmt.Sprintf("part %d (field %q, type %q, file %t)", i, part.FormName(), part.Header.Get("Content-Type"), part.FileName() != "")
			if err := read(what, part); err != nil {
				return nil, "", err
			}
		}
	} else if mt == "application/x-www-form-urlencoded" {
		b, err := io.ReadAll(body)
		if err != nil {
			return nil, "", err
		}
		form, err := url.ParseQuery(string(b))
		if err != nil {
			return nil, "", err
		}
		for key, values := range form {
			for i, v := range values {
				what := fmt.Sprintf("field %q value %d, looks like %q", key, i, layout(v, 80))
				if err := read(what, strings.NewReader(v)); err != nil {
					return nil, "", err
				}
			}
		}
	} else if err := read("body", body); err != nil {
		return nil, "", err
	}
	return list, fmt.Sprintf("type %q; %s", ct, strings.Join(shapes, "; ")), nil
}

// textOf gives vCard text as UTF-8, without a byte order mark.
func textOf(b []byte) []byte {
	if len(b) >= 2 && (b[0] == 0xff && b[1] == 0xfe || b[0] == 0xfe && b[1] == 0xff) {
		big := b[0] == 0xfe
		u := make([]uint16, 0, len(b)/2)
		for i := 2; i+1 < len(b); i += 2 {
			if big {
				u = append(u, uint16(b[i])<<8|uint16(b[i+1]))
			} else {
				u = append(u, uint16(b[i+1])<<8|uint16(b[i]))
			}
		}
		return []byte(string(utf16.Decode(u)))
	}
	return bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
}

// countLines counts the lines that start with a property, in any case and
// with or without a group.
func countLines(b []byte, prop string) int {
	n := 0
	for _, line := range bytes.Split(b, []byte("\n")) {
		line = bytes.ToUpper(bytes.TrimSpace(line))
		if i := bytes.IndexAny(line, ":;"); i >= 0 {
			name := line[:i]
			if j := bytes.LastIndexByte(name, '.'); j >= 0 {
				name = name[j+1:]
			}
			if string(name) == prop || prop == "BEGIN:VCARD" && string(line) == prop {
				n++
			}
		}
	}
	return n
}

// saveContacts replaces user's contacts with list. A list without a single
// number is refused, so a broken upload doesn't wipe them.
func saveContacts(d *sql.DB, user string, list []contact) (int, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM contacts WHERE user = ?`, user); err != nil {
		return 0, err
	}
	saved := 0
	for _, c := range list {
		key := numberKey(c.Number)
		if key == "" || len(key) > 20 {
			continue
		}
		name := clip(c.Name, 200)
		res, err := tx.Exec(`INSERT OR IGNORE INTO contacts (user, key, name, number, label, org, related) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			user, key, name, c.Number, clip(c.Label, 40), clip(c.Org, 200), clip(c.Related, 2000))
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			saved++
		}
		if saved >= maxContacts {
			break
		}
	}
	if saved == 0 {
		return 0, errNoContacts
	}
	return saved, tx.Commit()
}

var errNoContacts = errors.New("no contacts with phone numbers")

// ---- the API --------------------------------------------------------------

type shortcutInfo struct {
	Connected bool  `json:"connected"`
	Synced    int64 `json:"synced,omitempty"` // Unix ms of its last upload
}

// listContacts gives the person's own contacts, and whether a Shortcut sends
// them.
func (ws *webServer) listContacts(w http.ResponseWriter, r *http.Request, s *session) {
	d, err := callDB()
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	list := []contact{}
	rows, err := d.Query(`SELECT name, number, label, org FROM contacts WHERE user = ? ORDER BY name`, s.Sub)
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	for rows.Next() {
		var c contact
		if rows.Scan(&c.Name, &c.Number, &c.Label, &c.Org) == nil {
			list = append(list, c)
		}
	}
	rows.Close()
	var sc shortcutInfo
	var synced int64
	if d.QueryRow(`SELECT synced FROM contact_links WHERE user = ?`, s.Sub).Scan(&synced) == nil {
		sc = shortcutInfo{Connected: true, Synced: synced}
	}
	writeJSON(w, map[string]any{"contacts": list, "shortcut": sc})
}

// importContacts replaces the person's contacts with an uploaded vCard file.
func (ws *webServer) importContacts(w http.ResponseWriter, r *http.Request, s *session) {
	ws.storeContacts(w, r, s.Sub, s.Name, "import")
}

func (ws *webServer) storeContacts(w http.ResponseWriter, r *http.Request, user, who, how string) {
	list, shape, err := readContacts(w, r)
	if err != nil {
		log.Printf("contacts: %s's upload by %s: %v", who, how, err)
		http.Error(w, "couldn't read the contacts", http.StatusBadRequest)
		return
	}
	d, err := callDB()
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	n, err := saveContacts(d, user, list)
	if err == errNoContacts {
		log.Printf("contacts: %s's upload by %s had no numbers: %s", who, how, shape)
		http.Error(w, "no contacts with phone numbers", http.StatusBadRequest)
		return
	}
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	log.Printf("contacts: %s's %d numbers came by %s", who, n, how)
	writeJSON(w, map[string]int{"saved": n})
}

// clearContacts removes the person's contacts.
func (ws *webServer) clearContacts(w http.ResponseWriter, r *http.Request, s *session) {
	if d, err := callDB(); err == nil {
		if _, err := d.Exec(`DELETE FROM contacts WHERE user = ?`, s.Sub); err != nil {
			log.Printf("contacts: %v", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// disconnectShortcut stops the person's Shortcut sending contacts.
func (ws *webServer) disconnectShortcut(w http.ResponseWriter, r *http.Request, s *session) {
	if d, err := callDB(); err == nil {
		if _, err := d.Exec(`DELETE FROM contact_links WHERE user = ?`, s.Sub); err != nil {
			log.Printf("contacts: %v", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// newLinkToken starts connecting a Shortcut: a fresh token, and the page to
// approve it on.
func (ws *webServer) newLinkToken(w http.ResponseWriter, r *http.Request) {
	d, err := callDB()
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	old := time.Now().Add(-linkTTL).UnixMilli()
	if _, err := d.Exec(`DELETE FROM contact_links WHERE user = '' AND created < ?`, old); err != nil {
		log.Printf("contacts: %v", err)
	}
	var pending int
	if d.QueryRow(`SELECT COUNT(*) FROM contact_links WHERE user = ''`).Scan(&pending) != nil || pending >= maxPending {
		http.Error(w, "too many tokens waiting; try again later", http.StatusTooManyRequests)
		return
	}
	token := rand.Text() + rand.Text() // 52 characters, 260 bits
	if _, err := d.Exec(`INSERT INTO contact_links (hash, created) VALUES (?, ?)`, hashToken(token), time.Now().UnixMilli()); err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	base := strings.TrimSuffix(publicURL, "/")
	writeJSON(w, map[string]string{"token": token, "url": base + "/contacts/link?token=" + token})
}

// pendingToken reports whether token is waiting for approval.
func pendingToken(d *sql.DB, token string) bool {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM contact_links WHERE hash = ? AND user = '' AND created >= ?`,
		hashToken(token), time.Now().Add(-linkTTL).UnixMilli()).Scan(&n)
	return err == nil && n == 1
}

var linkPage = template.Must(template.New("link").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>Connect a Shortcut · Landline</title>
<link rel="stylesheet" href="/link.css">
</head>
<body>
<main class="card">
<img src="/icon-192.png" alt="" width="56" height="56">
{{if eq .Step "ask"}}
<h1>Connect a Shortcut?</h1>
<p>It will send your iPhone contacts to Landline as <strong>{{.Name}}</strong>, so callers show by name. Only you see them.</p>
<p class="muted">Continue only if you started this from the Landline Contacts Shortcut on your phone.</p>
<form method="post" action="/contacts/link">
<button class="primary" type="submit">Connect</button>
</form>
{{else if eq .Step "done"}}
<h1>Connected</h1>
<p>Close this window and go back to the Shortcut to continue. It sends your contacts now, and again each time it runs.</p>
{{else}}
<h1>This link has expired</h1>
<p>Run the Shortcut again to get a new one.</p>
{{end}}
</main>
</body>
</html>
`))

func showLinkPage(w http.ResponseWriter, status int, step, name string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = linkPage.Execute(w, map[string]string{"Step": step, "Name": name})
}

// linkStart is where a Shortcut sends the person: the token moves into a
// cookie, out of the address, and the person signs in if they need to, then
// is asked to approve.
func (ws *webServer) linkStart(w http.ResponseWriter, r *http.Request) {
	if token := r.URL.Query().Get("token"); token != "" {
		d, err := callDB()
		if !tokenPattern.MatchString(token) || err != nil || !pendingToken(d, token) {
			showLinkPage(w, http.StatusGone, "expired", "")
			return
		}
		ws.setCookie(w, linkCookie, token, "/contacts", linkTTL)
		http.Redirect(w, r, "/contacts/link", http.StatusSeeOther)
		return
	}
	c, err := r.Cookie(linkCookie)
	d, derr := callDB()
	if err != nil || derr != nil || !tokenPattern.MatchString(c.Value) || !pendingToken(d, c.Value) {
		showLinkPage(w, http.StatusGone, "expired", "")
		return
	}
	s := ws.session(r)
	if s == nil {
		http.Redirect(w, r, "/auth/login?next=/contacts/link", http.StatusSeeOther)
		return
	}
	showLinkPage(w, http.StatusOK, "ask", s.Name)
}

// linkApprove gives the token in the cookie to the person signed in. They
// can have one Shortcut connected: an older one stops working.
func (ws *webServer) linkApprove(w http.ResponseWriter, r *http.Request, s *session) {
	c, err := r.Cookie(linkCookie)
	d, derr := callDB()
	if err != nil || derr != nil || !tokenPattern.MatchString(c.Value) {
		showLinkPage(w, http.StatusGone, "expired", "")
		return
	}
	ws.clearCookie(w, linkCookie, "/contacts")
	hash := hashToken(c.Value)
	tx, err := d.Begin()
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE contact_links SET user = ? WHERE hash = ? AND user = '' AND created >= ?`,
		s.Sub, hash, time.Now().Add(-linkTTL).UnixMilli())
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		showLinkPage(w, http.StatusGone, "expired", "")
		return
	}
	if _, err := tx.Exec(`DELETE FROM contact_links WHERE user = ? AND hash != ?`, s.Sub, hash); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	log.Printf("contacts: %s connected a Shortcut", s.Name)
	showLinkPage(w, http.StatusOK, "done", s.Name)
}

// syncContacts takes contacts from a connected Shortcut, which identifies
// itself by its token: Authorization: Bearer <token>.
func (ws *webServer) syncContacts(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	d, err := callDB()
	if err != nil {
		log.Printf("contacts: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	var user string
	if !ok || !tokenPattern.MatchString(token) ||
		d.QueryRow(`SELECT user FROM contact_links WHERE hash = ?`, hashToken(token)).Scan(&user) != nil {
		http.Error(w, "This Shortcut is not connected. Run it again to connect it.", http.StatusUnauthorized)
		return
	}
	if user == "" {
		http.Error(w, "Not approved yet: sign in and tap Connect first.", http.StatusForbidden)
		return
	}
	rec := &statusRecorder{ResponseWriter: w}
	ws.storeContacts(rec, r, user, user, "Shortcut")
	if rec.status == 0 || rec.status == http.StatusOK {
		if _, err := d.Exec(`UPDATE contact_links SET synced = ? WHERE hash = ?`, time.Now().UnixMilli(), hashToken(token)); err != nil {
			log.Printf("contacts: %v", err)
		}
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

// layout shows the form of up to n characters of s without what they say:
// letters as a, digits as 9, the rest as it is.
func layout(s string, n int) string {
	var b strings.Builder
	for i, r := range s {
		if i >= n {
			b.WriteString("…")
			break
		}
		switch {
		case unicode.IsLetter(r):
			b.WriteByte('a')
		case unicode.IsDigit(r):
			b.WriteByte('9')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// readZip reads the vCards in a zip archive's files.
func readZip(b []byte, add func(contact)) (files, cards, tels int, err error) {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return 0, 0, 0, err
	}
	if len(zr.File) > maxContacts {
		return 0, 0, 0, errors.New("too many files")
	}
	total := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.UncompressedSize64 > 4<<20 {
			continue
		}
		if total > 64<<20 {
			return files, cards, tels, errors.New("archive too big")
		}
		rc, err := f.Open()
		if err != nil {
			return files, cards, tels, err
		}
		v, err := io.ReadAll(io.LimitReader(rc, 4<<20))
		rc.Close()
		if err != nil {
			return files, cards, tels, err
		}
		total += len(v)
		v = textOf(v)
		files++
		cards += countLines(v, "BEGIN:VCARD")
		tels += countLines(v, "TEL")
		if err := parseVCards(bytes.NewReader(v), add); err != nil {
			return files, cards, tels, err
		}
	}
	return files, cards, tels, nil
}

// clip cuts s to at most n bytes, on a character boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
