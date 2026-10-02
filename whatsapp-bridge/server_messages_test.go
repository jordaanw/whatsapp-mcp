package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func newMessageServerTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "messages.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if err := applyMigrations(db); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return db
}

func insertMessageTestChat(t *testing.T, db *sql.DB, jid string) {
	t.Helper()
	_, err := db.Exec(`
		INSERT INTO chats (
			jid, chat_type, name, normalized_name, unread_count,
			is_archived, is_pinned, is_muted, created_at, updated_at
		) VALUES (?, 'direct', 'Test contact', 'test contact', 0, 0, 0, 0, 1, 1)
	`, jid)
	if err != nil {
		t.Fatalf("insert chat: %v", err)
	}
}

func insertMessageTestRow(t *testing.T, db *sql.DB, id, jid string, timestamp int64) {
	t.Helper()
	_, err := db.Exec(`
		INSERT INTO messages (
			id, chat_jid, timestamp, type, content_text, is_from_me
		) VALUES (?, ?, ?, 'text', ?, 0)
	`, id, jid, timestamp, id)
	if err != nil {
		t.Fatalf("insert message %s: %v", id, err)
	}
}

func listMessageTestRequest(t *testing.T, server *Server, query string) (int, messageListResponse, errorResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/messages?"+query, nil)
	rec := httptest.NewRecorder()
	server.handleListMessages(rec, req)

	var response messageListResponse
	var apiError errorResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode successful response: %v", err)
		}
	} else if err := json.Unmarshal(rec.Body.Bytes(), &apiError); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	return rec.Code, response, apiError
}

func TestHandleListMessagesBeforeUsesStableKeysetCursor(t *testing.T) {
	db := newMessageServerTestDB(t)
	const (
		phoneJID = "15555550100@s.whatsapp.net"
		lidJID   = "0a1b2c3d4e5f60718293a4b5c6d7e8f9@lid"
	)
	insertMessageTestChat(t, db, phoneJID)
	insertMessageTestChat(t, db, lidJID)
	_, err := db.Exec(`
		INSERT INTO jid_aliases (jid_a, jid_b, discovered_at, source)
		VALUES (?, ?, 1, 'test'), (?, ?, 1, 'test')
	`, phoneJID, lidJID, lidJID, phoneJID)
	if err != nil {
		t.Fatalf("insert aliases: %v", err)
	}

	insertMessageTestRow(t, db, "m5", phoneJID, 105)
	insertMessageTestRow(t, db, "m4b", lidJID, 104)
	insertMessageTestRow(t, db, "m4a", phoneJID, 104)
	insertMessageTestRow(t, db, "m3", phoneJID, 103)

	server := &Server{db: db, bridge: &Bridge{}}
	status, first, apiErr := listMessageTestRequest(
		t, server, fmt.Sprintf("chat_jid=%s&limit=2", phoneJID),
	)
	if status != http.StatusOK {
		t.Fatalf("first page status = %d, error = %q", status, apiErr.Error)
	}
	if len(first.Messages) != 2 || first.Messages[0].ID != "m5" || first.Messages[1].ID != "m4b" {
		t.Fatalf("first page IDs = %v, want [m5 m4b]", messageIDs(first.Messages))
	}

	status, second, apiErr := listMessageTestRequest(
		t, server, fmt.Sprintf("chat_jid=%s&limit=2&before=m4b", phoneJID),
	)
	if status != http.StatusOK {
		t.Fatalf("second page status = %d, error = %q", status, apiErr.Error)
	}
	if len(second.Messages) != 2 || second.Messages[0].ID != "m4a" || second.Messages[1].ID != "m3" {
		t.Fatalf("second page IDs = %v, want [m4a m3]", messageIDs(second.Messages))
	}
}

func TestHandleListMessagesRejectsCursorOutsideChat(t *testing.T) {
	db := newMessageServerTestDB(t)
	const (
		requestedJID = "15555550100@s.whatsapp.net"
		otherJID     = "15555550101@s.whatsapp.net"
	)
	insertMessageTestChat(t, db, requestedJID)
	insertMessageTestChat(t, db, otherJID)
	insertMessageTestRow(t, db, "requested-message", requestedJID, 100)
	insertMessageTestRow(t, db, "other-message", otherJID, 99)

	server := &Server{db: db, bridge: &Bridge{}}
	status, _, apiErr := listMessageTestRequest(
		t, server, fmt.Sprintf("chat_jid=%s&before=other-message", requestedJID),
	)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", status, http.StatusBadRequest)
	}
	if apiErr.Error != "before message not found for chat" {
		t.Fatalf("error = %q, want cursor-not-found error", apiErr.Error)
	}
}

func messageIDs(messages []messageRow) []string {
	ids := make([]string, len(messages))
	for i, message := range messages {
		ids[i] = message.ID
	}
	return ids
}

func TestHandleListMessagesOrdinaryPagingAndExhaustion(t *testing.T) {
	db := newMessageServerTestDB(t)
	const jid = "15555550100@s.whatsapp.net"
	insertMessageTestChat(t, db, jid)
	for i := 1; i <= 5; i++ {
		insertMessageTestRow(t, db, fmt.Sprintf("m%d", i), jid, int64(i))
	}
	server := &Server{db: db, bridge: &Bridge{}}
	before := ""
	seen := map[string]bool{}
	for page, want := range [][]string{{"m5", "m4"}, {"m3", "m2"}, {"m1"}, {}} {
		status, result, apiErr := listMessageTestRequest(t, server, fmt.Sprintf("chat_jid=%s&limit=2&before=%s", jid, before))
		if status != http.StatusOK {
			t.Fatalf("page %d: status %d: %s", page, status, apiErr.Error)
		}
		if result.Count != len(want) || len(result.Messages) != len(want) {
			t.Fatalf("page %d: got %v, want %v", page, messageIDs(result.Messages), want)
		}
		for i, msg := range result.Messages {
			if msg.ID != want[i] || seen[msg.ID] {
				t.Fatalf("page %d: unexpected or duplicate ID %s", page, msg.ID)
			}
			seen[msg.ID] = true
			before = msg.ID
		}
	}
}

func TestHandleListMessagesRejectsMissingCursor(t *testing.T) {
	db := newMessageServerTestDB(t)
	const jid = "15555550100@s.whatsapp.net"
	insertMessageTestChat(t, db, jid)
	insertMessageTestRow(t, db, "m1", jid, 1)
	server := &Server{db: db, bridge: &Bridge{}}
	status, _, apiErr := listMessageTestRequest(t, server, "chat_jid="+jid+"&before=missing")
	if status != http.StatusBadRequest || apiErr.Error != "before message not found for chat" {
		t.Fatalf("status %d, error %q", status, apiErr.Error)
	}
}
