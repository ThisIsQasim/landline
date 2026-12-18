package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Calls that Gemini Live is on. aiCall is the call's Flow while Gemini has
// it: audio from the other party goes to a Gemini Live session, and what
// Gemini says is queued to be sent back. Screening, Gemini only listens, to
// tell whether a person answered, and is never heard.

const geminiEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

// geminiName is Gemini as people see it named: the voice AI, what
// transcribes, and its models' heading in Preferences.
const geminiName = "Gemini"

// voiceName is what the voice AI goes by on pages and in the call log. Each
// transcript keeps the name it was made with.
const voiceName = geminiName

var (
	geminiURL = geminiEndpoint

	wrapUpFor = 5 * time.Second  // for the outcome, after the other side hangs up
	quietFor  = 4 * time.Second  // after answering, before Gemini speaks first
	screenFor = 10 * time.Second // after answering, before screening hands the call over undecided
)

const aiInstructions = `You are on a live phone call that you placed on someone's behalf. Your task on this call:

%s

Speak %s. Be brief and natural, as on any phone call, and get to the point: don't introduce yourself or explain what you are unless you're asked, and if you're asked whether you're an AI, say yes. Don't invent facts, and don't agree to anything the task doesn't cover: say you'll have to check instead.

Phone audio is poor, so if what you heard doesn't fit the conversation, ask them to repeat it or check what they meant rather than guessing.

If you reach an automated menu, use press_keys. When the task is done, or clearly can't be, say goodbye and then call hang_up with what came of the call. Do the same if you reach voicemail, after leaving a short message if the task calls for one.`

const screenInstructions = `You are listening to a phone call placed on someone's behalf, to find out whether a real person has answered, so that the call can be handed to them. Nobody on the call can hear you: never speak, only use your tools.

%s

As soon as a real person is talking live on the line, call person_on_line, even if all they said was hello. If you reach an automated menu, use press_keys to get through it, following the directions if there are any, and keep listening. If you reach voicemail, an answering machine, or a recording that won't lead to a person, call hang_up with what you reached.`

var (
	pressKeysTool = map[string]any{
		"name":        "press_keys",
		"description": "Press keys on the phone's keypad, for automated menus.",
		"parameters": map[string]any{"type": "OBJECT", "required": []string{"keys"}, "properties": map[string]any{
			"keys": map[string]any{"type": "STRING", "description": "The keys in order: 0-9, * and #."},
		}},
	}
	hangUpTool = map[string]any{
		"name":        "hang_up",
		"description": "End the call, after saying goodbye.",
		"parameters": map[string]any{"type": "OBJECT", "required": []string{"outcome"}, "properties": map[string]any{
			"outcome": map[string]any{"type": "STRING", "description": "What came of the call, with any details the caller needs, such as times, prices or names."},
		}},
	}
	screenHangUpTool = map[string]any{
		"name":        "hang_up",
		"description": "End the call: no person is going to answer it.",
		"parameters": map[string]any{"type": "OBJECT", "required": []string{"outcome"}, "properties": map[string]any{
			"outcome": map[string]any{"type": "STRING", "description": "What answered instead of a person, such as voicemail, and anything it said that the caller needs."},
		}},
	}
	personTool = map[string]any{
		"name":        "person_on_line",
		"description": "A real person is talking live on the line: hand the call over.",
	}
)

// aiTools are the functions Gemini can call: to carry out a task, or to screen.
func aiTools(screen bool) []any {
	decls := []any{pressKeysTool, hangUpTool}
	if screen {
		decls = []any{pressKeysTool, personTool, screenHangUpTool}
	}
	return []any{map[string]any{"functionDeclarations": decls}}
}

// line is a transcript entry: who spoke, and what they said.
type line struct {
	Speaker string `json:"speaker"` // you (the voice AI), them
	Text    string `json:"text"`
}

