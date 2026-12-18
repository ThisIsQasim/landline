package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The call log over MCP: the calls, the voice AI's transcripts, and links to
// download recordings and messages. A link works without signing in, for a
// while: it's signed with a key that lasts as long as the server does.

const linkLife = 10 * time.Minute

var linkKey = func() []byte {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return k
}()

func linkSig(id int64, kind, name string, exp int64) string {
	h := hmac.New(sha256.New, linkKey)
	fmt.Fprintf(h, "%d\x00%s\x00%s\x00%d", id, kind, name, exp)
	return hex.EncodeToString(h.Sum(nil))
}

// downloadPath is a signed link to the call's recording or message name,
// working until exp.
func downloadPath(id int64, kind, name string, exp time.Time) string {
	return fmt.Sprintf("/download/%d/%s/%s?exp=%d&sig=%s", id, kind, url.PathEscape(name), exp.Unix(), linkSig(id, kind, name, exp.Unix()))
}

// download serves a signed link's recording or message, as 16-bit PCM WAV.
func download(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	kind, name := r.PathValue("kind"), r.PathValue("name")
	exp, _ := strconv.ParseInt(r.URL.Query().Get("exp"), 10, 64)
	sig, _ := hex.DecodeString(r.URL.Query().Get("sig"))
	want, _ := hex.DecodeString(linkSig(id, kind, name, exp))
	if err != nil || !hmac.Equal(sig, want) || !isRecordingName(name) {
		http.NotFound(w, r)
		return
	}
	if time.Now().Unix() > exp {
		http.Error(w, "this link has expired: ask for a new one", http.StatusGone)
		return
	}
	dir := recordingsDir
	if kind == "message" {
		dir = messagesDir
	} else if kind != "recording" {
		http.NotFound(w, r)
		return
	}
	audio, err := readAlawWAV(filepath.Join(dir, name))
	if err != nil {
		http.NotFound(w, r) // deleted since
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(pcmWAV(audio)))
}

type callLogArgs struct {
	Limit   int      `json:"limit,omitempty" jsonschema:"how many calls, at most 50 (20 if not given)"`
	Before  int64    `json:"before,omitempty" jsonschema:"only calls older than this ID, for the next page"`
	VoiceAI string   `json:"voice_ai,omitempty" jsonschema:"only calls this voice AI was on, by the name get_call_log gives"`
	Search  string   `json:"search,omitempty" jsonschema:"only calls with a contact, company, person or number matching this: words match the start of a name's words, digits part of the number"`
	Filters []string `json:"filters,omitempty" jsonschema:"only calls that are all of these: missed, voicemail (left a message), unheard (a message not played yet), recorded, transcript (the voice AI kept one, or a recording or message was transcribed), incoming, outgoing, mine (placed or answered by you), agent (placed over MCP in any mode), ai, hand_over, screened_hand_over (placed over MCP in that mode), known (a contact), unknown, corporate (a company's number)"`
}

type logTrack struct {
	Name        string  `json:"name" jsonschema:"for download"`
	At          float64 `json:"at,omitempty" jsonschema:"seconds into the call it starts"`
	Seconds     float64 `json:"seconds"`
	Transcribed bool    `json:"transcribed,omitempty" jsonschema:"get_transcript has what was said in it"`
}

type logEntry struct {
	ID         int64      `json:"id"`
	Time       string     `json:"time" jsonschema:"when the call started, RFC 3339"`
	Direction  string     `json:"direction" jsonschema:"in or out"`
	Number     string     `json:"number"`
	Name       string     `json:"name,omitempty" jsonschema:"the contact's"`
	Result     string     `json:"result" jsonschema:"in: missed, answered, message, no message; out: answered, cancelled, not answered"`
	Detail     string     `json:"detail,omitempty"`
	Seconds    float64    `json:"seconds" jsonschema:"connected time"`
	User       string     `json:"user,omitempty" jsonschema:"who placed or answered it in the Landline app, or had it placed over MCP"`
	Agent      string     `json:"agent,omitempty" jsonschema:"placed by an assistant over MCP, in this place_call mode"`
	VoiceAI    string     `json:"voice_ai,omitempty" jsonschema:"the voice AI that was on the call, by name"`
	Transcript bool       `json:"transcript,omitempty" jsonschema:"get_transcript has what was said"`
	Outcome    string     `json:"outcome,omitempty" jsonschema:"what the voice AI said came of it"`
	Message    *logTrack  `json:"message,omitempty" jsonschema:"the voicemail message the caller left"`
	Recordings []logTrack `json:"recordings,omitempty" jsonschema:"the call recorded, a part each"`
}

type callLog struct {
	Calls []logEntry `json:"calls" jsonschema:"newest first"`
}

type transcriptArgs struct {
	ID int64 `json:"id" jsonschema:"the call's ID in the call log"`
}

