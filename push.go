package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"crypto/hkdf"
)

// Push notifications to the people's phones and computers, by Web Push
// (RFC 8030), with the message encrypted for the device (RFC 8291) and the
// server identified by its VAPID key (RFC 8292). The same request works with
// every browser's push service, Apple's included.
//
// Each device that turns notifications on leaves a subscription: the push
// service's URL for it and the keys to encrypt for it. They are kept with the
// call log, with the server's own key pair.

var b64 = base64.RawURLEncoding

// pushDevices is how many devices take notifications: while there are some,
// incoming calls ring long enough to answer from one.
var pushDevices atomic.Int32

// Push services a subscription may point at: the server sends to nothing
// else.
var pushHosts = []string{".googleapis.com", ".google.com", ".push.apple.com", ".push.services.mozilla.com", ".notify.windows.com"}

func initPush(d *sql.DB) error {
	_, err := d.Exec(`
		CREATE TABLE IF NOT EXISTS push (
			endpoint TEXT PRIMARY KEY,
			user     TEXT NOT NULL,
			p256dh   TEXT NOT NULL,
			auth     TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS push_key (
			id      INTEGER PRIMARY KEY CHECK (id = 1),
			private TEXT NOT NULL
		)`)
	if err == nil {
		countPushDevices(d)
	}
	return err
}

func countPushDevices(d *sql.DB) {
	var n int32
	if err := d.QueryRow(`SELECT COUNT(*) FROM push`).Scan(&n); err != nil {
		log.Printf("push: %v", err)
		return
	}
	pushDevices.Store(n)
}

// vapidKey returns the server's key pair, making it the first time.
func vapidKey(d *sql.DB) (*ecdsa.PrivateKey, error) {
	var s string
	err := d.QueryRow(`SELECT private FROM push_key WHERE id = 1`).Scan(&s)
	if err == sql.ErrNoRows {
		k, kerr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if kerr != nil {
			return nil, kerr
		}
		raw, _ := k.Bytes()
		if _, err := d.Exec(`INSERT OR IGNORE INTO push_key (id, private) VALUES (1, ?)`, b64.EncodeToString(raw)); err != nil {
			return nil, err
		}
		err = d.QueryRow(`SELECT private FROM push_key WHERE id = 1`).Scan(&s)
	}
	if err != nil {
		return nil, err
	}
	raw, err := b64.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
}

type pushSub struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	user string
}

// check makes sure a subscription is one a push service gave out.
func (s *pushSub) check() error {
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || len(s.Endpoint) > 2000 {
		return errors.New("not a push service URL")
	}
	host := "." + u.Hostname()
	ok := false
	for _, h := range pushHosts {
		ok = ok || strings.HasSuffix(host, h)
	}
	if !ok {
		return errors.New("not a known push service")
	}
	pub, err1 := b64.DecodeString(s.Keys.P256dh)
	auth, err2 := b64.DecodeString(s.Keys.Auth)
	if err1 != nil || err2 != nil || len(auth) != 16 {
		return errors.New("bad keys")
	}
	if _, err := ecdh.P256().NewPublicKey(pub); err != nil {
		return errors.New("bad keys")
	}
	return nil
}

// ---- the API --------------------------------------------------------------

