package main

import "testing"

func TestLiveMessageRepairsEmptyReplayAndPreservesText(t *testing.T) {
	db := newMessageServerTestDB(t)
	b := &Bridge{db: db}
	evt := historyTestEvent(t, "replay", "", 100)
	b.onMessage(evt)
	evt = historyTestEvent(t, "replay", "Payment links", 100)
	b.onMessage(evt)
	b.onMessage(historyTestEvent(t, "replay", "", 100))
	var kind, content, normal, scrubbed string
	if err := db.QueryRow(`SELECT type, content_text, content_normalized, scrubbed_text FROM messages WHERE id = 'replay'`).Scan(&kind, &content, &normal, &scrubbed); err != nil {
		t.Fatal(err)
	}
	if kind != "text" || content != "Payment links" || normal != Normalize(content) || scrubbed != content {
		t.Fatalf("replay lost readable content: %q %q %q %q", kind, content, normal, scrubbed)
	}
}