type transcriptReport struct {
	ID         int64                 `json:"id"`
	Number     string                `json:"number"`
	Name       string                `json:"name,omitempty"`
	VoiceAI    string                `json:"voice_ai,omitempty" jsonschema:"the voice AI that was on the call, by name"`
	Task       string                `json:"task,omitempty" jsonschema:"what the voice AI was asked to do"`
	Outcome    string                `json:"outcome,omitempty"`
	Transcript []string              `json:"transcript,omitempty" jsonschema:"what was said while the voice AI was on the call, each turn as speaker: text, where you is the voice AI and them the other side"`
	Message    []string              `json:"message,omitempty" jsonschema:"the voicemail message, transcribed: each turn as them: text"`
	Recordings []recordingTranscript `json:"recordings,omitempty" jsonschema:"the recordings that were transcribed"`
}

type recordingTranscript struct {
	Name       string   `json:"name"`
	Transcript []string `json:"transcript" jsonschema:"each turn as speaker: text, where us is the person on our line and them the other side"`
}

type downloadArgs struct {
	ID   int64  `json:"id" jsonschema:"the call's ID in the call log"`
	Name string `json:"name" jsonschema:"the name of its message or one of its recordings, from get_call_log"`
}

type downloadLink struct {
	URL      string  `json:"url" jsonschema:"fetch it without signing in, e.g. with curl -o, before it expires"`
	Filename string  `json:"filename"`
	Expires  string  `json:"expires" jsonschema:"RFC 3339"`
	Seconds  float64 `json:"seconds"`
	Format   string  `json:"format"`
}

func (m *mcpServer) mountCallLog(s *mcp.Server, mux *http.ServeMux) {
	mcp.AddTool(s, &mcp.Tool{Name: "get_call_log", Description: "Recent calls on the line, newest first: who, when, what happened, " +
		"and what each has kept: a voicemail message, recordings, or the voice AI's transcript. " +
		"Search by name or number, and filter it."},
		signedIn(m.getCallLog))
	mcp.AddTool(s, &mcp.Tool{Name: "get_transcript", Description: "What the voice AI was asked to do on a call in the call log, " +
		"what came of it, and what was said."},
		signedIn(m.getTranscript))
	mcp.AddTool(s, &mcp.Tool{Name: "download", Description: "A link to download a voicemail message or call recording " +
		"from the call log, as a WAV file. The link works for 10 minutes without signing in."},
		signedIn(m.download))
	mux.HandleFunc("GET /download/{id}/{kind}/{name}", download)
}

// signedIn adapts a handler to the SDK, giving it the signed-in person.
func signedIn[A, R any](f func(ctx context.Context, who *auth.TokenInfo, args A) (R, error)) mcp.ToolHandlerFor[A, R] {
	return func(ctx context.Context, req *mcp.CallToolRequest, args A) (*mcp.CallToolResult, R, error) {
		if req.Extra == nil || req.Extra.TokenInfo == nil {
			var none R
			return nil, none, errors.New("not signed in")
		}
		r, err := f(ctx, req.Extra.TokenInfo, args)
		return nil, r, err
	}
}

func (m *mcpServer) getCallLog(_ context.Context, who *auth.TokenInfo, args callLogArgs) (callLog, error) {
	limit := min(args.Limit, 50)
	if limit <= 0 {
		limit = 20
	}
	out := callLog{Calls: []logEntry{}}
	d, err := callDB()
	if err != nil {
		return out, errors.New("the call log is unavailable")
	}
	me, _ := who.Extra["name"].(string)
	tests := map[string]func(c callRecord, name, org string) bool{
		"missed":     func(c callRecord, _, _ string) bool { return c.Result == "missed" },
		"voicemail":  func(c callRecord, _, _ string) bool { return c.Result == "message" },
		"unheard":    func(c callRecord, _, _ string) bool { return c.Unheard },
		"recorded":   func(c callRecord, _, _ string) bool { return len(c.Recordings) > 0 },
		"transcript": func(c callRecord, _, _ string) bool { return c.anyTranscript() },
		"incoming":   func(c callRecord, _, _ string) bool { return c.Direction == "in" },
		"outgoing":   func(c callRecord, _, _ string) bool { return c.Direction == "out" },
		"mine":       func(c callRecord, _, _ string) bool { return me != "" && c.User == me },
		"agent":      func(c callRecord, _, _ string) bool { return c.Agent != "" },
		modeAI:       func(c callRecord, _, _ string) bool { return c.Agent == modeAI },
		modeHandOver: func(c callRecord, _, _ string) bool { return c.Agent == modeHandOver },
		modeScreened: func(c callRecord, _, _ string) bool { return c.Agent == modeScreened },
		"known":      func(_ callRecord, name, _ string) bool { return name != "" },
		"unknown":    func(_ callRecord, name, _ string) bool { return name == "" },
		"corporate":  func(_ callRecord, name, org string) bool { return name != "" && strings.EqualFold(name, org) },
	}
	for _, f := range args.Filters {
		if tests[f] == nil {
			return out, fmt.Errorf("%q isn't a filter: use missed, voicemail, unheard, recorded, transcript, incoming, outgoing, mine, agent, ai, hand_over, screened_hand_over, known, unknown or corporate", f)
		}
	}
	// Filtered, the calls that match may be far apart: read on through the
	// log a page at a time until there are enough.
	before := args.Before
	for len(out.Calls) < limit {
		page := callList(who.UserID, 100, before, 0)
		for _, c := range page {
			name, org := contactCard(d, who.UserID, c.Number)
			if !searchMatches(args.Search, c, name, org) || args.VoiceAI != "" && !strings.EqualFold(c.Voice, args.VoiceAI) || !all(args.Filters, func(f string) bool { return tests[f](c, name, org) }) {
				continue
			}
			e := logEntry{ID: c.ID, Time: c.Time, Direction: c.Direction, Number: c.Number, Name: name,
				Result: c.Result, Detail: c.Detail, Seconds: c.Seconds, User: c.User, Agent: c.Agent, VoiceAI: c.Voice, Transcript: c.anyTranscript(), Outcome: c.Outcome}
			if c.Message != "" {
				e.Message = &logTrack{Name: c.Message, Seconds: c.MessageSeconds, Transcribed: c.MessageTranscribed}
			}
			for _, r := range c.Recordings {
				e.Recordings = append(e.Recordings, logTrack{Name: r.Name, At: r.At, Seconds: r.Seconds, Transcribed: r.Transcribed})
			}
			if out.Calls = append(out.Calls, e); len(out.Calls) == limit {
				break
			}
		}
		if len(page) < 100 {
			break
		}
		before = page[len(page)-1].ID
	}
	return out, nil
}

