package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Voicemail call flow, all audio in A-law:
//
//   - The caller hears the greeting and a beep, then everything they say is
//     recorded until they press any key, hang up, or reach maxRecording.
//     The recording is saved as a WAV file in messagesDir.
//   - Pressing * during the greeting asks for the PIN (digits, then #). The
//     right PIN plays every saved message; a wrong one says so and ends.
//
// Prompts are raw A-law files in promptsDir, read on every call so they can
// be replaced while running. A missing prompt is skipped.

const (
	chunkSize = 160 // 20 ms at 8 kHz
)

const (
	stGreeting = iota
	stRecording
	stPIN
	stDone
)

type Voicemail struct {
	caller      string
	state       int
	playlist    [][]byte
	rec         []byte
	recStart    time.Time
	pin         []byte
	pinDeadline time.Time
}

func newVoicemail(caller string) *Voicemail {
	v := &Voicemail{caller: caller, state: stGreeting}
	v.play(loadPrompt("greeting"), beep())
	return v
}

func (v *Voicemail) play(clips ...[]byte) {
	for _, clip := range clips {
		for i := 0; i < len(clip); i += chunkSize {
			v.playlist = append(v.playlist, clip[i:min(i+chunkSize, len(clip))])
		}
	}
}

// next returns the next 20 ms of audio to send, or nil for silence, and
// advances the flow on timeouts and when prompts finish.
func (v *Voicemail) next() []byte {
	var chunk []byte
	if len(v.playlist) > 0 {
		chunk, v.playlist = v.playlist[0], v.playlist[1:]
	}
	switch v.state {
	case stGreeting:
		if len(v.playlist) == 0 {
			v.state = stRecording
			v.recStart = time.Now()
			log.Print("recording")
		}
	case stRecording:
		if time.Since(v.recStart) >= maxRecording {
			log.Print("recording reached the time limit")
			v.finishRecording()
		}
	case stPIN:
		if time.Now().After(v.pinDeadline) {
			v.checkPIN()
		}
	}
	return chunk
}

func (v *Voicemail) audio(p []byte) {
	if v.state == stRecording {
		v.rec = append(v.rec, p...)
	}
}

func (v *Voicemail) key(k byte) {
	switch v.state {
	case stGreeting:
		if k != '*' {
			return
		}
		if len(readPIN()) == 0 {
			log.Print("* pressed but no PIN is set, ignoring")
			return
		}
		v.state = stPIN
		v.playlist = nil
		v.pin = nil
		v.pinDeadline = time.Now().Add(pinTimeout)
		v.play(loadPrompt("pin"))
	case stRecording:
		v.finishRecording()
	case stPIN:
		if k == '#' {
			v.checkPIN()
			return
		}
		if len(v.pin) < 32 {
			v.pin = append(v.pin, k)
		}
		v.pinDeadline = time.Now().Add(pinTimeout)
	}
}

func (v *Voicemail) finishRecording() {
	v.save()
	v.state = stDone
	v.play(loadPrompt("saved"))
}

func (v *Voicemail) checkPIN() {
	v.state = stDone
	v.playlist = nil
	want := readPIN()
	if len(want) == 0 || subtle.ConstantTimeCompare(v.pin, want) != 1 {
		log.Print("wrong PIN entered")
		v.play(loadPrompt("wrong-pin"))
		return
	}
	files := listMessages()
	log.Printf("PIN accepted, playing %d message(s)", len(files))
	if len(files) == 0 {
		v.play(loadPrompt("no-messages"))
		return
	}
	for _, f := range files {
		audio, err := readAlawWAV(f)
		if err != nil {
			log.Printf("skipping %s: %v", f, err)
			continue
		}
		v.play(beep(), audio)
	}
	v.play(beep(), loadPrompt("end"))
}

// close is called when the call ends, so a caller who hangs up while
// recording still leaves a message.
func (v *Voicemail) close() {
	if v.state == stRecording {
		v.save()
	}
	v.state = stDone
	v.playlist = nil
}

