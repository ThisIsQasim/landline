package main

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

// Settings, all read from the environment by loadConfig at startup. The
// values here are the defaults; PROXY_IP, SOURCE_IP, LOCAL_IP, SIP_DOMAIN,
// SIP_USERNAME and SIP_PASSWORD have none and must be set.
var (
	// The SIP proxy, the address we give as ours in SIP headers and SDP,
	// and the local address we bind on.
	proxyIP, sourceIP, localIP string

	// SIP credentials; the digest user name defaults to the user name.
	sipUser, sipPass, sipDigestUser string

	proxyPort  = 5060
	sipPort    = 5060
	rtpMin     = 10000 // audio ports, used in turn as a ring
	rtpMax     = 20000
	domain     string
	userAgent  = "landline/1.0"
	regExpires = 600              // seconds
	regRetry   = 30 * time.Second // wait before retrying a failed renewal

	ringFor = 3 * time.Second // ring time before answering

	promptsDir    = "/data/prompts"
	messagesDir   = "/data/messages"
	recordingsDir = "/data/recordings" // recorded calls
	callLogPath   = "/data/calls.db"
	voicemailPIN  string // owner PIN; empty disables message playback

	// Web UI, served only when PUBLIC_URL is set; it then needs the OIDC
	// settings and SESSION_KEY; OIDC_CLIENT_SECRET is optional (without it the
	// provider must sign ID tokens with RS256). Everyone who can sign in may
	// use it all: who can sign in is set by the provider's application bindings.
	publicURL                    string
	sessionTTL                   = 7 * 24 * time.Hour // how long a sign-in lasts
	httpPort                     = 8080
	oidcIssuer, oidcClientID     string
	oidcClientSecret, sessionKey string

	// WebRTC call audio, on one UDP port (0 turns it off; calls then carry
	// their audio over the WebSocket). Browsers are told to reach it at
	// webrtcHosts, and at the public address the STUN server sees us at,
	// always on webrtcPort.
	webrtcPort  int
	webrtcHosts []string
	webrtcSTUN  = "stun.l.google.com:19302"

	maxRecording = 5 * time.Minute
	minRecording = time.Second // shorter recordings aren't saved
	pinTimeout   = 15 * time.Second

	// Posted to when SIP registration fails or a connected call gets no
	// audio. Empty disables it.
	healWebhook string

	// Calls placed over MCP and talked on by Gemini Live, served at
	// PUBLIC_URL/mcp when GEMINI_API_KEY and MCP_CLIENT_ID are set.
	geminiKey, mcpIssuer, mcpClientID string
	geminiModel                       = "gemini-4-live"
	transcribeModel                   = "gemini-flash-latest"
	aiMaxCall                         = 5 * time.Minute
	aiCallsPerDay                     = 20
)

func loadConfig() {
	proxyIP = mustEnv("PROXY_IP")
	sourceIP = mustEnv("SOURCE_IP")
	localIP = mustEnv("LOCAL_IP")
	sipUser = mustEnv("SIP_USERNAME")
	sipPass = mustEnv("SIP_PASSWORD")
	sipDigestUser = sipUser
	envString("SIP_DIGEST_USERNAME", &sipDigestUser)

	envInt("PROXY_PORT", &proxyPort)
	envInt("SIP_PORT", &sipPort)
	envPortRange("RTP_PORTS", &rtpMin, &rtpMax)
	domain = mustEnv("SIP_DOMAIN")
	envString("USER_AGENT", &userAgent)
	envInt("REGISTER_EXPIRES", &regExpires)
	envDuration("REGISTER_RETRY", &regRetry)

	envDuration("RING_FOR", &ringFor)
	envDuration("BROWSER_RING", &browserRing)

	envString("PROMPTS_DIR", &promptsDir)
	envString("MESSAGES_DIR", &messagesDir)
	envString("RECORDINGS_DIR", &recordingsDir)
	envString("CALL_LOG", &callLogPath)
	envString("VOICEMAIL_PIN", &voicemailPIN)

	envDuration("MAX_RECORDING", &maxRecording)
	envDuration("MIN_RECORDING", &minRecording)
	envDuration("PIN_TIMEOUT", &pinTimeout)

	envString("HEAL_WEBHOOK", &healWebhook)

	envString("PUBLIC_URL", &publicURL)
	if publicURL != "" {
		envInt("HTTP_PORT", &httpPort)
		oidcIssuer = mustEnv("OIDC_ISSUER")
		oidcClientID = mustEnv("OIDC_CLIENT_ID")
		envString("OIDC_CLIENT_SECRET", &oidcClientSecret) // empty: a public client, PKCE only
		sessionKey = mustEnv("SESSION_KEY")
		envDuration("SESSION_TTL", &sessionTTL)
		envString("GEMINI_API_KEY", &geminiKey)
		envString("GEMINI_MODEL", &geminiModel)
		envString("GEMINI_TRANSCRIBE_MODEL", &transcribeModel)
		envString("MCP_CLIENT_ID", &mcpClientID)
		mcpIssuer = oidcIssuer
		envString("MCP_ISSUER", &mcpIssuer)
		envDuration("AI_MAX_CALL", &aiMaxCall)
		envInt("AI_CALLS_PER_DAY", &aiCallsPerDay)
		if len(sessionKey) < 32 {
			log.Fatal("SESSION_KEY must be at least 32 characters")
		}
		envInt("WEBRTC_PORT", &webrtcPort)
		if v := os.Getenv("WEBRTC_HOSTS"); v != "" {
			webrtcHosts = strings.Split(v, ",")
		}
		if v, ok := os.LookupEnv("WEBRTC_STUN"); ok {
			webrtcSTUN = v // empty: don't look for a public address
		}
	}
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("%s must be set", key)
	}
	return v
}

func envString(key string, dst *string) {
	if v := os.Getenv(key); v != "" {
		*dst = v
	}
}

func envInt(key string, dst *int) {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			log.Fatalf("%s must be a positive integer, got %q", key, v)
		}
		*dst = n
	}
}

// envPortRange reads a port range like "10000-20000", or a single port.
func envPortRange(key string, lo, hi *int) {
	v := os.Getenv(key)
	if v == "" {
		return
	}
	a, b, found := strings.Cut(v, "-")
	if !found {
		b = a
	}
	x, err1 := strconv.Atoi(strings.TrimSpace(a))
	y, err2 := strconv.Atoi(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || x <= 0 || y < x || y > 65535 {
		log.Fatalf("%s must be a port range like 10000-20000, got %q", key, v)
	}
	*lo, *hi = x, y
}

func envDuration(key string, dst *time.Duration) {
	if v := os.Getenv(key); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			log.Fatalf("%s must be a positive duration like 30s or 3m, got %q", key, v)
		}
		*dst = d
	}
}
