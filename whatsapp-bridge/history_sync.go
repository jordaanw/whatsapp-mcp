// history_sync.go — programmatic history-sync backfill for media keys.
//
// Background: the bridge originally lost media-key fields for image / video /
// document / sticker messages received before the 2026-05-08 patch (it only
// persisted them for audio). The follow-up patch fixes the live receive path,
// but does NOT recover historical messages that already exist in the messages
// table with NULL media-key fields.
//
// This file fixes the historical gap programmatically. WhatsApp's history-sync
// protocol delivers the same waE2E.Message protos that arrive via live receive,
// inside HistorySyncMsg wrappers attached to Conversation entries. Processing
// those events lets us backfill media-key fields without flipping the global
// AutoDownloadMedia flag, without asking the user to manually export a chat,
// and without storing duplicate media bytes anywhere.
//
// Two halves:
//
//   1. processHistorySyncEvent — invoked from the live event handler when
//      whatsmeow delivers a *events.HistorySync. Walks every Conversation's
//      messages, extracts media-key fields, and runs an UPDATE that only
//      writes when the existing row's media_key is NULL (so we don't clobber
//      good values with stale ones).
//
//   2. RequestChatHistory — finds the oldest message we have for a chat and
//      sends a peer HistorySyncOnDemandRequest asking WhatsApp for `count`
//      messages immediately before that one. WhatsApp delivers the response
//      asynchronously over the events.HistorySync stream, which #1 picks up.
//
// Net effect: a single POST /api/admin/request-history call against a chat
// triggers the backfill, and the receipts pipeline (or any other consumer)
// can immediately decrypt the historical media via the existing
// /api/media/download endpoint.

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// extractFromMessage is the inner-type variant of extractDownloadableFields.
// Live receive (events.Message) wraps the proto in evt.Message; HistorySync
// delivery wraps it in HistorySyncMsg.GetMessage().GetMessage(). Both reach
// the same *waE2E.Message, so both paths share this helper.
func extractFromMessage(m *waE2E.Message) (mediaFields, bool) {
	m = unwrapMessage(m)
	if m == nil {
		return mediaFields{}, false
	}
	if mm := m.GetImageMessage(); mm != nil {
		return fieldsFrom(mm), true
	}
	if mm := m.GetVideoMessage(); mm != nil {
		return fieldsFrom(mm), true
	}
	if mm := m.GetDocumentMessage(); mm != nil {
		return fieldsFrom(mm), true
	}
	if mm := m.GetAudioMessage(); mm != nil {
		return fieldsFrom(mm), true
	}
	if mm := m.GetStickerMessage(); mm != nil {
		return fieldsFrom(mm), true
	}
	return mediaFields{}, false
}

// processHistorySyncEvent persists messages WhatsApp re-delivers via history
// sync. Earlier versions only updated media fields on rows that already
// existed, which meant a message missed by the live event path stayed missing
// forever. It also meant a legacy row stored as an empty "system" message
// could never be repaired when a newer decoder understood its wrapper.
//
// ParseWebMessage is whatsmeow's supported conversion from history-sync
// WebMessageInfo objects to the same events.Message shape used by live receive.
// persistHistoryMessage then inserts, repairs or enriches the row idempotently.
func (b *Bridge) processHistorySyncEvent(evt *events.HistorySync) {
	if evt == nil || evt.Data == nil {
		return
	}
	chunk := evt.Data
	convs := chunk.GetConversations()
	if len(convs) == 0 {
		return
	}

	persisted := 0
	scanned := 0
	for _, conv := range convs {
		log.Printf("history_sync: conversation %s has %d messages", conv.GetID(), len(conv.GetMessages()))
		chatJID, err := types.ParseJID(conv.GetID())
		if err != nil {
			log.Printf("history_sync: invalid conversation JID %q: %v", conv.GetID(), err)
			continue
		}
		for _, hsMsg := range conv.GetMessages() {
			scanned++
			wm := hsMsg.GetMessage()
			if wm == nil {
				continue
			}
			parsed, err := b.client.ParseWebMessage(chatJID, wm)
			if err != nil {
				log.Printf("history_sync: parse message %s failed: %v", wm.GetKey().GetID(), err)
				continue
			}
			changed, err := b.persistHistoryMessage(parsed, conv.GetName())
			if err != nil {
				log.Printf("history_sync: persist %s failed: %v", parsed.Info.ID, err)
			} else if changed {
				persisted++
			}
		}
	}
	log.Printf("history_sync: scanned %d msgs across %d conversations (progress=%d), inserted or repaired %d rows",
		scanned, len(convs), chunk.GetProgress(), persisted)
}

