package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Server is the HTTP REST API the Python MCP server consumes.
// Runs on the loopback interface only (enforced in config.Validate()).
type Server struct {
	cfg        *Config
	db         *sql.DB
	bridge     *Bridge
	backfiller *TranscriptBackfiller
	abSyncer   *AddressBookSyncer
	mux        *http.ServeMux
	server     *http.Server
}

func NewServer(cfg *Config, db *sql.DB, bridge *Bridge, backfiller *TranscriptBackfiller, abSyncer *AddressBookSyncer) *Server {
	s := &Server{cfg: cfg, db: db, bridge: bridge, backfiller: backfiller, abSyncer: abSyncer, mux: http.NewServeMux()}
	s.registerRoutes()
	s.server = &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.BridgeHost, cfg.BridgePort),
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return s
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthcheck", s.handleHealthcheck)
	s.mux.HandleFunc("GET /api/status", s.handleStatus)

	// Headless auth surface: lets a supervisor (Mycelium Studio, a wrapper
	// script, curl) drive first-run pairing and post-logout recovery without
	// scraping terminal QR art. All additive; the terminal QR keeps working.
	s.mux.HandleFunc("GET /api/auth/qr", s.handleAuthQR)
	s.mux.HandleFunc("POST /api/auth/pair-phone", s.handlePairPhone)
	s.mux.HandleFunc("POST /api/auth/reconnect", s.handleAuthReconnect)

	s.mux.HandleFunc("GET /api/chats", s.handleListChats)
	s.mux.HandleFunc("GET /api/messages", s.handleListMessages)
	s.mux.HandleFunc("GET /api/contacts/search", s.handleSearchContacts)
	s.mux.HandleFunc("GET /api/groups", s.handleListGroups)

	s.mux.HandleFunc("POST /api/sends", s.handleCreateDraft)
	s.mux.HandleFunc("POST /api/sends/{draft_id}/confirm", s.handleConfirmSend)

	s.mux.HandleFunc("POST /api/presence/mark_read", s.handleMarkRead)
	s.mux.HandleFunc("POST /api/presence/typing", s.handleTyping)
	s.mux.HandleFunc("POST /api/presence/online", s.handleOnline)

	s.mux.HandleFunc("POST /api/admin/backfill-transcripts", s.handleBackfillTranscripts)

	// On-demand address-book resync. The startup pass already runs, but the
	// operator adds and renames contacts on their phone all day and should not
	// have to restart the bridge to see them. See address_book.go.
	s.mux.HandleFunc("POST /api/admin/sync-address-book", s.handleSyncAddressBook)

	// On-demand media download. Lets the receipts pipeline (and any other
	// Python consumer) materialize a single message's bytes without
	// flipping the global WHATSAPP_AUTO_DOWNLOAD_MEDIA flag.
	s.mux.HandleFunc("POST /api/media/download", s.handleDownloadMedia)

	// On-demand history-sync request. Asks WhatsApp for older messages in
	// a chat so processHistorySyncEvent can backfill media-key fields.
	// Recovers historical media for messages received before the
	// media-key-on-all-types patch.
	s.mux.HandleFunc("POST /api/admin/request-history", s.handleRequestHistory)
}

// handleRequestHistory triggers a peer HistorySyncOnDemandRequest for a chat.
// WhatsApp delivers the response asynchronously over the history-sync stream;
// this endpoint returns as soon as the request is sent.
func (s *Server) handleRequestHistory(w http.ResponseWriter, r *http.Request) {
	type req struct {
		ChatJID string `json:"chat_jid"`
		Count   int    `json:"count"`
	}
	var body req
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid JSON body"})
		return
	}
	if body.ChatJID == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "chat_jid required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	anchorID, resp, err := s.bridge.RequestChatHistory(ctx, body.ChatJID, body.Count)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{
			Error:   "history request failed",
			Details: err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"chat_jid":         body.ChatJID,
		"anchor_message":   anchorID,
		"requested_count":  body.Count,
		"sent_message_id":  resp.ID,
		"sent_at_unix":     resp.Timestamp.Unix(),
		"hint":             "WhatsApp delivers the response asynchronously over the history-sync stream. Watch ~/Library/Logs/whatsapp-bridge.stdout.log for 'history_sync: backfilled media-key for N rows' lines, then re-run any consumers that need the historical media (e.g. POST /api/media/download for individual receipts).",
	})
}

