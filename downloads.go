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
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The call log over MCP: the calls, Gemini's transcripts, and links to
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
	Limit  int   `json:"limit,omitempty" jsonschema:"how many calls, at most 50 (20 if not given)"`
	Before int64 `json:"before,omitempty" jsonschema:"only calls older than this ID, for the next page"`
}

type logTrack struct {
	Name    string  `json:"name" jsonschema:"for download"`
	At      float64 `json:"at,omitempty" jsonschema:"seconds into the call it starts"`
	Seconds float64 `json:"seconds"`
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
	Gemini     bool       `json:"gemini,omitempty" jsonschema:"the voice AI was on the call: get_transcript has what was said"`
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
	ID         int64    `json:"id"`
	Number     string   `json:"number"`
	Name       string   `json:"name,omitempty"`
	Task       string   `json:"task,omitempty" jsonschema:"what the voice AI was asked to do"`
	Outcome    string   `json:"outcome,omitempty"`
	Transcript []string `json:"transcript" jsonschema:"what was said, each turn as speaker: text, where you is the voice AI and them the other side"`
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
		"and what each has kept: a voicemail message, recordings, or the voice AI's transcript."},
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
	limit := args.Limit
	if limit <= 0 {
		limit = 20
	}
	out := callLog{Calls: []logEntry{}}
	d, err := callDB()
	if err != nil {
		return out, errors.New("the call log is unavailable")
	}
	for _, c := range callList(who.UserID, min(limit, 50), args.Before, 0) {
		e := logEntry{ID: c.ID, Time: c.Time, Direction: c.Direction, Number: c.Number, Name: contactName(d, who.UserID, c.Number),
			Result: c.Result, Detail: c.Detail, Seconds: c.Seconds, User: c.User, Gemini: c.Gemini, Outcome: c.Outcome}
		if c.Message != "" {
			e.Message = &logTrack{Name: c.Message, Seconds: c.MessageSeconds}
		}
		for _, r := range c.Recordings {
			e.Recordings = append(e.Recordings, logTrack{Name: r.Name, At: r.At, Seconds: r.Seconds})
		}
		out.Calls = append(out.Calls, e)
	}
	return out, nil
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
	t, ok := readTranscript(c.ID)
	if !ok {
		return transcriptReport{}, errors.New("the voice AI wasn't on that call, so there's no transcript")
	}
	r := transcriptReport{ID: c.ID, Number: c.Number, Task: t.Task, Outcome: t.Outcome, Transcript: []string{}}
	if d, err := callDB(); err == nil {
		r.Name = contactName(d, who.UserID, c.Number)
	}
	for _, l := range t.Lines {
		r.Transcript = append(r.Transcript, l.Speaker+": "+l.Text)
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
