package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestG711(t *testing.T) {
	if linearToAlaw(0) != 0xD5 || linearToUlaw(0) != 0xFF {
		t.Fatalf("silence: alaw %#x ulaw %#x", linearToAlaw(0), linearToUlaw(0))
	}
	for _, v := range []int16{-32000, -1000, -10, 0, 10, 1000, 32000} {
		a := alawToLinear(linearToAlaw(v))
		u := ulawToLinear(linearToUlaw(v))
		tol := int(v)/16 + 16
		if tol < 0 {
			tol = -tol
		}
		if d := int(a) - int(v); d > tol || d < -tol {
			t.Errorf("alaw %d -> %d", v, a)
		}
		if d := int(u) - int(v); d > tol || d < -tol {
			t.Errorf("ulaw %d -> %d", v, u)
		}
	}
	for i := range 256 {
		orig := int(alawToLinear(byte(i)))
		back := int(alawToLinear(ulawToAlawTable[alawToUlawTable[i]]))
		if d, tol := abs(back-orig), abs(orig)/16+16; d > tol {
			t.Errorf("A->u->A drifted for %#x: %d -> %d", i, orig, back)
		}
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func TestSDPTelephoneEvent(t *testing.T) {
	o := parseSDP("v=0\r\nc=IN IP4 1.2.3.4\r\nm=audio 5000 RTP/AVP 8 0 101\r\n" +
		"a=rtpmap:8 PCMA/8000\r\na=rtpmap:101 telephone-event/8000\r\n")
	if o == nil || dtmfPT(o) != 101 {
		t.Fatalf("dtmf pt: %+v", o)
	}
	sdp := buildSDP("1", 8, 101)
	for _, want := range []string{"m=audio 4000 RTP/AVP 8 101\r\n", "a=rtpmap:101 telephone-event/8000\r\n"} {
		if !bytes.Contains([]byte(sdp), []byte(want)) {
			t.Errorf("answer missing %q:\n%s", want, sdp)
		}
	}
	if got := buildSDP("1", 8, -1); bytes.Contains([]byte(got), []byte("telephone-event")) {
		t.Error("telephone-event offered without being asked for")
	}
}

func TestKeys(t *testing.T) {
	if eventKey(5) != '5' || eventKey(10) != '*' || eventKey(11) != '#' || eventKey(16) != 0 {
		t.Fatal("eventKey")
	}
	if infoKey("Signal=7\r\nDuration=160\r\n") != '7' || infoKey("#") != '#' || infoKey("hello") != 0 {
		t.Fatal("infoKey")
	}
}

func setupDirs(t *testing.T) {
	dir := t.TempDir()
	promptsDir = filepath.Join(dir, "prompts")
	messagesDir = filepath.Join(dir, "messages")
	pinPath = filepath.Join(dir, "pin")
	t.Setenv("VOICEMAIL_PIN", "")
	if err := os.MkdirAll(promptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"greeting", "saved", "pin", "wrong-pin", "no-messages", "end"} {
		if err := os.WriteFile(filepath.Join(promptsDir, p+".alaw"), bytes.Repeat([]byte{0xD5}, 320), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func drain(v *Voicemail) (out []byte) {
	for len(v.playlist) > 0 {
		out = append(out, v.next()...)
	}
	return out
}

func TestRecordUntilKey(t *testing.T) {
	setupDirs(t)
	v := newVoicemail("sip:+923000000123@ims.example.net")
	drain(v)
	v.next()
	if v.state != stRecording {
		t.Fatalf("state %d after greeting", v.state)
	}
	speech := bytes.Repeat([]byte{0x12}, 16000) // 2 s
	v.audio(speech)
	v.key('5')
	if v.state != stDone {
		t.Fatal("key didn't end recording")
	}
	drain(v)
	if !v.Finished() {
		t.Fatal("not finished after saved prompt")
	}
	files := listMessages()
	if len(files) != 1 || filepath.Base(files[0])[16:] != "+923000000123.wav" {
		t.Fatalf("files %v", files)
	}
	audio, err := readAlawWAV(files[0])
	if err != nil || !bytes.Equal(audio, speech) {
		t.Fatalf("round trip: %v, %d bytes", err, len(audio))
	}
}

func TestHangupWhileRecordingSaves(t *testing.T) {
	setupDirs(t)
	v := newVoicemail("sip:anonymous@anonymous.invalid")
	drain(v)
	v.next()
	v.audio(bytes.Repeat([]byte{0x12}, 9000))
	v.close()
	if len(listMessages()) != 1 {
		t.Fatal("message not saved on hangup")
	}
}

func TestShortRecordingDropped(t *testing.T) {
	setupDirs(t)
	v := newVoicemail("x")
	drain(v)
	v.next()
	v.audio(bytes.Repeat([]byte{0x12}, 100))
	v.key('#')
	if len(listMessages()) != 0 {
		t.Fatal("too-short message saved")
	}
}

func TestPIN(t *testing.T) {
	setupDirs(t)
	if err := os.WriteFile(pinPath, []byte("4321\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Leave one message first.
	v := newVoicemail("x")
	drain(v)
	v.next()
	msg := bytes.Repeat([]byte{0x33}, 8000)
	v.audio(msg)
	v.key('1')

	// Wrong PIN.
	v = newVoicemail("x")
	v.key('*')
	if v.state != stPIN {
		t.Fatal("* didn't ask for PIN")
	}
	for _, k := range "1111#" {
		v.key(byte(k))
	}
	if out := drain(v); bytes.Contains(out, msg) || !v.Finished() {
		t.Fatal("wrong PIN played messages")
	}

	// Right PIN plays the message.
	v = newVoicemail("x")
	v.key('*')
	for _, k := range "4321#" {
		v.key(byte(k))
	}
	if out := drain(v); !bytes.Contains(out, msg) || !v.Finished() {
		t.Fatal("right PIN didn't play the message")
	}
}

func TestStarIgnoredWithoutPIN(t *testing.T) {
	setupDirs(t)
	v := newVoicemail("x")
	v.key('*')
	if v.state != stGreeting {
		t.Fatal("* acted without a PIN set")
	}
}