// pushKey gives the server's public key, which devices subscribe with.
func (ws *webServer) pushKey(w http.ResponseWriter, r *http.Request, s *session) {
	d, err := callDB()
	var k *ecdsa.PrivateKey
	if err == nil {
		k, err = vapidKey(d)
	}
	if err != nil {
		log.Printf("push: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	pub, _ := k.PublicKey.Bytes()
	writeJSON(w, map[string]string{"key": b64.EncodeToString(pub)})
}

// subscribe keeps a device's subscription, for the person signed in on it.
func (ws *webServer) subscribe(w http.ResponseWriter, r *http.Request, s *session) {
	var sub pushSub
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&sub); err != nil || sub.check() != nil {
		http.Error(w, "bad subscription", http.StatusBadRequest)
		return
	}
	d, err := callDB()
	if err == nil {
		_, err = d.Exec(`INSERT INTO push (endpoint, user, p256dh, auth) VALUES (?, ?, ?, ?)
			ON CONFLICT (endpoint) DO UPDATE SET user = excluded.user, p256dh = excluded.p256dh, auth = excluded.auth`,
			sub.Endpoint, s.Sub, sub.Keys.P256dh, sub.Keys.Auth)
	}
	if err != nil {
		log.Printf("push: %v", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	countPushDevices(d)
	w.WriteHeader(http.StatusNoContent)
}

// unsubscribe forgets a device.
func (ws *webServer) unsubscribe(w http.ResponseWriter, r *http.Request, s *session) {
	var sub pushSub
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&sub); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if d, err := callDB(); err == nil {
		dropPushSub(d, sub.Endpoint)
	}
	w.WriteHeader(http.StatusNoContent)
}

func dropPushSub(d *sql.DB, endpoint string) {
	if _, err := d.Exec(`DELETE FROM push WHERE endpoint = ?`, endpoint); err != nil {
		log.Printf("push: %v", err)
	}
	countPushDevices(d)
}

// ---- what is sent ---------------------------------------------------------

// pushNote is a notification's content; the service worker words it.
type pushNote struct {
	Kind    string  `json:"kind"`           // ring, message, missed, answered; for a call dialled from the app: dialanswered, dialended; for a call placed over MCP: pickedup, joined, notjoined, hungup
	Tag     string  `json:"tag"`            // one notification per call: later ones replace it
	Number  string  `json:"number"`         // the caller
	Name    string  `json:"name,omitempty"` // the caller, from the device's person's contacts
	Seconds float64 `json:"seconds"`        // a message's length
	User    string  `json:"user,omitempty"`
	Unread  *int    `json:"unread,omitempty"` // for the app icon's badge
	To      string  `json:"-"`                // only this account's devices; all when empty
}

// ringing tells every device that a call is ringing.
func ringing(s lineState) {
	n := pushNote{Kind: "ring", Tag: "call-" + s.ID, Number: s.Number}
	queuePush(n, 30, "high")
}

// callEnded tells every device how an incoming call ended, replacing its
// ringing notification.
func callEnded(c *Call, r callRecord) {
	if r.Direction != "in" {
		return
	}
	n := pushNote{Tag: "call-" + c.callID, Number: r.Number, User: r.User}
	switch r.Result {
	case "message":
		n.Kind, n.Seconds = "message", messageSeconds(r.Message)
	case "answered":
		n.Kind = "answered"
	default:
		n.Kind = "missed"
	}
	queuePush(n, 24*3600, "normal")
}

// Notifications go out one at a time, in order, so a call's last word
// replaces its ringing rather than the other way round.
var (
	pushQueue     = make(chan func(), 32)
	pushQueueOnce sync.Once
)

func queuePush(n pushNote, ttl int, urgency string) {
	pushQueueOnce.Do(func() {
		go func() {
			for f := range pushQueue {
				f()
			}
		}()
	})
	select {
	case pushQueue <- func() { sendAll(n, ttl, urgency) }:
	default:
		log.Print("push: too many notifications waiting; dropped one")
	}
}

// sendAll sends a notification to every device, each with its own person's
// unread count.
func sendAll(n pushNote, ttl int, urgency string) {
	d, err := callDB()
	if err != nil {
		log.Printf("push: %v", err)
		return
	}
	key, err := vapidKey(d)
	if err != nil {
		log.Printf("push: %v", err)
		return
	}
	q, args := `SELECT endpoint, user, p256dh, auth FROM push`, []any{}
	if n.To != "" {
		q, args = q+` WHERE user = ?`, append(args, n.To)
	}
	rows, err := d.Query(q, args...)
	if err != nil {
		log.Printf("push: %v", err)
		return
	}
	var subs []pushSub
	for rows.Next() {
		var s pushSub
		if rows.Scan(&s.Endpoint, &s.user, &s.Keys.P256dh, &s.Keys.Auth) == nil {
			subs = append(subs, s)
		}
	}
	rows.Close()
	counts := map[string]int{}
	names := map[string]string{}
	for _, s := range subs {
		m := n
		if _, ok := names[s.user]; !ok {
			names[s.user] = contactName(d, s.user, n.Number)
		}
		m.Name = names[s.user]
		if m.Kind != "ring" && m.Kind != "pickedup" {
			if _, ok := counts[s.user]; !ok {
				msgs, missed := unreadCounts(d, s.user)
				counts[s.user] = msgs + missed
			}
			c := counts[s.user]
			m.Unread = &c
		}
		body, _ := json.Marshal(m)
		gone, err := sendPush(key, s, body, ttl, urgency)
		switch {
		case gone:
			log.Printf("push: a device of %s's is gone; forgetting it", s.user)
			dropPushSub(d, s.Endpoint)
		case err != nil:
			log.Printf("push: %v", err)
		}
	}
}

var pushClient = &http.Client{Timeout: 15 * time.Second}

// sendPush delivers one message to one device. gone says the push service
// no longer knows the device.
func sendPush(key *ecdsa.PrivateKey, s pushSub, msg []byte, ttl int, urgency string) (gone bool, err error) {
	pub, _ := b64.DecodeString(s.Keys.P256dh)
	auth, _ := b64.DecodeString(s.Keys.Auth)
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return false, err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	body, err := encryptPush(msg, pub, auth, eph, salt)
	if err != nil {
		return false, err
	}
	auth2, err := vapidAuth(key, s.Endpoint, time.Now())
	if err != nil {
		return false, err
	}
	req, err := http.NewRequest("POST", s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", auth2)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", fmt.Sprint(ttl))
	req.Header.Set("Urgency", urgency)
	res, err := pushClient.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone {
		return true, nil
	}
	if res.StatusCode/100 != 2 {
		detail, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return false, fmt.Errorf("%s answered %s: %s", hostOf(s.Endpoint), res.Status, bytes.TrimSpace(detail))
	}
	return false, nil
}

func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return "?"
	}
	return p.Host
}