type aiCall struct {
	name     string           // what the voice AI goes by: voiceName
	screen   bool             // only listening, to hand the call over once a person answers
	onPerson func(why string) // screening: hand the call over
	maxFor   time.Duration
	phone    *Phone
	call     *Call // only touched on the phone's loop
	ws       *websocket.Conn
	ctx      context.Context
	stop     context.CancelFunc
	toGemini chan []byte // A-law from the other party
	done     chan struct{}
	endOnce  sync.Once

	mu         sync.Mutex
	state      string // calling, ringing, connected, ended
	outcome    string
	connected  time.Time
	out        []byte // A-law waiting to be sent
	down       downsampler
	lastSpoke  time.Time     // when Gemini last sent audio
	hangingUp  time.Time     // when Gemini called hang_up
	pressed    time.Time     // when Gemini last pressed keys: screening, it's getting through a menu
	decided    bool          // screening: Gemini said whether a person answered, or it was decided for it
	released   bool          // the call went to the user: the session is over, the call isn't
	broken     bool          // the Gemini session failed
	why        string        // why we ended the call, when Gemini didn't
	reported   chan struct{} // closed once hang_up has been called
	transcript []line
}

// newAICall opens a Gemini Live session set up for the task: carrying it
// out, or with screen, finding out whether a person answers, the task only
// directions for getting through menus.
func newAICall(task, language string, screen bool) (*aiCall, error) {
	a := &aiCall{name: voiceName, screen: screen, state: "calling", maxFor: aiMaxCall,
		toGemini: make(chan []byte, 100), done: make(chan struct{}), reported: make(chan struct{})}
	a.ctx, a.stop = context.WithCancel(context.Background())
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, geminiURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"X-Goog-Api-Key": {geminiKey}},
	})
	if err != nil {
		a.stop()
		return nil, fmt.Errorf("can't reach Gemini: %w", err)
	}
	ws.SetReadLimit(16 << 20)
	a.ws = ws
	if language == "" {
		language = "the language the other person speaks, starting in English"
	}
	instructions := fmt.Sprintf(aiInstructions, task, language)
	if screen {
		directions := "There are no directions for getting through menus."
		if strings.TrimSpace(task) != "" {
			directions = "Directions for getting through menus:\n\n" + task
		}
		instructions = fmt.Sprintf(screenInstructions, directions)
	}
	err = a.send(ctx, map[string]any{"setup": map[string]any{
		"model":                    "models/" + geminiModel,
		"generationConfig":         map[string]any{"responseModalities": []string{"AUDIO"}},
		"systemInstruction":        map[string]any{"parts": []any{map[string]string{"text": instructions}}},
		"tools":                    aiTools(screen),
		"inputAudioTranscription":  map[string]any{},
		"outputAudioTranscription": map[string]any{},
	}})
	var m geminiMessage
	if err == nil {
		m, err = a.receive(ctx)
	}
	if err == nil && m.SetupComplete == nil {
		err = errors.New("no setupComplete")
	}
	if err != nil {
		a.close()
		ws.CloseNow()
		return nil, fmt.Errorf("can't start a Gemini session: %w", err)
	}
	return a, nil
}

// run moves audio and events between the call and Gemini until the session
// ends.
func (a *aiCall) run() {
	go a.sendLoop()
	go a.watch()
	for {
		m, err := a.receive(a.ctx)
		if err != nil {
			if a.ctx.Err() == nil {
				log.Printf("AI call: Gemini session lost: %v", err)
				a.mu.Lock()
				a.broken, a.why = true, "the Gemini session was lost"
				ringing := a.connected.IsZero()
				a.mu.Unlock()
				switch {
				case ringing: // don't ring someone only to say nothing
					a.hangup()
				case a.screen: // someone answered: better they reach the user than nobody
					a.handOver("screening stopped working")
				}
			}
			return
		}
		a.handle(m)
	}
}

