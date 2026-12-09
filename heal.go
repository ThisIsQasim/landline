package main

import (
	"log"
	"net/http"
	"time"
)

// notifyHeal POSTs to HEAL_WEBHOOK when the line or call audio stops
// working, so whatever watches the network can act on it right away.
// Fire-and-forget: a slow or unreachable webhook must never hold up call
// handling.
func notifyHeal(reason string) {
	if healWebhook == "" {
		return
	}
	log.Printf("calling the heal webhook: %s", reason)
	go func() {
		client := http.Client{Timeout: 3 * time.Second}
		resp, err := client.Post(healWebhook, "", nil)
		if err != nil {
			log.Printf("couldn't reach the heal webhook: %v", err)
			return
		}
		resp.Body.Close()
	}()
}
