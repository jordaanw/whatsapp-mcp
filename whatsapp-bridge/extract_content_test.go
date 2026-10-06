package main

import (
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"testing"
)

func TestExtractContent_UnwrapsContentEnvelopes(t *testing.T) {
	text := "wrapped but visible"
	inner := &waE2E.Message{Conversation: &text}
	futureProof := func(message *waE2E.Message) *waE2E.FutureProofMessage {
		return &waE2E.FutureProofMessage{Message: message}
	}

	cases := map[string]*waE2E.Message{
		"device sent": {
			DeviceSentMessage: &waE2E.DeviceSentMessage{Message: inner},
		},
		"view once": {
			ViewOnceMessage: futureProof(inner),
		},
		"ephemeral": {
			EphemeralMessage: futureProof(inner),
		},
		"document with caption": {
			DocumentWithCaptionMessage: futureProof(inner),
		},
		"view once v2": {
			ViewOnceMessageV2: futureProof(inner),
		},
		"edited": {
			EditedMessage: futureProof(inner),
		},
		"view once v2 extension": {
			ViewOnceMessageV2Extension: futureProof(inner),
		},
		"group mentioned": {
			GroupMentionedMessage: futureProof(inner),
		},
		"nested": {
			EphemeralMessage: futureProof(&waE2E.Message{
				ViewOnceMessageV2: futureProof(&waE2E.Message{
					EditedMessage: futureProof(inner),
				}),
			}),
		},
	}

	for name, message := range cases {
		t.Run(name, func(t *testing.T) {
			gotText, gotType := extractContent(&events.Message{Message: message})
			if gotText != text || gotType != "text" {
				t.Fatalf("got (%q, %q), want (%q, \"text\")", gotText, gotType, text)
			}
		})
	}
}

func TestExtractFromMessage_UnwrapsMediaEnvelope(t *testing.T) {
	mediaKey := []byte{1, 2, 3}
	message := &waE2E.Message{
		ViewOnceMessageV2: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{
				ImageMessage: &waE2E.ImageMessage{MediaKey: mediaKey},
			},
		},
	}

	fields, ok := extractFromMessage(message)
	if !ok {
		t.Fatal("wrapped image was not recognised as downloadable media")
	}
	if string(fields.MediaKey) != string(mediaKey) {
		t.Fatalf("media key = %v, want %v", fields.MediaKey, mediaKey)
	}
}
