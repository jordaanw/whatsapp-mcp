package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func historyTestEvent(t *testing.T, id, content string, timestamp int64) *events.Message {
	t.Helper()
	chat, err := types.ParseJID("120363309247843683@g.us")
	if err != nil {
		t.Fatalf("parse chat JID: %v", err)
	}
	sender, err := types.ParseJID("15555550100@s.whatsapp.net")
	if err != nil {
		t.Fatalf("parse sender JID: %v", err)
	}
	return &events.Message{
		Message: &waE2E.Message{Conversation: &content},
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:    chat,
				Sender:  sender,
				IsGroup: true,
			},
			ID:        id,
			PushName:  "Test sender",
			Timestamp: time.Unix(timestamp, 0),
		},
	}
}

func TestPersistHistoryMessageRepairsLegacyEmptySystemRow(t *testing.T) {
	db := newMessageServerTestDB(t)
	const chatJID = "120363309247843683@g.us"
	insertMessageTestChat(t, db, chatJID)
	_, err := db.Exec(`
		INSERT INTO messages (
			id, chat_jid, sender_jid, sender_display, timestamp, type,
			content_text, is_from_me
		) VALUES ('legacy-empty', ?, '', '', 100, 'system', '', 0)
	`, chatJID)
	if err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	bridge := &Bridge{db: db}
	changed, err := bridge.persistHistoryMessage(
		historyTestEvent(t, "legacy-empty", "visible after replay", 100),
		"Test group",
	)
	if err != nil {
		t.Fatalf("persist history message: %v", err)
	}
	if !changed {
		t.Fatal("legacy empty row was not reported as repaired")
	}

	var msgType, content, sender string
	if err := db.QueryRow(`
		SELECT type, content_text, sender_display
		FROM messages WHERE id = 'legacy-empty'
	`).Scan(&msgType, &content, &sender); err != nil {
		t.Fatalf("query repaired row: %v", err)
	}
	if msgType != "text" || content != "visible after replay" || sender != "Test sender" {
		t.Fatalf("repaired row = (%q, %q, %q)", msgType, content, sender)
	}
}

func TestPersistHistoryMessageInsertsMissingRowIdempotently(t *testing.T) {
	db := newMessageServerTestDB(t)
	bridge := &Bridge{db: db}
	evt := historyTestEvent(t, "missing-message", "recovered from history", 100)

	changed, err := bridge.persistHistoryMessage(evt, "Test group")
	if err != nil || !changed {
		t.Fatalf("first persist: changed=%v err=%v", changed, err)
	}
	changed, err = bridge.persistHistoryMessage(evt, "Test group")
	if err != nil {
		t.Fatalf("second persist: %v", err)
	}
	if changed {
		t.Fatal("second identical history chunk should be a no-op")
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = 'missing-message'`).Scan(&count); err != nil {
		t.Fatalf("count persisted message: %v", err)
	}
	if count != 1 {
		t.Fatalf("message count = %d, want 1", count)
	}
}

func TestPersistHistoryMessagePreservesReadableContentAndNewerChatPreview(t *testing.T) {
	db := newMessageServerTestDB(t)
	const chatJID = "120363309247843683@g.us"
	insertMessageTestChat(t, db, chatJID)
	_, err := db.Exec(`
		UPDATE chats
		SET last_message_id = 'newer', last_message_time = 200,
		    last_message_preview = 'newer preview'
		WHERE jid = ?
	`, chatJID)
	if err != nil {
		t.Fatalf("seed chat preview: %v", err)
	}
	_, err = db.Exec(`
		INSERT INTO messages (
			id, chat_jid, timestamp, type, content_text, is_from_me
		) VALUES ('existing-readable', ?, 100, 'text', 'keep me', 0)
	`, chatJID)
	if err != nil {
		t.Fatalf("insert readable row: %v", err)
	}

	bridge := &Bridge{db: db}
	changed, err := bridge.persistHistoryMessage(
		historyTestEvent(t, "existing-readable", "do not replace", 100),
		"Test group",
	)
	if err != nil {
		t.Fatalf("persist history message: %v", err)
	}
	if !changed {
		// Filling absent sender metadata is a legitimate enrichment.
		t.Fatal("expected sender metadata enrichment")
	}

	var content, lastID, preview string
	var lastTime int64
	if err := db.QueryRow(`SELECT content_text FROM messages WHERE id = 'existing-readable'`).Scan(&content); err != nil {
		t.Fatalf("query message: %v", err)
	}
	if err := db.QueryRow(`
		SELECT last_message_id, last_message_time, last_message_preview
		FROM chats WHERE jid = ?
	`, chatJID).Scan(&lastID, &lastTime, &preview); err != nil {
		t.Fatalf("query chat: %v", err)
	}
	if content != "keep me" {
		t.Fatalf("readable content overwritten with %q", content)
	}
	if lastID != "newer" || lastTime != 200 || preview != "newer preview" {
		t.Fatalf("chat preview regressed to (%q, %d, %q)", lastID, lastTime, preview)
	}
}
