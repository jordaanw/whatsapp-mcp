package main

import (
	"context"
	"go.mau.fi/whatsmeow/store"
	"io"
	"net/http"
	"strings"
	"testing"
)

type versionTransport func(*http.Request) (*http.Response, error)

func (f versionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVersionRefreshAndFailureFallback(t *testing.T) {
	old := store.GetWAVersion()
	defer store.SetWAVersion(old)
	store.SetWAVersion(store.WAVersionContainer{2, 3000, 100})
	client := &http.Client{Transport: versionTransport(func(r *http.Request) (*http.Response, error) {
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("no request deadline")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"client_revision":200,}`)), Header: make(http.Header)}, nil
	})}
	refreshWebClientVersion(context.Background(), client)
	if store.GetWAVersion() != (store.WAVersionContainer{2, 3000, 200}) {
		t.Fatal("version not updated")
	}
	client.Transport = versionTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`invalid page`)), Header: make(http.Header)}, nil
	})
	refreshWebClientVersion(context.Background(), client)
	if store.GetWAVersion() != (store.WAVersionContainer{2, 3000, 200}) {
		t.Fatal("failure changed version")
	}
}
