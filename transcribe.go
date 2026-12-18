package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Transcripts of a call's recordings and voicemail messages, made by Gemini
// when someone asks for one, and kept with the audio they're of. Lines are
// said by us (the person on our line) or them (the other side).

// transcriberName is what transcribes, as people see it named.
const transcriberName = geminiName

// geminiAPI is the Gemini API's base; tests point it elsewhere.
var geminiAPI = "https://generativelanguage.googleapis.com/v1beta"

// maxTranscribeBytes keeps a request under Gemini's 20 MB limit for audio
// sent inline: about 15 minutes of call audio once it's base64.
const maxTranscribeBytes = 14 << 20

// maxTranscribeSeconds is how long a recording can be to fit: its audio is
// sent as 16-bit PCM at 8 kHz.
const maxTranscribeSeconds = (maxTranscribeBytes - 44) / 16000

// errTooLong is a recording too long to send for transcription.
var errTooLong = errors.New("it's too long to transcribe")

// errGone is audio deleted since it was listed.
var errGone = errors.New("the audio is gone")

func initTrackTranscripts(d *sql.DB) error {
	_, err := d.Exec(`CREATE TABLE IF NOT EXISTS track_transcripts (
		kind  TEXT NOT NULL,
		name  TEXT NOT NULL,
		lines TEXT NOT NULL DEFAULT '[]',
		PRIMARY KEY (kind, name)
	)`)
	return err
}

// trackTranscript is the saved transcript of a recording or a message, by
// kind and file name; ok is false if there's none.
func trackTranscript(kind, name string) (lines []line, ok bool) {
	d, err := callDB()
	if err != nil {
		log.Printf("transcript: %v", err)
		return nil, false
	}
	var raw string
	if err := d.QueryRow(`SELECT lines FROM track_transcripts WHERE kind = ? AND name = ?`, kind, name).Scan(&raw); err != nil {
		if err != sql.ErrNoRows {
			log.Printf("transcript: %v", err)
		}
		return nil, false
	}
	if json.Unmarshal([]byte(raw), &lines) != nil || lines == nil {
		lines = []line{}
	}
	return lines, true
}

func saveTrackTranscript(kind, name string, lines []line) {
	d, err := callDB()
	if err != nil {
		log.Printf("transcript: %v", err)
		return
	}
	raw, _ := json.Marshal(lines)
	if _, err := d.Exec(`INSERT OR REPLACE INTO track_transcripts (kind, name, lines) VALUES (?, ?, ?)`, kind, name, string(raw)); err != nil {
		log.Printf("transcript: %v", err)
	}
}

// forgetTrackTranscript drops the transcript of audio that's been deleted.
func forgetTrackTranscript(kind, name string) {
	if d, err := callDB(); err == nil {
		if _, err := d.Exec(`DELETE FROM track_transcripts WHERE kind = ? AND name = ?`, kind, name); err != nil {
			log.Printf("transcript: %v", err)
		}
	}
}

// markTranscribed marks the messages and recordings in list that have a
// transcript.
func markTranscribed(d *sql.DB, list []callRecord) {
	rows, err := d.Query(`SELECT kind, name FROM track_transcripts`)
	if err != nil {
		log.Printf("transcript: %v", err)
		return
	}
	done := map[string]bool{}
	for rows.Next() {
		var kind, name string
		if rows.Scan(&kind, &name) == nil {
			done[kind+"/"+name] = true
		}
	}
	rows.Close()
	for i := range list {
		c := &list[i]
		c.MessageTranscribed = c.Message != "" && done["message/"+c.Message]
		for j := range c.Recordings {
			c.Recordings[j].Transcribed = done["recording/"+c.Recordings[j].Name]
		}
	}
}

// anyTranscript says whether the call has a transcript of any kind: the
// voice AI's, or of its message or a recording.
func (c callRecord) anyTranscript() bool {
	if c.Transcript || c.MessageTranscribed {
		return true
	}
	for _, r := range c.Recordings {
		if r.Transcribed {
			return true
		}
	}
	return false
}

// transcribing holds the transcriptions under way, so asking twice for the
// same one waits for it rather than sending the audio again.
var transcribing = struct {
	sync.Mutex
	m map[string]chan struct{}
}{m: map[string]chan struct{}{}}