// Finished reports that the flow is over and its last prompt has played.
func (v *Voicemail) Finished() bool { return v.state == stDone && len(v.playlist) == 0 }

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9+._-]+`)

func (v *Voicemail) save() {
	if len(v.rec) < int(minRecording.Seconds())*8000 {
		log.Printf("recording too short (%d bytes), not saved", len(v.rec))
		v.rec = nil
		return
	}
	caller := strings.TrimPrefix(strings.TrimPrefix(v.caller, "sip:"), "tel:")
	caller, _, _ = strings.Cut(caller, "@")
	name := fmt.Sprintf("%s-%s.wav", time.Now().Format("20060102-150405"), unsafeChars.ReplaceAllString(caller, "_"))
	path := filepath.Join(messagesDir, name)
	if err := os.MkdirAll(messagesDir, 0o755); err != nil {
		log.Printf("can't save message: %v", err)
		return
	}
	if err := os.WriteFile(path, alawWAV(v.rec), 0o644); err != nil {
		log.Printf("can't save message: %v", err)
		return
	}
	log.Printf("message saved: %s (%.1fs)", path, float64(len(v.rec))/8000)
	v.rec = nil
}

func readPIN() []byte {
	if p := os.Getenv("VOICEMAIL_PIN"); p != "" {
		return []byte(p)
	}
	data, err := os.ReadFile(pinPath)
	if err != nil {
		return nil
	}
	return bytes.TrimSpace(data)
}

func loadPrompt(name string) []byte {
	data, err := os.ReadFile(filepath.Join(promptsDir, name+".alaw"))
	if err != nil {
		log.Printf("prompt %q missing, skipping it", name)
		return nil
	}
	return data
}

// beep is a 400 ms 1 kHz tone with a short silence after it.
func beep() []byte {
	const tone, gap = 3200, 800
	out := make([]byte, tone+gap)
	for i := range out {
		var s float64
		if i < tone {
			s = 8000 * math.Sin(2*math.Pi*1000*float64(i)/8000)
		}
		out[i] = linearToAlaw(int16(s))
	}
	return out
}

func listMessages() []string {
	files, _ := filepath.Glob(filepath.Join(messagesDir, "*.wav"))
	sort.Strings(files) // names start with the timestamp: oldest first
	return files
}

// alawWAV wraps raw A-law audio in a WAV container (format 6, 8 kHz mono).
func alawWAV(audio []byte) []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	w := func(v any) { _ = binary.Write(&b, le, v) }
	b.WriteString("RIFF")
	w(uint32(4 + 8 + 18 + 8 + 4 + 8 + len(audio)))
	b.WriteString("WAVEfmt ")
	w(uint32(18))
	w(uint16(6))    // A-law
	w(uint16(1))    // mono
	w(uint32(8000)) // sample rate
	w(uint32(8000)) // byte rate
	w(uint16(1))    // block align
	w(uint16(8))    // bits per sample
	w(uint16(0))    // no extra format bytes
	b.WriteString("fact")
	w(uint32(4))
	w(uint32(len(audio)))
	b.WriteString("data")
	w(uint32(len(audio)))
	b.Write(audio)
	return b.Bytes()
}

// readAlawWAV returns the audio of an A-law WAV file.
func readAlawWAV(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, errors.New("not a WAV file")
	}
	isAlaw := false
	for pos := 12; pos+8 <= len(data); {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4:]))
		body := data[pos+8 : min(pos+8+size, len(data))]
		switch id {
		case "fmt ":
			isAlaw = len(body) >= 2 && binary.LittleEndian.Uint16(body) == 6
		case "data":
			if !isAlaw {
				return nil, errors.New("not A-law")
			}
			return body, nil
		}
		pos += 8 + size + size%2
	}
	return nil, errors.New("no audio data")
}