// persistHistoryMessage stores one parsed history-sync message without live
// receive side effects such as auto-transcription. Existing readable content
// wins. An empty legacy system row or an unsupported marker may be repaired
// when the re-delivered message is now decodable. Media fields are filled only
// when absent, so overlapping history chunks are safe.
func (b *Bridge) persistHistoryMessage(evt *events.Message, chatName string) (bool, error) {
	if evt == nil || evt.Message == nil || evt.Info.ID == "" || evt.Info.Chat.IsEmpty() {
		return false, nil
	}

	chatJID := evt.Info.Chat.String()
	senderJID := evt.Info.Sender.String()
	ts := evt.Info.Timestamp.Unix()
	content, msgType := extractContent(evt)
	normalized := Normalize(content)
	scrubbed, flags := Scrub(content)
	senderDisplay := evt.Info.PushName
	if senderDisplay == "" {
		senderDisplay = evt.Info.Sender.User
	}
	if chatName == "" && !evt.Info.IsGroup {
		chatName = senderDisplay
	}

	_, err := b.db.Exec(`
		INSERT INTO chats (
			jid, chat_type, name, normalized_name, created_at, updated_at,
			last_message_id, last_message_time, last_message_preview
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			name = COALESCE(NULLIF(excluded.name, ''), chats.name),
			normalized_name = CASE
				WHEN excluded.name <> '' THEN excluded.normalized_name
				ELSE chats.normalized_name
			END,
			last_message_id = CASE
				WHEN chats.last_message_time IS NULL OR excluded.last_message_time > chats.last_message_time
				THEN excluded.last_message_id ELSE chats.last_message_id
			END,
			last_message_time = CASE
				WHEN chats.last_message_time IS NULL OR excluded.last_message_time > chats.last_message_time
				THEN excluded.last_message_time ELSE chats.last_message_time
			END,
			last_message_preview = CASE
				WHEN chats.last_message_time IS NULL OR excluded.last_message_time > chats.last_message_time
				THEN excluded.last_message_preview ELSE chats.last_message_preview
			END,
			updated_at = MAX(chats.updated_at, excluded.updated_at)
	`, chatJID, chatTypeFromJID(evt.Info.Chat), chatName, Normalize(chatName),
		ts, ts, evt.Info.ID, ts, truncate(content, 120))
	if err != nil {
		return false, fmt.Errorf("upsert chat: %w", err)
	}

	mfields, _ := extractDownloadableFields(evt)
	res, err := b.db.Exec(`
		INSERT INTO messages (
			id, chat_jid, sender_jid, sender_display, timestamp, type,
			content_text, content_normalized, is_from_me, scrubbed_text,
			scrub_flags_json, media_key, media_direct_path, media_url,
			media_enc_sha256, media_sha256, media_file_length,
			media_key_timestamp, media_mime
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			sender_jid = COALESCE(NULLIF(messages.sender_jid, ''), excluded.sender_jid),
			sender_display = COALESCE(NULLIF(messages.sender_display, ''), excluded.sender_display),
			type = CASE
				WHEN (
					COALESCE(messages.content_text, '') = ''
					OR messages.content_text LIKE '[unsupported: %]'
				)
				AND excluded.content_text <> ''
				AND excluded.content_text NOT LIKE '[unsupported: %]'
				THEN excluded.type ELSE messages.type
			END,
			content_text = CASE
				WHEN (
					COALESCE(messages.content_text, '') = ''
					OR messages.content_text LIKE '[unsupported: %]'
				)
				AND excluded.content_text <> ''
				AND excluded.content_text NOT LIKE '[unsupported: %]'
				THEN excluded.content_text ELSE messages.content_text
			END,
			content_normalized = CASE
				WHEN (
					COALESCE(messages.content_text, '') = ''
					OR messages.content_text LIKE '[unsupported: %]'
				)
				AND excluded.content_text <> ''
				AND excluded.content_text NOT LIKE '[unsupported: %]'
				THEN excluded.content_normalized ELSE messages.content_normalized
			END,
			scrubbed_text = CASE
				WHEN (
					COALESCE(messages.content_text, '') = ''
					OR messages.content_text LIKE '[unsupported: %]'
				)
				AND excluded.content_text <> ''
				AND excluded.content_text NOT LIKE '[unsupported: %]'
				THEN excluded.scrubbed_text ELSE messages.scrubbed_text
			END,
			scrub_flags_json = CASE
				WHEN (
					COALESCE(messages.content_text, '') = ''
					OR messages.content_text LIKE '[unsupported: %]'
				)
				AND excluded.content_text <> ''
				AND excluded.content_text NOT LIKE '[unsupported: %]'
				THEN excluded.scrub_flags_json ELSE messages.scrub_flags_json
			END,
			media_key = COALESCE(messages.media_key, excluded.media_key),
			media_direct_path = COALESCE(messages.media_direct_path, excluded.media_direct_path),
			media_url = COALESCE(messages.media_url, excluded.media_url),
			media_enc_sha256 = COALESCE(messages.media_enc_sha256, excluded.media_enc_sha256),
			media_sha256 = COALESCE(messages.media_sha256, excluded.media_sha256),
			media_file_length = COALESCE(messages.media_file_length, excluded.media_file_length),
			media_key_timestamp = COALESCE(messages.media_key_timestamp, excluded.media_key_timestamp),
			media_mime = COALESCE(messages.media_mime, excluded.media_mime)
		WHERE
			(
				(
					COALESCE(messages.content_text, '') = ''
					OR messages.content_text LIKE '[unsupported: %]'
				)
				AND excluded.content_text <> ''
				AND excluded.content_text NOT LIKE '[unsupported: %]'
			)
			OR (COALESCE(messages.sender_jid, '') = '' AND excluded.sender_jid <> '')
			OR (COALESCE(messages.sender_display, '') = '' AND excluded.sender_display <> '')
			OR (messages.media_key IS NULL AND excluded.media_key IS NOT NULL)
			OR (messages.media_direct_path IS NULL AND excluded.media_direct_path IS NOT NULL)
			OR (messages.media_url IS NULL AND excluded.media_url IS NOT NULL)
			OR (messages.media_enc_sha256 IS NULL AND excluded.media_enc_sha256 IS NOT NULL)
			OR (messages.media_sha256 IS NULL AND excluded.media_sha256 IS NOT NULL)
			OR (messages.media_file_length IS NULL AND excluded.media_file_length IS NOT NULL)
			OR (messages.media_key_timestamp IS NULL AND excluded.media_key_timestamp IS NOT NULL)
			OR (messages.media_mime IS NULL AND excluded.media_mime IS NOT NULL)
	`, evt.Info.ID, chatJID, senderJID, senderDisplay, ts, msgType,
		content, normalized, boolToInt(evt.Info.IsFromMe), scrubbed,
		ScrubFlagsJSON(flags), mfields.MediaKey, mfields.MediaDirectPath,
		mfields.MediaURL, mfields.MediaEncSHA, mfields.MediaSHA,
		mfields.MediaFileLength, mfields.MediaKeyTimestamp, mfields.MediaMime)
	if err != nil {
		return false, fmt.Errorf("upsert message: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("message rows affected: %w", err)
	}
	return rows > 0, nil
}

// RequestChatHistory triggers WhatsApp to deliver `count` messages immediately
// before the oldest message we currently have for `chatJID`. The response
// arrives asynchronously as one or more events.HistorySync events, processed
// by processHistorySyncEvent.
//
// Returns the oldest known message id we anchored on, plus the SendResponse
// from whatsmeow so the operator can correlate.
//
// If no messages exist for the chat yet, returns an error — there's nothing
// to anchor the request on. (For brand-new chats, just wait for live receive.)
func (b *Bridge) RequestChatHistory(ctx context.Context, chatJID string, count int) (anchorID string, resp whatsmeow.SendResponse, err error) {
	if !b.IsConnected() {
		err = errors.New("bridge not connected; cannot request history")
		return
	}
	if count <= 0 {
		count = 50
	}
	if count > 200 {
		count = 200
	}

	// Find the NEWEST message we have for this chat. WhatsApp's
	// HistorySyncOnDemandRequest returns the `count` messages immediately
	// BEFORE the given anchor — so anchoring on the newest gives us the
	// historical chunk we already have rows for (but where media-key
	// fields are NULL because they weren't persisted at receive time).
	// WhatsApp re-delivers the full proto including media keys, and
	// processHistorySyncEvent fills them in via COALESCE.
	//
	// Earlier mistake: anchoring on the OLDEST message asks for pre-history
	// (messages before the chat started), which always returns zero results.
	var (
		msgID    string
		ts       int64
		isFromMe int
	)
	err = b.db.QueryRowContext(ctx, `
		SELECT id, timestamp, is_from_me
		FROM messages
		WHERE chat_jid = ?
		ORDER BY timestamp DESC
		LIMIT 1
	`, chatJID).Scan(&msgID, &ts, &isFromMe)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("no existing messages for chat %s; cannot anchor history request", chatJID)
			return
		}
		err = fmt.Errorf("query oldest message: %w", err)
		return
	}
	anchorID = msgID

	chat, parseErr := types.ParseJID(chatJID)
	if parseErr != nil {
		err = fmt.Errorf("invalid chat_jid: %w", parseErr)
		return
	}

	mi := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     chat,
			IsFromMe: isFromMe == 1,
		},
		ID:        msgID,
		Timestamp: time.Unix(ts, 0),
	}
	reqMsg := b.client.BuildHistorySyncRequest(mi, count)

	// Self-peer send. The HistorySyncOnDemandRequest is a peer-data-operation
	// message addressed to our own device; WhatsApp interprets it server-side
	// and replies via the history-sync stream. Setting Peer=true on the
	// SendRequestExtra is required for whatsmeow to route as a peer message.
	ownJID := b.client.Store.ID
	if ownJID == nil {
		err = errors.New("bridge has no device id; cannot send peer message")
		return
	}
	resp, err = b.client.SendMessage(ctx, ownJID.ToNonAD(), reqMsg, whatsmeow.SendRequestExtra{Peer: true})
	if err != nil {
		err = fmt.Errorf("send history-sync request: %w", err)
		return
	}
	log.Printf("history_sync: requested %d messages for %s before %s (ts=%d)",
		count, chatJID, msgID, ts)
	return
}