func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return err
	}
	// Announce the bound port for supervisors. With WHATSAPP_BRIDGE_PORT=0
	// the OS picks a free port (multi-instance installs); the one greppable
	// stdout line + the sidecar file are how they learn it.
	port := ln.Addr().(*net.TCPAddr).Port
	log.Printf("BRIDGE_LISTENING port=%d", port)
	s.writePortFile(port)
	err = s.server.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// writePortFile drops the bound port next to the database so a supervisor
// can discover it without parsing stdout. Best-effort; never fatal.
func (s *Server) writePortFile(port int) {
	path := filepath.Join(filepath.Dir(s.cfg.DBPath), "bridge.port")
	if err := os.WriteFile(path, []byte(strconv.Itoa(port)), 0o600); err != nil {
		log.Printf("port file write failed (non-fatal): %v", err)
	}
}

func (s *Server) Shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.server.Shutdown(ctx)
}

// --- handlers --------------------------------------------------------------

type healthcheckResponse struct {
	Status         string         `json:"status"`
	Version        string         `json:"version"`
	DBEncrypted    bool           `json:"db_encrypted"`
	SchemaVer      int            `json:"schema_version"`
	Timestamp      int64          `json:"timestamp"`
	Transcription  map[string]any `json:"transcription,omitempty"`
	AliasCoverage  AliasCoverage  `json:"alias_coverage"`
	AddressBook    AddressBookCoverage `json:"address_book"`
}

func (s *Server) handleHealthcheck(w http.ResponseWriter, r *http.Request) {
	var schemaVer int
	_ = s.db.QueryRowContext(r.Context(), "SELECT MAX(version) FROM schema_version").Scan(&schemaVer)

	// Transcription health: surface the actual data points an operator
	// needs to know whether voice notes are flowing through. Hides nothing.
	tx := map[string]any{
		"backend":     s.cfg.WhisperBackend,
		"language":    s.cfg.WhisperLanguage,
		"model_path":  s.cfg.WhisperModelPath,
		"bin_path":    s.cfg.WhisperBinPath,
	}
	var pending int
	_ = s.db.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM messages WHERE type IN ('voice','audio') AND voice_note_transcript IS NULL AND media_key IS NOT NULL`,
	).Scan(&pending)
	tx["pending_with_keys"] = pending

	var orphans int
	_ = s.db.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM messages WHERE type IN ('voice','audio') AND voice_note_transcript IS NULL AND media_key IS NULL`,
	).Scan(&orphans)
	tx["orphan_no_keys"] = orphans

	var lastTranscript int64
	_ = s.db.QueryRowContext(r.Context(),
		`SELECT COALESCE(MAX(voice_note_transcript_at), 0) FROM messages WHERE voice_note_transcript IS NOT NULL`,
	).Scan(&lastTranscript)
	tx["last_transcript_at"] = lastTranscript

	if s.backfiller != nil {
		for k, v := range s.backfiller.Stats() {
			tx["sweeper_"+k] = v
		}
	}

	// Alias coverage. SuspiciousLIDPhones > 0 means the recurring-class bug
	// is present in the data: at least one @lid contact has its `phone`
	// column populated with the LID number itself (the legacy ingestion
	// pattern). Operators can spot regressions immediately from healthcheck.
	cov, covErr := computeAliasCoverage(r.Context(), s.db)
	if covErr != nil {
		log.Printf("healthcheck: alias coverage query failed: %v", covErr)
	}

	// Address-book coverage. contacts_with_address_book_name is the number of
	// contacts findable by the name the operator knows them by rather than the
	// name the contact chose. A zero here with source_present=true means the
	// sync has not run or failed, and name searches will under-report.
	abCov, abErr := computeAddressBookCoverage(r.Context(), s.db, s.cfg.AddressBookPath)
	if abErr != nil {
		log.Printf("healthcheck: address book coverage query failed: %v", abErr)
	}
	if s.abSyncer != nil {
		abCov.Syncer = s.abSyncer.Stats()
	}

	writeJSON(w, http.StatusOK, healthcheckResponse{
		Status:        "ok",
		Version:       "0.3.0",
		DBEncrypted:   s.cfg.EncryptDB,
		SchemaVer:     schemaVer,
		Timestamp:     time.Now().Unix(),
		Transcription: tx,
		AliasCoverage: cov,
		AddressBook:   abCov,
	})
}

