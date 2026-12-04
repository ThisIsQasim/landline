package main

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type header struct{ name, value string }

// Msg is a parsed SIP request or response.
type Msg struct {
	First      string
	Headers    []header
	Body       string
	IsResponse bool
	Code       int
	Method     string
}

var compactNames = map[string]string{
	"v": "via", "f": "from", "t": "to", "i": "call-id", "m": "contact",
	"l": "content-length", "c": "content-type", "k": "supported",
}

func parseMsg(b []byte) (*Msg, error) {
	head, body, _ := strings.Cut(string(b), "\r\n\r\n")
	lines := strings.Split(head, "\r\n")
	m := &Msg{First: lines[0], Body: body}
	for _, l := range lines[1:] {
		if (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) && len(m.Headers) > 0 {
			m.Headers[len(m.Headers)-1].value += " " + strings.TrimSpace(l)
			continue
		}
		n, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		n = strings.ToLower(strings.TrimSpace(n))
		if full, ok := compactNames[n]; ok {
			n = full
		}
		m.Headers = append(m.Headers, header{n, strings.TrimSpace(v)})
	}
	f := strings.Fields(m.First)
	if len(f) < 2 {
		return nil, errors.New("bad first line")
	}
	if f[0] == "SIP/2.0" {
		m.IsResponse = true
		m.Code, _ = strconv.Atoi(f[1])
	} else {
		m.Method = f[0]
	}
	if m.Get("call-id") == "" || m.Get("cseq") == "" {
		return nil, errors.New("missing Call-ID or CSeq")
	}
	return m, nil
}

func (m *Msg) Get(name string) string {
	for _, h := range m.Headers {
		if h.name == name {
			return h.value
		}
	}
	return ""
}

func (m *Msg) All(name string) []string {
	var out []string
	for _, h := range m.Headers {
		if h.name == name {
			out = append(out, h.value)
		}
	}
	return out
}

func (m *Msg) CSeq() (int, string) {
	f := strings.Fields(m.Get("cseq"))
	if len(f) != 2 {
		return 0, ""
	}
	n, _ := strconv.Atoi(f[0])
	return n, f[1]
}

var uriInBrackets = regexp.MustCompile(`<([^>]*)>`)

// bracketURI returns the URI inside <...>, or the value up to the first ';'.
func bracketURI(v string) string {
	if m := uriInBrackets.FindStringSubmatch(v); m != nil {
		return m[1]
	}
	u, _, _ := strings.Cut(strings.TrimSpace(v), ";")
	return u
}

var routeEntry = regexp.MustCompile(`<[^>]*>[^,]*`)

// splitRoutes splits Record-Route values (possibly comma-joined) into entries.
func splitRoutes(values []string) []string {
	var out []string
	for _, v := range values {
		for _, e := range routeEntry.FindAllString(v, -1) {
			out = append(out, strings.TrimSpace(e))
		}
	}
	return out
}

func hasTag(v string) bool { return strings.Contains(v, ";tag=") }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newBranch() string { return "z9hG4bK" + randHex(12) }

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

var authParam = regexp.MustCompile(`(\w+)=(?:"([^"]*)"|([^,\s]+))`)

func parseChallenge(v string) map[string]string {
	out := map[string]string{}
	for _, m := range authParam.FindAllStringSubmatch(v, -1) {
		val := m[2]
		if val == "" {
			val = m[3]
		}
		out[strings.ToLower(m[1])] = val
	}
	return out
}

// loadCreds reads the first VoIPSIPLine row that has a user name and password.
func loadCreds(path string) (user, pass, digestUser string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", err
	}
	section := ""
	var rows []map[string]string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "=== ") && strings.HasSuffix(line, " ===") {
			section = strings.TrimSuffix(strings.TrimPrefix(line, "=== "), " ===")
			continue
		}
		if section != "VoIPSIPLine" {
			continue
		}
		if strings.HasPrefix(line, "-- row ") || len(rows) == 0 {
			rows = append(rows, map[string]string{})
			if strings.HasPrefix(line, "-- row ") {
				continue
			}
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			rows[len(rows)-1][k] = v
		}
	}
	for _, r := range rows {
		if r["AuthUserName"] != "" && r["AuthPassword"] != "" {
			du := r["DigestUserName"]
			if du == "" {
				du = r["AuthUserName"]
			}
			return r["AuthUserName"], r["AuthPassword"], du, nil
		}
	}
	return "", "", "", fmt.Errorf("no usable VoIPSIPLine row in %s", path)
}

var infoSignal = regexp.MustCompile(`(?i)signal\s*=\s*([0-9*#A-D])`)

// infoKey reads a key press from a SIP INFO body (application/dtmf-relay
// "Signal=5", or application/dtmf with just the key), or returns 0.
func infoKey(body string) byte {
	if m := infoSignal.FindStringSubmatch(body); m != nil {
		return strings.ToUpper(m[1])[0]
	}
	if b := strings.TrimSpace(body); len(b) == 1 && strings.ContainsAny(b, "0123456789*#ABCD") {
		return b[0]
	}
	return 0
}
