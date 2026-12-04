package main

import (
	"log"
	"os"
	"strconv"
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
	rtpPort    = 4000
	domain     string
	userAgent  = "landline/1.0"
	regExpires = 600              // seconds
	regRetry   = 30 * time.Second // wait before retrying a failed renewal

	ringFor = 3 * time.Second // ring time before answering

	promptsDir   = "/data/prompts"
	messagesDir  = "/data/messages"
	voicemailPIN string // owner PIN; empty disables message playback

	maxRecording = 3 * time.Minute
	minRecording = time.Second // shorter recordings aren't saved
	pinTimeout   = 15 * time.Second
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
	envInt("RTP_PORT", &rtpPort)
	domain = mustEnv("SIP_DOMAIN")
	envString("USER_AGENT", &userAgent)
	envInt("REGISTER_EXPIRES", &regExpires)
	envDuration("REGISTER_RETRY", &regRetry)

	envDuration("RING_FOR", &ringFor)

	envString("PROMPTS_DIR", &promptsDir)
	envString("MESSAGES_DIR", &messagesDir)
	envString("VOICEMAIL_PIN", &voicemailPIN)

	envDuration("MAX_RECORDING", &maxRecording)
	envDuration("MIN_RECORDING", &minRecording)
	envDuration("PIN_TIMEOUT", &pinTimeout)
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

func envDuration(key string, dst *time.Duration) {
	if v := os.Getenv(key); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			log.Fatalf("%s must be a positive duration like 30s or 3m, got %q", key, v)
		}
		*dst = d
	}
}