// handleBackfillTranscripts fires one immediate sweep. Returns the count
// enqueued. The periodic sweeper continues to run on its own cadence;
// this is purely an on-demand trigger (e.g. operator just received voice
// notes during an outage and wants them transcribed now).
func (s *Server) handleBackfillTranscripts(w http.ResponseWriter, r *http.Request) {
	if s.backfiller == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "backfiller not configured"})
		return
	}
	n, err := s.backfiller.SweepOnce(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "sweep failed", Details: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enqueued":  n,
		"timestamp": time.Now().Unix(),
	})
}

// handleSyncAddressBook re-reads the local WhatsApp address book and refreshes
// contacts.address_book_name plus the alias edges each row implies. Synchronous:
// the pass is a few hundred rows against a snapshot copy and finishes in
// milliseconds, so the caller gets real counts instead of "started".
func (s *Server) handleSyncAddressBook(w http.ResponseWriter, r *http.Request) {
	// Route through the syncer when there is one, so a manual trigger updates
	// the same stats the periodic pass does and healthcheck stays truthful.
	var (
		res AddressBookSyncResult
		err error
	)
	if s.abSyncer != nil {
		res, err = s.abSyncer.SyncNow(r.Context())
	} else {
		res, err = SyncAddressBook(r.Context(), s.db, s.cfg.AddressBookPath)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "address book sync failed", Details: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type statusResponse struct {
	Connected         bool   `json:"connected"`
	Authenticated     bool   `json:"authenticated"`
	DeviceJID         string `json:"device_jid,omitempty"`
	LastSyncTime      int64  `json:"last_sync_time,omitempty"`
	WhisperBackend    string `json:"whisper_backend"`
	VaultCRMEnabled   bool   `json:"vault_crm_enabled"`
	CaptureCalls      bool   `json:"capture_calls"`
	AutoDownloadMedia bool   `json:"auto_download_media"`

	// Auth lifecycle (additive; see auth.go). auth_state values:
	// unauthenticated | qr_pending | pairing_pending | paired | logged_out | timed_out
	AuthState          string `json:"auth_state"`
	QRExpiresAt        int64  `json:"qr_expires_at,omitempty"`
	PairingCodePending bool   `json:"pairing_code_pending,omitempty"`
	LoggedOutReason    string `json:"logged_out_reason,omitempty"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	connected, authed, deviceJID, lastSync := s.bridge.Status()
	snap := s.bridge.AuthSnapshot()
	resp := statusResponse{
		Connected:          connected,
		Authenticated:      authed,
		DeviceJID:          deviceJID,
		LastSyncTime:       lastSync,
		WhisperBackend:     s.cfg.WhisperBackend,
		VaultCRMEnabled:    s.cfg.VaultCRMPath != "",
		CaptureCalls:       s.cfg.CaptureCalls,
		AutoDownloadMedia:  s.cfg.AutoDownloadMedia,
		AuthState:          string(snap.State),
		PairingCodePending: snap.PairingCode != "",
		LoggedOutReason:    snap.LoggedOutReason,
	}
	if !snap.QRExpiresAt.IsZero() && snap.QRCode != "" {
		resp.QRExpiresAt = snap.QRExpiresAt.Unix()
	}
	writeJSON(w, http.StatusOK, resp)
}

// bridgeStateBrief rides along on read responses so a consumer can tell
// live data from a stale cache: the read endpoints serve SQLite even when
// the WhatsApp session is logged out, which used to be indistinguishable
// from a healthy sync.
type bridgeStateBrief struct {
	Connected     bool   `json:"connected"`
	Authenticated bool   `json:"authenticated"`
	AuthState     string `json:"auth_state"`
}

func (s *Server) currentBridgeState() *bridgeStateBrief {
	connected, authed, _, _ := s.bridge.Status()
	snap := s.bridge.AuthSnapshot()
	return &bridgeStateBrief{Connected: connected, Authenticated: authed, AuthState: string(snap.State)}
}

func (s *Server) handleAuthQR(w http.ResponseWriter, r *http.Request) {
	snap := s.bridge.AuthSnapshot()
	if snap.QRCode == "" {
		writeJSON(w, http.StatusConflict, errorResponse{
			Error:   "no_active_qr_code",
			Details: fmt.Sprintf("auth_state is %q; POST /api/auth/reconnect to start pairing", snap.State),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"qr_code":    snap.QRCode,
		"expires_at": snap.QRExpiresAt.Unix(),
		"state":      string(snap.State),
	})
}

func (s *Server) handlePairPhone(w http.ResponseWriter, r *http.Request) {
	type req struct {
		PhoneNumber string `json:"phone_number"`
	}
	var body req
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid JSON body"})
		return
	}
	if body.PhoneNumber == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "phone_number required", Details: "international format, e.g. +15551234567"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	code, err := s.bridge.RequestPairingCode(ctx, body.PhoneNumber)
	if err != nil {
		writeJSON(w, http.StatusConflict, errorResponse{Error: "pairing_code_unavailable", Details: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pairing_code": code,
		"formatted":    FormatPairingCode(code),
		"state":        string(AuthStatePairingPending),
		"hint":         "On the phone: WhatsApp > Settings > Linked Devices > Link a Device > 'Link with phone number instead', then type the code. Works on Android and iOS.",
	})
}

func (s *Server) handleAuthReconnect(w http.ResponseWriter, r *http.Request) {
	snap, err := s.bridge.Reconnect(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, errorResponse{Error: "reconnect_failed", Details: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"auth_state": string(snap.State)})
}

type chatRow struct {
	JID              string `json:"jid"`
	ChatType         string `json:"chat_type"`
	// Name is the resolved display name: the operator's address-book name when
	// one is known, otherwise the stored chats.name. The stored name is written
	// from whichever pushname the last message carried, which on a direct chat
	// is frequently the operator's own name — so preferring the address book
	// here is what stops list_chats showing a wall of "Wynand".
	Name             string `json:"name"`
	AddressBookName  string `json:"address_book_name,omitempty"`
	LastMessageTime  int64  `json:"last_message_time"`
	LastMessagePreview string `json:"last_message_preview"`
	UnreadCount      int    `json:"unread_count"`
}

type chatListResponse struct {
	Chats       []chatRow         `json:"chats"`
	Count       int               `json:"count"`
	BridgeState *bridgeStateBrief `json:"_bridge_state,omitempty"`
}

func (s *Server) handleListChats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := parseIntDefault(q.Get("limit"), 20)
	if limit > 200 {
		limit = 200
	}
	offset := parseIntDefault(q.Get("offset"), 0)
	unreadOnly := q.Get("unread_only") == "true"

	// LEFT JOIN, not a subquery: a chat with no contacts row (groups, and any
	// direct chat the address book has never seen) must still be returned, just
	// with an empty address_book_name.
	sqlStr := `SELECT c.jid, c.chat_type, COALESCE(NULLIF(ct.address_book_name, ''), c.name, ''), COALESCE(ct.address_book_name, ''), COALESCE(c.last_message_time, 0), COALESCE(c.last_message_preview, ''), c.unread_count
	           FROM chats c
	           LEFT JOIN contacts ct ON ct.jid = c.jid`
	args := []any{}
	if unreadOnly {
		sqlStr += ` WHERE c.unread_count > 0`
	}
	sqlStr += ` ORDER BY c.last_message_time DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(r.Context(), sqlStr, args...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "query failed", Details: err.Error()})
		return
	}
	defer rows.Close()

	out := chatListResponse{Chats: []chatRow{}}
	for rows.Next() {
		var c chatRow
		if err := rows.Scan(&c.JID, &c.ChatType, &c.Name, &c.AddressBookName, &c.LastMessageTime, &c.LastMessagePreview, &c.UnreadCount); err != nil {
			continue
		}
		out.Chats = append(out.Chats, c)
	}
	out.Count = len(out.Chats)
	out.BridgeState = s.currentBridgeState()
	writeJSON(w, http.StatusOK, out)
}

