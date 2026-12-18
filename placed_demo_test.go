package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestPlacedDemo serves the UI with calls placed over MCP, for trying
// listening in, taking over and joining in a browser. The callee answers at
// once; Gemini, faked, talks for as long as the call lasts, or screening,
// finds a person after screenDemoFor. It only runs with
// LANDLINE_PLACED_DEMO=host:port, e.g.
// LANDLINE_PLACED_DEMO=127.0.0.1:8098 go test -run PlacedDemo -timeout 0.
// Sign in at /auth/login. POST /demo/place?mode=ai|hand_over|screened_hand_over
// places a call, and returns what get_call says about it; GET /demo/call?id=X
// says it again, and POST /demo/end hangs up.
func TestPlacedDemo(t *testing.T) {
	addr := os.Getenv("LANDLINE_PLACED_DEMO")
	if addr == "" {
		t.Skip("set LANDLINE_PLACED_DEMO=host:port to run")
	}
	const screenDemoFor = 6 * time.Second
	h := newHarnessOn(t, demoGemini(t, screenDemoFor), addr)
	if hold, err := os.ReadFile("prompts/hold.alaw"); err == nil {
		_ = os.WriteFile(filepath.Join(promptsDir, "hold.alaw"), hold, 0o644)
	}
	h.p.do(func() {
		h.p.registered, h.p.regSince = true, time.Now().Add(-2*time.Hour)
		h.p.publish()
	})
	ui := h.ui.Config.Handler
	mux := http.NewServeMux()
	mux.Handle("/", ui)
	mux.HandleFunc("POST /demo/place", func(w http.ResponseWriter, r *http.Request) {
		// With finish, Gemini carries the task out and hangs up by itself.
		task := "Book a table for two at 8"
		if r.URL.Query().Has("finish") {
			task += ". (finish)"
		}
		args := map[string]any{"to": "03000000123", "mode": r.URL.Query().Get("mode"), "task": task}
		res, failed := h.call("place_call", args)
		if failed != "" {
			http.Error(w, failed, http.StatusConflict)
			return
		}
		writeJSON(w, res)
	})
	mux.HandleFunc("GET /demo/call", func(w http.ResponseWriter, r *http.Request) {
		res, failed := h.call("get_call", map[string]any{"id": r.URL.Query().Get("id")})
		if failed != "" {
			http.Error(w, failed, http.StatusNotFound)
			return
		}
		writeJSON(w, res)
	})
	// POST /demo/end hangs up whatever call is on the line.
	mux.HandleFunc("POST /demo/end", func(w http.ResponseWriter, r *http.Request) {
		h.p.do(h.p.hangup)
		w.WriteHeader(http.StatusNoContent)
	})
	h.ui.Config.Handler = mux
	t.Logf("placed call demo on %s", h.ui.URL)
	time.Sleep(time.Hour)
}

// demoGemini talks on calls it carries out, and screening, says a person
// answered after screenFor.
func demoGemini(t *testing.T, screenFor time.Duration) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		_, setup, err := c.Read(ctx)
		if err != nil {
			return
		}
		_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"setupComplete":{}}`))
		go func() {
			for {
				if _, _, err := c.Read(ctx); err != nil {
					return
				}
			}
		}()
		if strings.Contains(string(setup), "person_on_line") {
			select {
			case <-time.After(screenFor):
			case <-ctx.Done():
				return
			}
			_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"toolCall":{"functionCalls":[{"id":"1","name":"person_on_line","args":{}}]}}`))
		} else {
			finish := strings.Contains(string(setup), "(finish)")
			says := 60.0 // seconds of speech, for listening in
			if finish {
				says = 1
			}
			time.Sleep(time.Second)
			_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"serverContent":{"outputTranscription":{"text":"Is a table for two free at 8?"},"modelTurn":{"parts":[{"inlineData":{"data":"`+
				base64.StdEncoding.EncodeToString(tone(24000, 440, says))+`"}}]}}}`))
			if finish {
				time.Sleep(2 * time.Second)
				_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"serverContent":{"inputTranscription":{"text":"Yes, we have one at 8. What name should I put it under?"}}}`))
				time.Sleep(2 * time.Second)
				_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"serverContent":{"outputTranscription":{"text":"Ann, please. Thank you, goodbye."},"modelTurn":{"parts":[{"inlineData":{"data":"`+
					base64.StdEncoding.EncodeToString(tone(24000, 440, 1))+`"}}]}}}`))
				time.Sleep(time.Second)
				_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"toolCall":{"functionCalls":[{"id":"2","name":"hang_up","args":{"outcome":"Booked a table for two at 8 under Ann."}}]}}`))
			}
		}
		<-ctx.Done()
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}
