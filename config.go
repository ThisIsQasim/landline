package main

import (
	"errors"
	"log"
	"os"
	"strconv"
	"time"
)

// Settings, all read from the environment by loadConfig at startup. The
// values here are the defaults; PROXY_IP, SOURCE_IP and LOCAL_IP have none
// and must be set.
var (
	// The SIP proxy, the address we give as ours in SIP headers and SDP,
	// and the local address we bind on.
	proxyIP, sourceIP, localIP string

	proxyPort  = 5060
	sipPort    = 5060
	rtpPort    = 4000
	domain     string
	userAgent  = "landline/1.0"
	regExpires = 600 // seconds

	ringFor = 3 * time.Second // ring time before answering

	credsPath   = "/data/sip_creds.txt"
	promptsDir  = "/data/prompts"
	messagesDir = "/data/messages"
	pinPath     = "/data/voicemail_pin"

	maxRecording = 3 * time.Minute
	minRecording = time.Second // shorter recordings aren't saved
	pinTimeout   = 15 * time.Second
)

func loadConfig() {
	proxyIP = mustEnv("PROXY_IP")
	sourceIP = mustEnv("SOURCE_IP")
	localIP = mustEnv("LOCAL_IP")

	envInt("PROXY_PORT", &proxyPort)
	envInt("SIP_PORT", &sipPort)
	envInt("RTP_PORT", &rtpPort)
	domain = mustEnv("SIP_DOMAIN")
	envString("USER_AGENT", &userAgent)
	envInt("REGISTER_EXPIRES", &regExpires)

	envDuration("RING_FOR", &ringFor)

	envString("CREDS_PATH", &credsPath)
	envString("PROMPTS_DIR", &promptsDir)
	envString("MESSAGES_DIR", &messagesDir)
	envString("PIN_PATH", &pinPath)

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

// sipCreds returns the SIP credentials from SIP_USERNAME, SIP_PASSWORD and
// SIP_DIGEST_USERNAME (defaults to the user name) when set, or else from the
// config dump at CREDS_PATH.
func sipCreds() (user, pass, digestUser string, err error) {
	user, pass = os.Getenv("SIP_USERNAME"), os.Getenv("SIP_PASSWORD")
	if user == "" && pass == "" {
		return loadCreds(credsPath)
	}
	if user == "" || pass == "" {
		return "", "", "", errors.New("SIP_USERNAME and SIP_PASSWORD must be set together")
	}
	digestUser = os.Getenv("SIP_DIGEST_USERNAME")
	if digestUser == "" {
		digestUser = user
	}
	return user, pass, digestUser, nil
}
