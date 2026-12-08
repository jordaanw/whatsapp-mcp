package main

import (
	"context"
	"errors"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"testing"
	"time"
)

func TestStartupRetriesTransientFailuresThenStops(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	calls := 0
	retryAuthentication(ctx, func(context.Context) error {
		calls++
		if calls < 4 {
			return errors.New("temporary DNS failure")
		}
		return nil
	}, time.Millisecond, 2*time.Millisecond)
	if calls != 4 || ctx.Err() != nil {
		t.Fatalf("calls=%d, context=%v", calls, ctx.Err())
	}
}

func TestStartupRetryCancelsDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	done := make(chan struct{})
	attempted := make(chan struct{})
	go func() {
		retryAuthentication(ctx, func(context.Context) error { calls++; close(attempted); return errors.New("offline") }, time.Hour, time.Hour)
		close(done)
	}()
	<-attempted
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retry did not cancel")
	}
	if calls != 1 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestConnectedRestoresAuthenticationAfterFailedStartup(t *testing.T) {
	jid := types.NewJID("15550000000", types.DefaultUserServer)
	b := &Bridge{client: whatsmeow.NewClient(&store.Device{ID: &jid}, nil)}
	b.handleEvent(&events.Connected{})
	connected, authenticated, identity, _ := b.Status()
	if !connected || !authenticated || identity != jid.String() || !b.IsConnected() {
		t.Fatalf("connected=%v authenticated=%v identity=%s", connected, authenticated, identity)
	}
	b.handleEvent(&events.Disconnected{})
	if b.IsConnected() {
		t.Fatal("disconnected bridge must reject sends")
	}
}