type geminiMessage struct {
	SetupComplete *struct{} `json:"setupComplete"`
	ServerContent *struct {
		ModelTurn struct {
			Parts []struct {
				InlineData struct {
					Data string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"modelTurn"`
		Interrupted         bool `json:"interrupted"`
		InputTranscription  *struct{ Text string }
		OutputTranscription *struct{ Text string }
	} `json:"serverContent"`
	ToolCall *struct {
		FunctionCalls []struct {
			ID   string         `json:"id"`
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
}

func (a *aiCall) send(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return a.ws.Write(ctx, websocket.MessageText, b)
}

func (a *aiCall) receive(ctx context.Context) (m geminiMessage, err error) {
	_, b, err := a.ws.Read(ctx)
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

func (a *aiCall) handle(m geminiMessage) {
	if c := m.ServerContent; c != nil {
		a.mu.Lock()
		if c.Interrupted { // the other party spoke over us
			a.out = nil
		}
		// Screening, nothing Gemini says goes down the line.
		for _, p := range c.ModelTurn.Parts {
			if pcm, err := base64.StdEncoding.DecodeString(p.InlineData.Data); err == nil && len(pcm) > 0 && !a.screen {
				a.out = append(a.out, a.down.alaw8k(pcm)...)
				a.lastSpoke = time.Now()
			}
		}
		if t := c.InputTranscription; t != nil {
			a.heard("them", t.Text)
		}
		if t := c.OutputTranscription; t != nil && !a.screen {
			a.heard("you", t.Text)
		}
		a.mu.Unlock()
	}
	if m.ToolCall == nil {
		return
	}
	var replies []any
	for _, f := range m.ToolCall.FunctionCalls {
		result := "ok"
		switch {
		case f.Name == "press_keys":
			if !a.press(fmt.Sprint(f.Args["keys"])) {
				result = "this call can't send keys"
			}
			a.mu.Lock()
			a.pressed = time.Now()
			a.mu.Unlock()
		case f.Name == "person_on_line" && a.screen:
			a.mu.Lock()
			answered := !a.connected.IsZero()
			a.mu.Unlock()
			if !answered {
				result = "the call hasn't been answered yet"
				break
			}
			go a.handOver("a person answered")
		case f.Name == "hang_up":
			a.mu.Lock()
			if a.hangingUp.IsZero() {
				close(a.reported)
			}
			a.outcome, a.hangingUp, a.decided = fmt.Sprint(f.Args["outcome"]), time.Now(), true
			a.mu.Unlock()
		default:
			result = "unknown function"
		}
		replies = append(replies, map[string]any{"id": f.ID, "name": f.Name,
			"response": map[string]any{"result": result, "scheduling": "SILENT"}})
	}
	if err := a.send(a.ctx, map[string]any{"toolResponse": map[string]any{"functionResponses": replies}}); err != nil && a.ctx.Err() == nil {
		log.Printf("AI call: tool response: %v", err)
	}
}

// heard adds a piece of transcription. It's called with a.mu held.
func (a *aiCall) heard(speaker, text string) {
	if text == "" {
		return
	}
	if n := len(a.transcript); n > 0 && a.transcript[n-1].Speaker == speaker {
		a.transcript[n-1].Text += text
		return
	}
	a.transcript = append(a.transcript, line{speaker, text})
}

func (a *aiCall) press(keys string) (sent bool) {
	log.Printf("AI call: pressing %q", keys)
	a.phone.do(func() {
		if c := a.call; a.phone.call == c && c.media != nil && c.media.dtmfPT >= 0 {
			sent = true
			for _, k := range []byte(keys) {
				c.media.SendKey(k)
			}
		}
	})
	return sent
}

// handOver ends screening, once: a person answered, or Gemini can't tell.
func (a *aiCall) handOver(why string) {
	a.mu.Lock()
	if a.decided || a.released {
		a.mu.Unlock()
		return
	}
	a.decided = true
	f := a.onPerson
	a.mu.Unlock()
	log.Printf("AI call: handing the call over: %s", why)
	if f != nil {
		f(why)
	}
}

func (a *aiCall) sendLoop() {
	var up upsampler
	var pending []byte
	for {
		select {
		case <-a.ctx.Done():
			return
		case p := <-a.toGemini:
			// 100 ms a message rather than 20.
			if pending = append(pending, p...); len(pending) < 5*chunkSize {
				continue
			}
			err := a.send(a.ctx, map[string]any{"realtimeInput": map[string]any{"audio": map[string]string{
				"mimeType": "audio/pcm;rate=16000",
				"data":     base64.StdEncoding.EncodeToString(up.pcm16k(pending)),
			}}})
			pending = pending[:0]
			if err != nil {
				return // run notices the session has gone
			}
		}
	}
}

// watch has Gemini speak first if the person who answered says nothing, or
// screening, hands the call over if Gemini hasn't decided in time.
func (a *aiCall) watch() {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	prompted := false
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-tick.C:
		}
		a.mu.Lock()
		connected, decided, spoken := a.connected, a.decided, len(a.transcript) > 0 || !a.lastSpoke.IsZero()
		// Getting through a menu, the wait starts again with each key pressed.
		since := connected
		if a.pressed.After(since) {
			since = a.pressed
		}
		a.mu.Unlock()
		switch {
		case connected.IsZero():
		case a.screen:
			if !decided && time.Since(since) >= screenFor {
				a.handOver("no decision in time")
				return
			}
		case !prompted && !spoken && time.Since(connected) >= quietFor:
			prompted = true
			_ = a.send(a.ctx, map[string]any{"realtimeInput": map[string]any{
				"text": "(The call was answered, but nobody has spoken. Say hello and begin.)"}})
		}
	}
}

// hangup ends the call from our side.
func (a *aiCall) hangup() {
	a.phone.do(func() {
		if a.phone.call == a.call && a.call.state != "ended" {
			a.phone.hangup()
		}
	})
}

// notify takes the call's progress reports. It runs on the phone's loop.
func (a *aiCall) notify(state, detail string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == "ended" {
		return
	}
	a.state = state
	switch state {
	case "connected":
		a.connected = time.Now()
	case "ended":
		// The other side often hangs up before Gemini has said what came of
		// the call.
		ask := detail == "the other side hung up" && !a.connected.IsZero() && a.hangingUp.IsZero() &&
			!a.broken && !a.released && !a.screen
		go a.wrapUp(ask)
	}
}

// wrapUp ends the Gemini session, first asking for the outcome if need be.
func (a *aiCall) wrapUp(ask bool) {
	if ask && a.send(a.ctx, map[string]any{"realtimeInput": map[string]any{
		"text": "(The other person has hung up. Call hang_up now with what came of the call.)"}}) == nil {
		select {
		case <-a.reported:
		case <-a.ctx.Done():
		case <-time.After(wrapUpFor):
		}
	}
	a.end()
}

// end closes the Gemini session, once.
func (a *aiCall) end() {
	a.endOnce.Do(func() {
		a.stop()
		if a.ws != nil {
			_ = a.ws.Close(websocket.StatusNormalClosure, "")
		}
		close(a.done)
	})
}

// release lets the call go on without Gemini: the user has it now.
func (a *aiCall) release() {
	a.mu.Lock()
	a.released = true
	a.out = nil
	a.mu.Unlock()
	a.end()
}

// close implements Flow. Ending the call is reported through notify, which
// ends the session.
func (a *aiCall) close() {}

// abandon ends the session of a call that was never placed.
func (a *aiCall) abandon() { a.notify("ended", "not placed") }

func (a *aiCall) next() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.connected.IsZero() || len(a.out) == 0 || a.released {
		return nil
	}
	p := slices.Repeat([]byte{0xD5}, chunkSize) // A-law silence pads the last one
	a.out = a.out[copy(p, a.out):]
	return p
}

func (a *aiCall) audio(p []byte) {
	a.mu.Lock()
	listening := !a.connected.IsZero() && !a.released
	a.mu.Unlock()
	if !listening {
		return // ringback and caller tunes
	}
	select {
	case a.toGemini <- append([]byte(nil), p...):
	default:
	}
}

func (a *aiCall) key(byte) {}

// Finished implements Flow: the call ends once Gemini has said goodbye and
// hung up, at the length limit, or if the session fails while Gemini is
// talking.
func (a *aiCall) Finished() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.connected.IsZero() || a.released:
		return false
	case a.broken:
		return !a.screen // screening hands the call over instead
	case time.Since(a.connected) >= a.maxFor:
		a.why = "the call reached its time limit"
		return true
	}
	return !a.hangingUp.IsZero() && len(a.out) == 0 &&
		time.Since(a.hangingUp) >= time.Second && time.Since(a.lastSpoke) >= time.Second
}

// summary is what came of the call, as far as Gemini was on it, and why we
// ended it if Gemini didn't.
func (a *aiCall) summary() (outcome, why string, transcript []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range a.transcript {
		transcript = append(transcript, l.Speaker+": "+strings.TrimSpace(l.Text))
	}
	return a.outcome, a.why, transcript
}

// lines is what was said on the call, each turn trimmed.
func (a *aiCall) lines() []line {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]line, 0, len(a.transcript))
	for _, l := range a.transcript {
		out = append(out, line{l.Speaker, strings.TrimSpace(l.Text)})
	}
	return out
}
