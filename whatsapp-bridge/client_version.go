package main

import (
	"context"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"log"
	"net/http"
	"time"
)

// Set the advertised version before constructing the client. Never change
// this process-global value while a client is running.
func refreshWebClientVersion(ctx context.Context, client *http.Client) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	version, err := whatsmeow.GetLatestVersion(ctx, client)
	if err != nil {
		log.Printf("WhatsApp version lookup failed; retaining %s: %v", store.GetWAVersion(), err)
		return
	}
	if version.IsZero() || version.LessThan(store.GetWAVersion()) {
		log.Printf("Ignoring older or empty WhatsApp version %s", version)
		return
	}
	store.SetWAVersion(*version)
	log.Printf("WhatsApp web client version: %s", version)
}