type messageRow struct {
	ID             string  `json:"id"`
	ChatJID        string  `json:"chat_jid"`
	SenderJID      string  `json:"sender_jid"`
	SenderDisplay  string  `json:"sender_display"`
	Timestamp      int64   `json:"timestamp"`
	Type           string  `json:"type"`
	ContentText    string  `json:"content_text"`
	IsFromMe       bool    `json:"is_from_me"`
	Transcript     *string `json:"voice_note_transcript,omitempty"`
	QuotedID       string  `json:"quoted_message_id,omitempty"`
}

type messageListResponse struct {
	Messages    []messageRow      `json:"messages"`
	Count       int               `json:"count"`
	Chat        *chatRow          `json:"chat,omitempty"`
	MergedJIDs  []string          `json:"merged_jids,omitempty"`
	BridgeState *bridgeStateBrief `json:"_bridge_state,omitempty"`
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	chatJID := q.Get("chat_jid")
	before := q.Get("before")
	if chatJID == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "chat_jid required"})
		return
	}
	limit := parseIntDefault(q.Get("limit"), 20)
	if limit > 500 {
		limit = 500
	}

	// Expand the requested JID through jid_aliases so a query for either the
	// LID form or the @s.whatsapp.net form returns the merged history.
	// Without this, a contact whose recent traffic moved to LID looks silent
	// when queried by their legacy phone JID.
	allJIDs, err := resolveAliases(r.Context(), s.db, chatJID)
	if err != nil {
		log.Printf("handleListMessages: alias resolve failed (continuing with single jid): %v", err)
		allJIDs = []string{chatJID}
	}

	// Pick the chat row to return: prefer the alias whose chats row has the
	// most recent activity, so callers get a sensible "current" name + preview.
	var chat chatRow
	{
		args := jidsToArgs(allJIDs)
		// Same address-book-first naming as handleListChats; a merged history
		// returned under a chat labelled with the operator's own name is the
		// exact confusion this whole path exists to remove.
		query := fmt.Sprintf(`
			SELECT c.jid, c.chat_type, COALESCE(NULLIF(ct.address_book_name, ''), c.name, ''),
			       COALESCE(ct.address_book_name, ''), COALESCE(c.last_message_time, 0),
			       COALESCE(c.last_message_preview, ''), c.unread_count
			FROM chats c
			LEFT JOIN contacts ct ON ct.jid = c.jid
			WHERE c.jid IN (%s)
			ORDER BY c.last_message_time DESC
			LIMIT 1
		`, inClausePlaceholders(len(allJIDs)))
		_ = s.db.QueryRowContext(r.Context(), query, args...).Scan(
			&chat.JID, &chat.ChatType, &chat.Name, &chat.AddressBookName, &chat.LastMessageTime, &chat.LastMessagePreview, &chat.UnreadCount,
		)
	}

	args := jidsToArgs(allJIDs)
	query := fmt.Sprintf(`
		SELECT id, chat_jid, COALESCE(sender_jid, ''), COALESCE(sender_display, ''), timestamp, type,
		       COALESCE(scrubbed_text, COALESCE(content_text, '')),
		       is_from_me, voice_note_transcript, COALESCE(quoted_message_id, '')
		FROM messages
		WHERE chat_jid IN (%s)
	`, inClausePlaceholders(len(allJIDs)))

	// `before` is a message ID, as exposed by the Python MCP tool. Resolve it
	// to a timestamp and use the pair (timestamp, id) as a stable keyset
	// cursor. Ordering by timestamp alone is ambiguous when several messages
	// share a second, which can otherwise duplicate or skip rows between pages.
	if before != "" {
		anchorArgs := append(jidsToArgs(allJIDs), before)
		var beforeTimestamp int64
		anchorQuery := fmt.Sprintf(`
			SELECT timestamp
			FROM messages
			WHERE chat_jid IN (%s) AND id = ?
		`, inClausePlaceholders(len(allJIDs)))
		err := s.db.QueryRowContext(r.Context(), anchorQuery, anchorArgs...).Scan(&beforeTimestamp)
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: "before message not found for chat"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "cursor lookup failed", Details: err.Error()})
			return
		}
		query += ` AND (timestamp < ? OR (timestamp = ? AND id < ?))`
		args = append(args, beforeTimestamp, beforeTimestamp, before)
	}
	query += ` ORDER BY timestamp DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "query failed", Details: err.Error()})
		return
	}
	defer rows.Close()

	out := messageListResponse{Messages: []messageRow{}}
	for rows.Next() {
		var m messageRow
		var fromMe int
		if err := rows.Scan(&m.ID, &m.ChatJID, &m.SenderJID, &m.SenderDisplay, &m.Timestamp, &m.Type,
			&m.ContentText, &fromMe, &m.Transcript, &m.QuotedID); err != nil {
			continue
		}
		m.IsFromMe = fromMe == 1
		out.Messages = append(out.Messages, m)
	}
	out.Count = len(out.Messages)
	if chat.JID != "" {
		out.Chat = &chat
	}
	if len(allJIDs) > 1 {
		out.MergedJIDs = allJIDs
	}
	out.BridgeState = s.currentBridgeState()
	writeJSON(w, http.StatusOK, out)
}

type contactRow struct {
	JID            string   `json:"jid"`
	LID            string   `json:"lid,omitempty"`
	Phone          string   `json:"phone,omitempty"`
	PushName       string   `json:"push_name"`
	VerifiedName   string   `json:"verified_name,omitempty"`
	// AddressBookName is the name the OPERATOR filed this contact under, from
	// the local WhatsApp address book. Unlike push_name it is not chosen by the
	// contact and is not overwritten by inbound messages. See address_book.go.
	AddressBookName string  `json:"address_book_name,omitempty"`
	// DisplayName is the one name a caller should show. Address-book name wins,
	// then the Business verified name, then the contact's own pushname, then
	// the bare phone number. Callers that render push_name directly will show
	// the contact's self-chosen name even when a better one is known.
	DisplayName    string   `json:"display_name"`
	IsBusiness     bool     `json:"is_business"`
	Aliases        []string `json:"aliases,omitempty"` // other JIDs known to refer to the same human
}

// displayName picks the best available name for a contact. Kept as a function
// rather than a SQL COALESCE so both the search path and loadContactRow apply
// exactly the same precedence.
func (c *contactRow) fillDisplayName() {
	switch {
	case c.AddressBookName != "":
		c.DisplayName = c.AddressBookName
	case c.VerifiedName != "":
		c.DisplayName = c.VerifiedName
	case c.PushName != "":
		c.DisplayName = c.PushName
	default:
		c.DisplayName = c.Phone
	}
}

type contactListResponse struct {
	Contacts    []contactRow      `json:"contacts"`
	Count       int               `json:"count"`
	BridgeState *bridgeStateBrief `json:"_bridge_state,omitempty"`
}

func (s *Server) handleSearchContacts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := q.Get("q")
	limit := parseIntDefault(q.Get("limit"), 10)
	if limit > 100 {
		limit = 100
	}

	if query == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "q parameter required"})
		return
	}
	norm := Normalize(query)

	// Initial match by name/phone/lid. We then expand each match through
	// jid_aliases so callers see every JID known to refer to the same human
	// (LID + phone-JID forms). Without this, a name search returns only the
	// row whose stored push_name happens to match exactly, hiding the alias.
	//
	// address_book_normalized is matched FIRST and ordered ahead of everything
	// else: it holds the name the operator filed the contact under, whereas
	// normalized_name is derived from the contact's own pushname. Searching
	// only the latter is why a contact could be present with years of history
	// and still return zero matches by name.
	like := "%" + norm + "%"
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT jid, COALESCE(lid, ''), COALESCE(phone, ''), COALESCE(push_name, ''), COALESCE(verified_name, ''), COALESCE(address_book_name, ''), is_business
		FROM contacts
		WHERE address_book_normalized LIKE ? OR normalized_name LIKE ? OR phone LIKE ? OR lid LIKE ?
		ORDER BY (address_book_normalized LIKE ?) DESC, updated_at DESC
		LIMIT ?
	`, like, like, "%"+query+"%", "%"+query+"%", like, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "query failed", Details: err.Error()})
		return
	}

	// Buffer initial matches; we'll expand and dedupe before responding.
	type match struct {
		c    contactRow
		isBiz int
	}
	var matches []match
	for rows.Next() {
		var m match
		if err := rows.Scan(&m.c.JID, &m.c.LID, &m.c.Phone, &m.c.PushName, &m.c.VerifiedName, &m.c.AddressBookName, &m.isBiz); err != nil {
			continue
		}
		m.c.IsBusiness = m.isBiz == 1
		m.c.fillDisplayName()
		matches = append(matches, m)
	}
	rows.Close()

	// Expand: for each match, gather aliases and pull any contact rows we
	// don't already have. Dedupe by JID.
	seen := map[string]bool{}
	out := contactListResponse{Contacts: []contactRow{}}

	for _, m := range matches {
		if seen[m.c.JID] {
			continue
		}
		aliases, _ := resolveAliases(r.Context(), s.db, m.c.JID)
		// First slot in resolveAliases is the JID itself; the rest are aliases.
		if len(aliases) > 1 {
			m.c.Aliases = aliases[1:]
		}
		seen[m.c.JID] = true
		out.Contacts = append(out.Contacts, m.c)

		// Also surface alias rows as separate contacts so callers can list_messages
		// against either form. They carry the original-row's aliases inverted.
		for _, alt := range aliases[1:] {
			if seen[alt] {
				continue
			}
			altRow, ok := loadContactRow(r.Context(), s.db, alt)
			if !ok {
				continue
			}
			altAliases, _ := resolveAliases(r.Context(), s.db, alt)
			if len(altAliases) > 1 {
				altRow.Aliases = altAliases[1:]
			}
			seen[alt] = true
			out.Contacts = append(out.Contacts, altRow)
		}
	}

	out.Count = len(out.Contacts)
	out.BridgeState = s.currentBridgeState()
	writeJSON(w, http.StatusOK, out)
}

