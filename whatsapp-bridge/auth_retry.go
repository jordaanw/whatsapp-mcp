package main

import (
	"context"
	"log"
	"time"
)

// Retry initial network failures without restarting the API or replacing the
// saved identity. After success, whatsmeow owns connection recovery.
func retryAuthentication(ctx context.Context, authenticate func(context.Context) error, initial, maximum time.Duration) {
	delay := initial
	for ctx.Err() == nil {
		if err := authenticate(ctx); err == nil || ctx.Err() != nil {
			return
		} else {
			log.Printf("auth: %v; retrying in %s", err, delay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if delay < maximum {
			delay *= 2
			if delay > maximum {
				delay = maximum
			}
		}
	}
}