// transcribeTrack gives the transcript of a recording or message of the
// call c, for the person signed in as sub, making and saving it first if there's none yet.
func transcribeTrack(ctx context.Context, sub string, c callRecord, kind, name string) ([]line, error) {
	key := kind + "/" + name
	for {
		if lines, ok := trackTranscript(kind, name); ok {
			return lines, nil
		}
		transcribing.Lock()
		wait, busy := transcribing.m[key]
		if !busy {
			wait = make(chan struct{})
			transcribing.m[key] = wait
		}
		transcribing.Unlock()
		if !busy {
			break
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if _, ok := trackTranscript(kind, name); !ok {
			return nil, errors.New("transcribing it failed")
		}
	}
	defer func() {
		transcribing.Lock()
		close(transcribing.m[key])
		delete(transcribing.m, key)
		transcribing.Unlock()
	}()
	dir := recordingsDir
	if kind == "message" {
		dir = messagesDir
	}
	path := filepath.Join(dir, name)
	audio, err := readAlawWAV(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errGone
	}
	if err != nil {
		return nil, err
	}
	// It carries on if the person asking goes away, so the transcript is
	// there when they come back.
	lines, err := transcribe(context.WithoutCancel(ctx), pcmWAV(audio), transcribePrompt(sub, c, kind))
	if err != nil {
		return nil, err
	}
	if kind == "message" { // everything in it is the caller's
		for i := range lines {
			lines[i].Speaker = "them"
		}
	}
	if _, err := os.Stat(path); err != nil { // deleted meanwhile
		return nil, errGone
	}
	saveTrackTranscript(kind, name, lines)
	log.Printf("transcribed %s %s: %d lines", kind, name, len(lines))
	return lines, nil
}

// transcribePrompt tells Gemini whose call it's hearing.
func transcribePrompt(sub string, c callRecord, kind string) string {
	them := "the other person"
	if d, err := callDB(); err == nil {
		if name, _ := contactCard(d, sub, c.Number); name != "" {
			them = name
		}
	}
	var b strings.Builder
	if kind == "message" {
		fmt.Fprintf(&b, "This is a voicemail message %s left on a phone line. Everything in it is said by them.\n", them)
	} else {
		us := cmp.Or(c.User, "the person on our line")
		if c.Direction == "in" {
			fmt.Fprintf(&b, "This is a recording of a phone call %s made to our line, answered by %s.\n", them, us)
		} else {
			fmt.Fprintf(&b, "This is a recording of a phone call %s made from our line to %s.\n", us, them)
		}
		b.WriteString("Lines said by " + us + " are said by us; lines said by " + them + " are said by them.\n")
	}
	b.WriteString(`Transcribe what is said, turn by turn, in order. Write each turn in the language and script it was spoken in: Urdu in Urdu script, English in English, and a turn that mixes them as it was said. Don't translate, summarise or correct it. Leave out ringing, hold music, recorded announcements nobody answers and silence. If nobody speaks, give an empty list.`)
	return b.String()
}

// transcribe sends wav to Gemini and gives back what was said.
func transcribe(ctx context.Context, wav []byte, prompt string) ([]line, error) {
	if geminiKey == "" {
		return nil, errors.New("transcription isn't set up")
	}
	if len(wav) > maxTranscribeBytes {
		return nil, errTooLong
	}
	body, _ := json.Marshal(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"inline_data": map[string]string{"mime_type": "audio/wav", "data": base64.StdEncoding.EncodeToString(wav)}},
			map[string]string{"text": prompt},
		}}},
		"generationConfig": map[string]any{
			"responseMimeType": "application/json",
			"responseSchema": map[string]any{
				"type": "ARRAY",
				"items": map[string]any{
					"type": "OBJECT",
					"properties": map[string]any{
						"speaker": map[string]any{"type": "STRING", "enum": []string{"us", "them"}},
						"text":    map[string]any{"type": "STRING"},
					},
					"required": []string{"speaker", "text"},
				},
			},
		},
	})
	raw, err := generate(ctx, body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Candidates) == 0 {
		log.Printf("transcribe: unexpected answer: %.300s", raw)
		return nil, errors.New("Gemini gave no transcript")
	}
	var text strings.Builder
	for _, p := range out.Candidates[0].Content.Parts {
		text.WriteString(p.Text)
	}
	var lines []line
	if err := json.Unmarshal([]byte(text.String()), &lines); err != nil {
		log.Printf("transcribe: %s, not a transcript: %.300s", out.Candidates[0].FinishReason, text.String())
		return nil, errors.New("Gemini gave no transcript")
	}
	kept := []line{}
	for _, l := range lines {
		if l.Text = strings.TrimSpace(l.Text); l.Text == "" {
			continue
		}
		if l.Speaker != "us" {
			l.Speaker = "them"
		}
		kept = append(kept, l)
	}
	return kept, nil
}

// transcribeTries is how often a transcription is asked for while Gemini
// says it's busy, and transcribeWait how long it waits before the second try;
// each try after waits twice as long as the one before.
var (
	transcribeTries = 3
	transcribeWait  = 30 * time.Second
)

// transcribeTimeout is how long one try may take: a few minutes of audio
// can take two or more when Gemini is under load.
const transcribeTimeout = 5 * time.Minute

// errBusy is Gemini turning a transcription away for now: too busy, or over
// the key's rate limits.
var errBusy = errors.New("Gemini is busy")

// generate posts a generateContent request, trying again while Gemini is
// busy, and gives back the answer.
func generate(ctx context.Context, body []byte) ([]byte, error) {
	for try := 1; ; try++ {
		raw, status, err := postGemini(ctx, body)
		if err != nil {
			return nil, fmt.Errorf("can't reach Gemini: %w", err)
		}
		if status == http.StatusOK {
			return raw, nil
		}
		log.Printf("transcribe: Gemini said %d (try %d): %.300s", status, try, raw)
		busy := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
		if !busy {
			return nil, fmt.Errorf("Gemini couldn't transcribe it (%d)", status)
		}
		if try == transcribeTries {
			return nil, errBusy
		}
		select {
		case <-time.After(transcribeWait << (try - 1)):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func postGemini(ctx context.Context, body []byte) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, transcribeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", geminiAPI+"/models/"+transcribeModel+":generateContent", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", geminiKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	return raw, res.StatusCode, err
}