// loadContactRow fetches a single contacts row by JID. Returns (row, true)
// when present. Used by handleSearchContacts to surface alias rows that did
// not match the name query directly.
func loadContactRow(ctx context.Context, db *sql.DB, jid string) (contactRow, bool) {
	var c contactRow
	var isBiz int
	err := db.QueryRowContext(ctx, `
		SELECT jid, COALESCE(lid, ''), COALESCE(phone, ''), COALESCE(push_name, ''), COALESCE(verified_name, ''), COALESCE(address_book_name, ''), is_business
		FROM contacts WHERE jid = ?
	`, jid).Scan(&c.JID, &c.LID, &c.Phone, &c.PushName, &c.VerifiedName, &c.AddressBookName, &isBiz)
	if err != nil {
		return c, false
	}
	c.IsBusiness = isBiz == 1
	c.fillDisplayName()
	return c, true
}

// --- helpers ----------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("encode response: %v", err)
	}
}

type errorResponse struct {
	Error   string `json:"error"`
	Details string `json:"details,omitempty"`
}

func notImplemented(w http.ResponseWriter, tool, details string) {
	writeJSON(w, http.StatusNotImplemented, errorResponse{
		Error:   fmt.Sprintf("%s: not implemented in current version", tool),
		Details: details,
	})
}

func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