func all(list []string, ok func(string) bool) bool {
	for _, s := range list {
		if !ok(s) {
			return false
		}
	}
	return true
}

// searchMatches says whether a call matches a search, as Recents' does: its
// digits are part of the number, or each word starts a word of the
// contact's name, their company or who took the call.
func searchMatches(q string, c callRecord, name, org string) bool {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return true
	}
	if digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, q); len(digits) >= 3 && (strings.Contains(c.Number, digits) || strings.Contains(numberKey(c.Number), digits) || strings.Contains(dialNumber(c.Number), dialNumber(q))) {
		return true
	}
	var words []string
	for _, s := range []string{name, org, c.User} {
		words = append(words, strings.Fields(strings.ToLower(s))...)
	}
	for _, w := range strings.Fields(q) {
		if !slices.ContainsFunc(words, func(x string) bool { return strings.HasPrefix(x, w) }) {
			return false
		}
	}
	return true
}

// loggedCall is the call with id in the call log, as sub sees it.
func loggedCall(sub string, id int64) (callRecord, error) {
	if list := callList(sub, 1, id+1, id-1); len(list) == 1 {
		return list[0], nil
	}
	return callRecord{}, errors.New("no call with that ID in the call log")
}

func (m *mcpServer) getTranscript(_ context.Context, who *auth.TokenInfo, args transcriptArgs) (transcriptReport, error) {
	c, err := loggedCall(who.UserID, args.ID)
	if err != nil {
		return transcriptReport{}, err
	}
	if !c.anyTranscript() {
		return transcriptReport{}, errors.New("there's no transcript of that call: calls placed in ai mode have one, and recordings and voicemail messages do once they're transcribed in the Landline app")
	}
	r := transcriptReport{ID: c.ID, Number: c.Number, VoiceAI: c.Voice}
	if d, err := callDB(); err == nil {
		r.Name = contactName(d, who.UserID, c.Number)
	}
	turns := func(lines []line) []string {
		out := []string{}
		for _, l := range lines {
			out = append(out, l.Speaker+": "+l.Text)
		}
		return out
	}
	if t, ok := readTranscript(c.ID); ok {
		r.Task, r.Outcome, r.Transcript = t.Task, t.Outcome, turns(t.Lines)
	}
	if lines, ok := trackTranscript("message", c.Message); ok && c.MessageTranscribed {
		r.Message = turns(lines)
	}
	for _, rec := range c.Recordings {
		if lines, ok := trackTranscript("recording", rec.Name); ok && rec.Transcribed {
			r.Recordings = append(r.Recordings, recordingTranscript{Name: rec.Name, Transcript: turns(lines)})
		}
	}
	return r, nil
}

func (m *mcpServer) download(_ context.Context, who *auth.TokenInfo, args downloadArgs) (downloadLink, error) {
	c, err := loggedCall(who.UserID, args.ID)
	if err != nil {
		return downloadLink{}, err
	}
	kind, seconds := "", 0.0
	if c.Message != "" && c.Message == args.Name {
		kind, seconds = "message", c.MessageSeconds
	}
	for _, r := range c.Recordings {
		if r.Name == args.Name {
			kind, seconds = "recording", r.Seconds
		}
	}
	if kind == "" {
		return downloadLink{}, errors.New("that call has no message or recording by that name")
	}
	exp := time.Now().Add(linkLife)
	return downloadLink{URL: m.base + downloadPath(c.ID, kind, args.Name, exp), Filename: args.Name,
		Expires: exp.UTC().Format(time.RFC3339), Seconds: seconds, Format: "WAV, 16-bit PCM, 8 kHz mono"}, nil
}