// encryptPush encrypts a message for a device (RFC 8291), as one aes128gcm
// record (RFC 8188), from a one-off key pair and salt.
func encryptPush(msg, uaPublic, authSecret []byte, eph *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	ua, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, err
	}
	shared, err := eph.ECDH(ua)
	if err != nil {
		return nil, err
	}
	asPublic := eph.PublicKey().Bytes()
	sha := func() hash.Hash { return sha256.New() }
	ikm, err := hkdf.Key(sha, shared, authSecret, "WebPush: info\x00"+string(uaPublic)+string(asPublic), 32)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Key(sha, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.Write(salt)
	binary.Write(&out, binary.BigEndian, uint32(4096)) // record size
	out.WriteByte(byte(len(asPublic)))
	out.Write(asPublic)
	plain := append(append([]byte(nil), msg...), 2) // 2: the last record
	return gcm.Seal(out.Bytes(), nonce, plain, nil), nil
}

// vapidAuth is the Authorization header that identifies this server to the
// push service at endpoint (RFC 8292).
func vapidAuth(key *ecdsa.PrivateKey, endpoint string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	head := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, _ := json.Marshal(map[string]any{
		"aud": u.Scheme + "://" + u.Host,
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": strings.TrimSuffix(publicURL, "/"),
	})
	signing := head + "." + b64.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	pub, _ := key.PublicKey.Bytes()
	return fmt.Sprintf("vapid t=%s.%s, k=%s", signing, b64.EncodeToString(sig), b64.EncodeToString(pub)), nil
}
