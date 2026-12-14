package main

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestNumberKey(t *testing.T) {
	for in, want := range map[string]string{
		"+92 300 0000123":   "3000000123",
		"0300-0000123":      "3000000123",
		"923000000123":      "3000000123",
		"00923000000123":    "3000000123",
		"(042) 55501111":    "4255501111",
		"tel:+923000000123": "3000000123",
		"+44 20 7946 0958":  "+442079460958",
		"0044 20 7946 0958": "+442079460958",
		"55501111":          "55501111",
		"anonymous":         "",
	} {
		if got := numberKey(in); got != want {
			t.Errorf("numberKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// An iPhone's export: grouped TEL lines, a folded photo, escapes, and a
// card with only a company name.
const iosVCards = "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Doe;Alex;;;\r\nFN:Alex Doe\r\n" +
	"item1.TEL;type=pref:+92 300 0000123\r\nitem1.X-ABLabel:mobile\r\nTEL;type=HOME;type=VOICE:(042) 55501111\r\n" +
	"PHOTO;ENCODING=b;TYPE=JPEG:/9j/4AAQSkZJRgABAQAASABIAAD/4QBMRXhpZgAATU0AKgAAAAgAAYdpAAQAAAABAAAAGgAAAAAAA6ABAAMAAAABAAEAAKACAAQ\r\n" +
	" AAAABAAAAZKADAAQAAAABAAAAZAAAAAD/7QA4UGhvdG9zaG9wIDMuMAA4QklNBAQAAAAAAAA4QklNBCUAAAAAABDUHYzZjwCyBOmACZjp\r\n" +
	" TEL:not a number\r\nEND:VCARD\r\n" +
	"BEGIN:VCARD\r\nVERSION:3.0\r\nN:;;;;\r\nFN:\r\nORG:Gas Co\\, Springfield;Billing\r\nTEL;type=WORK:042 111 000 333\r\nEND:VCARD\r\n" +
	"BEGIN:VCARD\r\nVERSION:3.0\r\nN:Doe;Ben;;Dr.;\r\nTEL:0321 0000321\r\nEND:VCARD\r\n" +
	"BEGIN:VCARD\r\nVERSION:3.0\r\nFN:No Number\r\nEMAIL:a@b.c\r\nEND:VCARD\r\n"

// An iPhone's own labels, in groups, and a custom one, with a company.
// A company's card from an iPhone: named after the company.
const companyCard = "BEGIN:VCARD\r\nVERSION:3.0\r\nN:;;;;\r\nFN:Acme Power\r\nORG:Acme Power;\r\nX-ABShowAs:COMPANY\r\nTEL;type=MAIN:042 00009920\r\nEND:VCARD\r\n"

const appleLabels = "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Roe;Kim;;;\r\nFN:Kim Roe\r\nORG:Acme Textiles;\r\n" +
	"item1.TEL;type=pref:0333 0000222\r\nitem1.X-ABLabel:_$!<Mobile>!$_\r\n" +
	"item2.TEL:042 30000321\r\nitem2.X-ABLabel:_$!<WorkFAX>!$_\r\n" +
	"item3.TEL:0300 0000456\r\nitem3.X-ABLabel:Spare\r\n" +
	"TEL;type=IPHONE;type=CELL;type=VOICE:0321 0000555\r\nEND:VCARD\r\n"

// An older phone's export: version 2.1, quoted-printable with a soft break.
const oldVCard = "BEGIN:VCARD\nVERSION:2.1\nFN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:=C3=81lvaro =\nP=C3=A9rez\nTEL;CELL:+34 600 000 000\nEND:VCARD\n"

func TestParseVCards(t *testing.T) {
	var got []contact
	if err := parseVCards(strings.NewReader(iosVCards+oldVCard+appleLabels+companyCard), func(c contact) { got = append(got, c) }); err != nil {
		t.Fatal(err)
	}
	want := []contact{
		{"Alex Doe", "+92 300 0000123", "mobile", "", ""},
		{"Alex Doe", "(042) 55501111", "home", "", ""},
		{"Gas Co, Springfield", "042 111 000 333", "work", "Gas Co, Springfield", ""}, // only a company: named after it
		{"Dr. Ben Doe", "0321 0000321", "", "", ""},
		{"Álvaro Pérez", "+34 600 000 000", "mobile", "", ""},
		{"Kim Roe", "0333 0000222", "mobile", "Acme Textiles", ""},
		{"Kim Roe", "042 30000321", "work fax", "Acme Textiles", ""},
		{"Kim Roe", "0300 0000456", "Spare", "Acme Textiles", ""},
		{"Kim Roe", "0321 0000555", "iPhone", "Acme Textiles", ""},
		{"Acme Power", "042 00009920", "main", "Acme Power", ""}, // the phone names it after the company
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %v, want %v", i, got[i], want[i])
		}
	}
}

func TestContactName(t *testing.T) {
	setupDirs(t)
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := saveContacts(d, "u1", []contact{{Name: "Alex", Number: "+92 300 0000123", Label: "mobile", Org: "Acme"}, {Name: "Home", Number: "042 55501111"}, {Name: "Twice", Number: "03000000123"}}); err != nil {
		t.Fatal(err)
	}
	for number, want := range map[string]string{
		"03000000123":   "Alex", // the first of two with the same number
		"+923000000123": "Alex",
		"55501111":      "Home", // a local call without the area code
		"4255501111":    "Home",
		"34619":         "",
		"03000000999":   "",
	} {
		if got := contactName(d, "u1", number); got != want {
			t.Errorf("u1, %s: %q, want %q", number, got, want)
		}
	}
	if got := contactName(d, "u2", "03000000123"); got != "" {
		t.Errorf("u2 sees u1's contact %q", got)
	}
	if _, err := saveContacts(d, "u1", nil); err != errNoContacts {
		t.Errorf("an empty list: %v", err)
	}
	if contactName(d, "u1", "03000000123") != "Alex" {
		t.Error("an empty list wiped the contacts")
	}
}

// signInAs signs a client in through the fake provider as sub.
func signInAs(t *testing.T, f *fakeOIDC, ui *httptest.Server, sub string) *http.Client {
	f.sub = sub
	return signIn(t, ui)
}

func contactsOf(t *testing.T, c *http.Client, base string) (list []contact, sc shortcutInfo) {
	var v struct {
		Contacts []contact
		Shortcut shortcutInfo
	}
	if code := getJSON(t, c, base+"/api/contacts", &v); code != 200 {
		t.Fatalf("contacts: %d", code)
	}
	return v.Contacts, v.Shortcut
}

func TestContactsImport(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ts := httptest.NewServer(nil)
	defer ts.Close()
	setupWeb(t, f, ts, nil)
	ann := signInAs(t, f, ts, "ann")
	bob := signInAs(t, f, ts, "bob")

	post := func(c *http.Client, body string, origin string) int {
		req, _ := http.NewRequest("POST", ts.URL+"/api/contacts", strings.NewReader(body))
		req.Header.Set("Content-Type", "text/vcard")
		req.Header.Set("Origin", origin)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := post(ann, iosVCards, "https://evil.example"); code != 403 {
		t.Fatalf("from another site: %d", code)
	}
	if code := post(ann, iosVCards, ts.URL); code != 200 {
		t.Fatalf("import: %d", code)
	}
	if code := post(ann, "BEGIN:VCARD\nFN:x\nEND:VCARD\n", ts.URL); code != 400 {
		t.Fatalf("no numbers: %d", code)
	}
	list, _ := contactsOf(t, ann, ts.URL)
	if len(list) != 4 {
		t.Fatalf("ann's contacts: %v", list)
	}
	if list, _ := contactsOf(t, bob, ts.URL); len(list) != 0 {
		t.Fatalf("bob sees %v", list)
	}
	req, _ := http.NewRequest("DELETE", ts.URL+"/api/contacts", nil)
	req.Header.Set("Origin", ts.URL)
	if res, err := ann.Do(req); err != nil || res.StatusCode != 204 {
		t.Fatalf("clear: %v %v", res, err)
	}
	if list, _ := contactsOf(t, ann, ts.URL); len(list) != 0 {
		t.Fatalf("after clearing: %v", list)
	}
}

// The Shortcut's whole journey: a token, the link page, signing in,
// approving, and uploading with the token.
func TestShortcutLink(t *testing.T) {
	setupDirs(t)
	f := newFakeOIDC(t, "Sam")
	ts := httptest.NewServer(nil)
	defer ts.Close()
	setupWeb(t, f, ts, nil)
	shortcut := &http.Client{}

	newToken := func() (token, link string) {
		res, err := shortcut.Post(ts.URL+"/api/contacts/token", "", nil)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("token: %v %v", res, err)
		}
		var v struct{ Token, URL string }
		json.NewDecoder(res.Body).Decode(&v)
		res.Body.Close()
		return v.Token, v.URL
	}
	sync := func(token string) int {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		for _, card := range strings.SplitAfter(iosVCards, "END:VCARD\r\n") {
			if card != "" {
				w, _ := mw.CreateFormFile("contacts", "contact.vcf")
				io.WriteString(w, card)
			}
		}
		mw.Close()
		req, _ := http.NewRequest("POST", ts.URL+"/api/contacts/sync", &b)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := shortcut.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	token, link := newToken()
	if !strings.HasPrefix(link, ts.URL+"/contacts/link?token=") || !tokenPattern.MatchString(token) {
		t.Fatalf("link %q token %q", link, token)
	}
	if c := sync(token); c != 403 {
		t.Fatalf("before approval: %d", c)
	}

	// The in-app browser: not signed in yet.
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	f.sub = "ann"
	res, err := browser.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.Request.URL.Path != "/contacts/link" || res.Request.URL.RawQuery != "" || !bytes.Contains(page, []byte("Connect a Shortcut?")) {
		t.Fatalf("after sign-in: %s %s\n%s", res.Request.URL, res.Status, page)
	}

	// Approving needs the page's own origin.
	approve := func(c *http.Client, origin string) (int, string) {
		req, _ := http.NewRequest("POST", ts.URL+"/contacts/link", strings.NewReader(""))
		req.Header.Set("Origin", origin)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, string(b)
	}
	if c, _ := approve(browser, "https://evil.example"); c != 403 {
		t.Fatalf("approved from another site: %d", c)
	}
	if c, page := approve(browser, ts.URL); c != 200 || !strings.Contains(page, "Connected") {
		t.Fatalf("approve: %d %s", c, page)
	}
	if c, _ := approve(browser, ts.URL); c != 410 {
		t.Fatalf("approved twice: %d", c)
	}
	if c := sync(token); c != 200 {
		t.Fatalf("sync: %d", c)
	}
	if c := sync(strings.Repeat("A", 52)); c != 401 {
		t.Fatalf("an unknown token: %d", c)
	}

	ann := signInAs(t, f, ts, "ann")
	list, sc := contactsOf(t, ann, ts.URL)
	if len(list) != 4 || !sc.Connected || sc.Synced == 0 {
		t.Fatalf("ann: %v %+v", list, sc)
	}
	bob := signInAs(t, f, ts, "bob")
	if list, sc := contactsOf(t, bob, ts.URL); len(list) != 0 || sc.Connected {
		t.Fatalf("bob: %v %+v", list, sc)
	}

	// A second Shortcut replaces the first.
	token2, link2 := newToken()
	res, _ = ann.Get(link2)
	res.Body.Close()
	if c, _ := approve(ann, ts.URL); c != 200 {
		t.Fatalf("second approve: %d", c)
	}
	if c := sync(token); c != 401 {
		t.Fatalf("the first token after a second: %d", c)
	}
	if c := sync(token2); c != 200 {
		t.Fatalf("the second token: %d", c)
	}

	// Disconnecting stops it.
	req, _ := http.NewRequest("DELETE", ts.URL+"/api/contacts/shortcut", nil)
	req.Header.Set("Origin", ts.URL)
	if res, err := ann.Do(req); err != nil || res.StatusCode != 204 {
		t.Fatalf("disconnect: %v %v", res, err)
	}
	if c := sync(token2); c != 401 {
		t.Fatalf("after disconnecting: %d", c)
	}

	// A link that was never given out, or has been used.
	res, _ = browser.Get(ts.URL + "/contacts/link?token=" + url.QueryEscape(strings.Repeat("B", 52)))
	res.Body.Close()
	if res.StatusCode != 410 {
		t.Fatalf("unknown link: %d", res.StatusCode)
	}
}

// A push carries the caller's name from each device's own person's contacts.
func TestPushNames(t *testing.T) {
	setupDirs(t)
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	saveContacts(d, "ann", []contact{{Name: "Alex", Number: "03000000123"}})
	got := map[string]string{}
	devs := map[string]testDevice{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		who := strings.TrimPrefix(r.URL.Path, "/")
		var n pushNote
		json.Unmarshal(decryptPush(t, body, devs[who].key, devs[who].auth), &n)
		got[who] = n.Name
		w.WriteHeader(201)
	}))
	defer srv.Close()
	for _, who := range []string{"ann", "bob"} {
		dev := newTestDevice(t, srv.URL+"/"+who)
		devs[who] = dev
		if _, err := d.Exec(`INSERT INTO push (endpoint, user, p256dh, auth) VALUES (?, ?, ?, ?)`,
			dev.sub.Endpoint, who, dev.sub.Keys.P256dh, dev.sub.Keys.Auth); err != nil {
			t.Fatal(err)
		}
	}
	sendAll(pushNote{Kind: "ring", Number: "+923000000123"}, 30, "high")
	if got["ann"] != "Alex" || got["bob"] != "" || len(got) != 2 {
		t.Fatalf("names %v", got)
	}
}

// Exports with a byte order mark, in UTF-8 or UTF-16, read the same.
func TestVCardEncodings(t *testing.T) {
	card := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Alex\r\nTEL:0300 0000123\r\nEND:VCARD\r\n"
	u16 := []byte{0xff, 0xfe}
	for _, r := range card {
		u16 = append(u16, byte(r), 0)
	}
	for name, b := range map[string][]byte{"utf-8 bom": append([]byte("\xef\xbb\xbf"), card...), "utf-16le": u16} {
		var got []contact
		if err := parseVCards(bytes.NewReader(textOf(b)), func(c contact) { got = append(got, c) }); err != nil || len(got) != 1 || got[0].Name != "Alex" {
			t.Errorf("%s: %v %v", name, got, err)
		}
		if n := countLines(textOf(b), "TEL"); n != 1 {
			t.Errorf("%s: %d phone lines", name, n)
		}
	}
}

// A form whose field holds vCard text reads the same as a file.
func TestVCardsInForm(t *testing.T) {
	req := httptest.NewRequest("POST", "/", strings.NewReader("contacts="+url.QueryEscape(iosVCards)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	list, shape, err := readContacts(httptest.NewRecorder(), req)
	if err != nil || len(list) != 4 || !strings.Contains(shape, `looks like "aaaaa:aaaaa`) {
		t.Fatalf("%v %v %s", list, err, shape)
	}
}

// Make Archive's zip, a vCard file a contact, sent as the body.
func TestVCardZip(t *testing.T) {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for i, card := range strings.SplitAfter(iosVCards, "END:VCARD\r\n") {
		if card != "" {
			w, _ := zw.Create(fmt.Sprintf("Contact %d.vcf", i))
			io.WriteString(w, card)
		}
	}
	zw.Close()
	req := httptest.NewRequest("POST", "/", &b)
	req.Header.Set("Content-Type", "application/zip")
	list, shape, err := readContacts(httptest.NewRecorder(), req)
	if err != nil || len(list) != 4 || !strings.Contains(shape, "zip of 4 files, 4 cards") {
		t.Fatalf("%v %v %s", list, err, shape)
	}
}

// A database from before numbers had labels and companies gets them, and
// keeps its contacts.
func TestContactsTableUpgrade(t *testing.T) {
	setupDirs(t)
	old, err := sql.Open("sqlite", "file:"+callLogPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE contacts (user TEXT NOT NULL, key TEXT NOT NULL, name TEXT NOT NULL,
		number TEXT NOT NULL, PRIMARY KEY (user, key));
		INSERT INTO contacts VALUES ('u1', '3000000123', 'Alex', '0300 0000123')`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	d, err := callDB()
	if err != nil {
		t.Fatal(err)
	}
	if contactName(d, "u1", "03000000123") != "Alex" {
		t.Fatal("lost the old contact")
	}
	if _, err := saveContacts(d, "u1", []contact{{Name: "Kim", Number: "0333 0000222", Label: "mobile", Org: "Acme"}}); err != nil {
		t.Fatal(err)
	}
	var label, org string
	if err := d.QueryRow(`SELECT label, org FROM contacts WHERE user = 'u1'`).Scan(&label, &org); err != nil || label != "mobile" || org != "Acme" {
		t.Fatalf("%q %q %v", label, org, err)
	}
}
