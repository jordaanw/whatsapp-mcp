// Operator-facing contact names, sourced from the local WhatsApp address book.
//
// The problem this solves: every name the bridge stored until migration 004 was
// chosen by the CONTACT, not by the operator. `contacts.push_name` is the
// contact's own pushname, `contacts.verified_name` is a Business display name,
// and `chats.name` is written from whichever pushname the last message carried
// — which on a direct chat is very often the operator's own name. Because
// `search_contacts` matched `normalized_name` (derived from push_name), any
// contact whose self-chosen pushname did not contain the name the operator
// knows them by was simply unfindable by name, and a search returning nothing
// looked like evidence of no relationship rather than a blind spot.
//
// The data that fixes it already exists on the machine. WhatsApp Desktop keeps
// its synced address book in ContactsV2.sqlite, table ZWAADDRESSBOOKCONTACT,
// and every row carries the full name TOGETHER WITH both JID forms:
//
//	ZFULLNAME     "Jane Smith"
//	ZLID          107468805898327@lid
//	ZWHATSAPPID   447700900123@s.whatsapp.net
//	ZPHONENUMBER  +447700900123
//
// So one pass over that table does two jobs at once:
//
//  1. Names. Writes ZFULLNAME into `contacts.address_book_name` for BOTH JID
//     forms. Kept in its own column precisely so the live message path, which
//     overwrites push_name on every inbound message, cannot clobber it.
//  2. Aliases. Each row is a first-hand (LID, phone-JID) observation, so it
//     feeds `jid_aliases` directly. That is a much better source than
//     BackfillJIDAliases' whatsmeow LID-store walk, which only knows pairs it
//     happened to observe since the last restart.
//
// Read discipline: the source is a live database belonging to another
// application. We never open it in place. Every read is taken from a snapshot
// copy (main file plus -wal and -shm) in a temp dir that is removed afterwards,
// so WhatsApp Desktop cannot be blocked, corrupted, or written to by us.
//
// Privacy: the resulting name map lives in the bridge's own encrypted store and
// nowhere else. Nothing here writes names to any file outside the bridge DB.

package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// macOSAddressBookPath is where WhatsApp Desktop keeps its synced address book.
// The group container is shared between the app and its helpers.
const macOSAddressBookPath = "Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ContactsV2.sqlite"

// addressBookEntry is one row of the local address book, already normalised
// into the JID shapes the bridge stores.
type addressBookEntry struct {
	FullName string // ZFULLNAME, as the operator wrote it
	LIDJID   string // "<opaque>@lid", empty when the row has no LID
	PhoneJID string // "<phone>@s.whatsapp.net", empty when the row has no WhatsApp ID
	LIDUser  string // user portion of LIDJID, for contacts.lid
	PhoneUser string // user portion of PhoneJID (no leading +), for contacts.phone
}

// AddressBookSyncResult reports what one sync pass did. Returned by the admin
// endpoint and logged at startup so a failed or partial sync is never silent.
type AddressBookSyncResult struct {
	SourcePath       string `json:"source_path"`
	SourcePresent    bool   `json:"source_present"`
	Skipped          string `json:"skipped,omitempty"` // why nothing ran, when applicable
	RowsRead         int    `json:"rows_read"`
	RowsUsable       int    `json:"rows_usable"` // rows carrying a name and at least one JID
	ContactsInserted int    `json:"contacts_inserted"`
	NamesChanged     int    `json:"names_changed"` // existing rows whose name differed
	NamesUnchanged   int    `json:"names_unchanged"`
	AliasEdges       int    `json:"alias_edges_written"`
	SyncedAt         int64  `json:"synced_at"`
	DurationMS       int64  `json:"duration_ms"`
}

// defaultAddressBookPath returns the platform's address-book location, or ""
// where the bridge has no way to find one. Only macOS is known today; on other
// platforms the operator can still point WHATSAPP_ADDRESS_BOOK_PATH at a copy.
func defaultAddressBookPath(home string) string {
	if runtime.GOOS != "darwin" || home == "" {
		return ""
	}
	return filepath.Join(home, macOSAddressBookPath)
}

// SyncAddressBook reads the local address book and writes operator-facing names
// and alias edges into the bridge DB. Safe to call repeatedly; the whole apply
// runs in one transaction, and re-running with unchanged source data is a no-op
// apart from `address_book_synced_at`.
//
// A missing source file is NOT an error. The bridge is expected to run on
// machines without WhatsApp Desktop, and on those it simply keeps the pre-004
// behaviour. The result's Skipped field says so explicitly rather than leaving
// the caller to infer it from zero counts.
func SyncAddressBook(ctx context.Context, db *sql.DB, path string) (AddressBookSyncResult, error) {
	started := time.Now()
	res := AddressBookSyncResult{SourcePath: path, SyncedAt: started.Unix()}

	if path == "" {
		res.Skipped = "no address-book path configured for this platform"
		return res, nil
	}
	if _, err := os.Stat(path); err != nil {
		res.Skipped = fmt.Sprintf("address book not present at %s", path)
		return res, nil
	}
	res.SourcePresent = true

	entries, rowsRead, err := readAddressBook(ctx, path)
	if err != nil {
		return res, err
	}
	res.RowsRead = rowsRead
	res.RowsUsable = len(entries)

	if err := applyAddressBook(ctx, db, entries, started.Unix(), &res); err != nil {
		return res, err
	}
	res.DurationMS = time.Since(started).Milliseconds()
	return res, nil
}

// readAddressBook snapshots the source database and reads every usable row from
// it. Returns (entries, rowsRead, error); rowsRead counts rows examined before
// the name/JID filter, so "428 read, 428 usable" and "428 read, 0 usable" are
// distinguishable in the logs.
func readAddressBook(ctx context.Context, path string) ([]addressBookEntry, int, error) {
	snapDir, err := os.MkdirTemp("", "wa-addressbook-*")
	if err != nil {
		return nil, 0, fmt.Errorf("address book: temp dir: %w", err)
	}
	defer os.RemoveAll(snapDir)

	snapPath := filepath.Join(snapDir, "ContactsV2.sqlite")
	if err := snapshotSQLite(path, snapPath); err != nil {
		return nil, 0, err
	}

	// No _pragma_key: the source is a plain SQLite file, and go-sqlcipher
	// behaves as stock SQLite when no key is supplied. The snapshot is opened
	// read-write on purpose so SQLite may replay the copied -wal; the original
	// is untouched either way.
	src, err := sql.Open("sqlite3", snapPath)
	if err != nil {
		return nil, 0, fmt.Errorf("address book: open snapshot: %w", err)
	}
	defer src.Close()

	rows, err := src.QueryContext(ctx, `
		SELECT COALESCE(ZFULLNAME, ''), COALESCE(ZLID, ''), COALESCE(ZWHATSAPPID, ''), COALESCE(ZPHONENUMBER, '')
		FROM ZWAADDRESSBOOKCONTACT
	`)
	if err != nil {
		// Most likely cause is a WhatsApp Desktop schema change. Say which
		// table we wanted rather than surfacing a bare "no such table".
		return nil, 0, fmt.Errorf("address book: reading ZWAADDRESSBOOKCONTACT from %s: %w", path, err)
	}
	defer rows.Close()

	var out []addressBookEntry
	read := 0
	for rows.Next() {
		var fullName, lid, waID, phone string
		if err := rows.Scan(&fullName, &lid, &waID, &phone); err != nil {
			continue
		}
		read++
		e, ok := entryFromAddressBookRow(fullName, lid, waID, phone)
		if !ok {
			continue
		}
		out = append(out, e)
	}
	return out, read, rows.Err()
}

// entryFromAddressBookRow normalises one raw address-book row into the JID
// shapes the bridge stores, and reports whether the row is usable at all. A row
// is usable when it has a non-blank name and at least one JID form.
//
// The columns are not uniformly shaped: ZLID already carries the "@lid" suffix,
// ZWHATSAPPID already carries "@s.whatsapp.net", and ZPHONENUMBER is E.164 WITH
// a leading "+" while the bridge's contacts.phone stores bare digits (it comes
// from whatsmeow's JID.User). Normalising here keeps that asymmetry in one
// place instead of at every call site.
func entryFromAddressBookRow(fullName, lid, waID, phone string) (addressBookEntry, bool) {
	e := addressBookEntry{FullName: strings.TrimSpace(fullName)}
	if e.FullName == "" {
		return e, false
	}

	if lid = strings.TrimSpace(lid); lid != "" {
		if !strings.Contains(lid, "@") {
			lid += "@lid"
		}
		if strings.HasSuffix(lid, "@lid") {
			e.LIDJID = lid
			e.LIDUser = strings.TrimSuffix(lid, "@lid")
		}
	}

	if waID = strings.TrimSpace(waID); waID != "" {
		if !strings.Contains(waID, "@") {
			waID += "@s.whatsapp.net"
		}
		if strings.HasSuffix(waID, "@s.whatsapp.net") {
			e.PhoneJID = waID
			e.PhoneUser = strings.TrimSuffix(waID, "@s.whatsapp.net")
		}
	}

	// ZPHONENUMBER is the fallback when ZWHATSAPPID is absent, and the
	// authoritative phone when both are present but disagree in formatting.
	if digits := strings.TrimPrefix(strings.TrimSpace(phone), "+"); digits != "" && e.PhoneUser == "" {
		e.PhoneUser = digits
		e.PhoneJID = digits + "@s.whatsapp.net"
	}

	return e, e.LIDJID != "" || e.PhoneJID != ""
}

// applyAddressBook writes names and alias edges.
//
// **It computes the diff first and opens no transaction when there is nothing
// to write.** That is not an optimisation, it is the difference between a
// working periodic sync and one that harms the bridge. The DB runs with
// SetMaxOpenConns(1), so a transaction spanning every address-book row holds
// the bridge's only connection for its whole duration and blocks live message
// ingest behind it. Measured on 2026-08-30: a no-op pass written as an
// unconditional 856-row upsert took **58 seconds**. Steady state is by far the
// common case, since an address book changes a few times a month and this runs
// hourly, so the common case must cost two SELECTs and nothing else.
//
// updated_at is deliberately NOT bumped on existing rows. search_contacts
// orders by updated_at DESC as a recency proxy, and touching 400+ rows on every
// sync would flatten that ordering into "whatever the address book listed last".
//
// address_book_synced_at therefore means "when this row's name was last
// written", not "when the sync last ran". For sync freshness read the syncer's
// last_sync_unix on the healthcheck; the two answer different questions and
// only one of them can distinguish a quiet sync from a dead one.
func applyAddressBook(ctx context.Context, db *sql.DB, entries []addressBookEntry, now int64, res *AddressBookSyncResult) error {
	// Existing state, read once. Small (hundreds of rows) and it lets us report
	// inserted / changed / unchanged accurately, which an UPSERT's RowsAffected
	// cannot do (SQLite counts a no-op DO UPDATE as one affected row).
	existing := map[string]string{}
	rows, err := db.QueryContext(ctx, `SELECT jid, COALESCE(address_book_name, '') FROM contacts`)
	if err != nil {
		return fmt.Errorf("address book: reading existing contacts: %w", err)
	}
	for rows.Next() {
		var jid, name string
		if err := rows.Scan(&jid, &name); err != nil {
			continue
		}
		existing[jid] = name
	}
	rows.Close()

	// Known alias edges, so we only write the pairs that are actually new.
	knownAlias := map[string]bool{}
	aliasRows, err := db.QueryContext(ctx, `SELECT jid_a, jid_b FROM jid_aliases`)
	if err != nil {
		return fmt.Errorf("address book: reading existing aliases: %w", err)
	}
	for aliasRows.Next() {
		var a, b string
		if err := aliasRows.Scan(&a, &b); err != nil {
			continue
		}
		knownAlias[a+"\x00"+b] = true
	}
	aliasRows.Close()

	// Plan the writes before taking the connection.
	type contactWrite struct {
		jid   string
		entry addressBookEntry
	}
	type aliasWrite struct{ a, b string }
	var (
		contactWrites []contactWrite
		aliasWrites   []aliasWrite
	)

	for _, e := range entries {
		for _, jid := range []string{e.LIDJID, e.PhoneJID} {
			if jid == "" {
				continue
			}
			prev, had := existing[jid]
			switch {
			case !had:
				res.ContactsInserted++
			case prev != e.FullName:
				res.NamesChanged++
			default:
				res.NamesUnchanged++
				continue // already correct; nothing to write
			}
			contactWrites = append(contactWrites, contactWrite{jid: jid, entry: e})
			existing[jid] = e.FullName
		}

		// First-hand (LID, phone-JID) pair. Better evidence than the whatsmeow
		// LID-store walk, which only knows pairs seen since the last restart.
		if e.LIDJID != "" && e.PhoneJID != "" && !knownAlias[e.LIDJID+"\x00"+e.PhoneJID] {
			aliasWrites = append(aliasWrites, aliasWrite{a: e.LIDJID, b: e.PhoneJID})
		}
	}

	if len(contactWrites) == 0 && len(aliasWrites) == 0 {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("address book: begin: %w", err)
	}
	defer tx.Rollback()

	if len(contactWrites) > 0 {
		upsert, err := tx.PrepareContext(ctx, `
			INSERT INTO contacts (jid, lid, phone, address_book_name, address_book_normalized, address_book_synced_at, is_business, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
			ON CONFLICT(jid) DO UPDATE SET
				address_book_name = excluded.address_book_name,
				address_book_normalized = excluded.address_book_normalized,
				address_book_synced_at = excluded.address_book_synced_at,
				lid = COALESCE(contacts.lid, excluded.lid),
				phone = COALESCE(contacts.phone, excluded.phone)
		`)
		if err != nil {
			return fmt.Errorf("address book: prepare upsert: %w", err)
		}
		defer upsert.Close()

		for _, w := range contactWrites {
			if _, err := upsert.ExecContext(ctx, w.jid,
				nullIfEmpty(w.entry.LIDUser), nullIfEmpty(w.entry.PhoneUser),
				w.entry.FullName, Normalize(w.entry.FullName), now, now, now); err != nil {
				return fmt.Errorf("address book: upsert %s: %w", w.jid, err)
			}
		}
	}

	for _, a := range aliasWrites {
		n, err := recordJIDAliasStrings(ctx, tx, a.a, a.b, "address_book", now)
		if err != nil {
			return fmt.Errorf("address book: alias %s \u2194 %s: %w", a.a, a.b, err)
		}
		res.AliasEdges += n
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("address book: commit: %w", err)
	}
	return nil
}

// snapshotSQLite copies a live SQLite database and its sidecars to dst. The
// -wal and -shm files are copied when present: a WAL-mode database whose WAL is
// left behind reads as of the last checkpoint, silently missing recent changes.
// A missing sidecar is normal (the DB may not be in WAL mode, or may be cleanly
// checkpointed) and is not an error.
func snapshotSQLite(src, dst string) error {
	if err := copyFile(src, dst); err != nil {
		return fmt.Errorf("address book: snapshot %s: %w", src, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(src + suffix); err != nil {
			continue
		}
		if err := copyFile(src+suffix, dst+suffix); err != nil {
			return fmt.Errorf("address book: snapshot %s%s: %w", src, suffix, err)
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}


// AddressBookSyncer runs SyncAddressBook on a schedule.
//
// A startup-only sync was not enough in practice: the bridge runs under a
// KeepAlive supervisor and can stay up for weeks, while the operator adds and
// renames contacts on their phone continuously. Without a periodic pass, a
// newly added contact stays unfindable by name until the next restart — the
// same "search returns nothing, and nothing looks like evidence" failure the
// address-book work exists to remove, just on a delay.
//
// Mirrors TranscriptBackfiller: a Run(ctx) loop, atomic stats readable from the
// HTTP handler without locking, and a SyncNow the admin endpoint shares so a
// manual trigger updates the same counters.
type AddressBookSyncer struct {
	db   *sql.DB
	path string

	intervalSeconds int

	lastSyncUnix     atomic.Int64
	totalSyncs       atomic.Int64
	lastNamesChanged atomic.Int64
	lastInserted     atomic.Int64
	// lastError holds the most recent failure, "" once a sync succeeds again.
	// A sync that starts failing (WhatsApp changing its schema is the likely
	// cause) would otherwise be invisible: coverage counts keep reporting the
	// last good numbers and only a log line says anything is wrong.
	lastError atomic.Value
}

func NewAddressBookSyncer(db *sql.DB, path string, intervalSeconds int) *AddressBookSyncer {
	if intervalSeconds <= 0 {
		intervalSeconds = 3600
	}
	s := &AddressBookSyncer{db: db, path: path, intervalSeconds: intervalSeconds}
	s.lastError.Store("")
	return s
}

// Run syncs once immediately, then on every tick until ctx is canceled.
// The first pass is not delayed: it needs no WhatsApp connection and nothing
// else at boot depends on it.
func (s *AddressBookSyncer) Run(ctx context.Context) {
	tick := time.Duration(s.intervalSeconds) * time.Second
	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	s.logSync(s.SyncNow(ctx))
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			res, err := s.SyncNow(ctx)
			// Steady state is "nothing changed"; only say so when it isn't,
			// so the log stays readable over weeks of uptime.
			if err != nil || res.ContactsInserted > 0 || res.NamesChanged > 0 {
				s.logSync(res, err)
			}
		}
	}
}

func (s *AddressBookSyncer) logSync(res AddressBookSyncResult, err error) {
	switch {
	case err != nil:
		log.Printf("address book sync failed (non-fatal): %v", err)
	case res.Skipped != "":
		log.Printf("address book sync skipped: %s", res.Skipped)
	default:
		log.Printf("address book sync: %d rows read, %d usable, %d contacts inserted, %d names changed, %d unchanged, %d alias edges, %dms",
			res.RowsRead, res.RowsUsable, res.ContactsInserted, res.NamesChanged, res.NamesUnchanged, res.AliasEdges, res.DurationMS)
	}
}

// SyncNow runs one pass and records its outcome in the stats.
func (s *AddressBookSyncer) SyncNow(ctx context.Context) (AddressBookSyncResult, error) {
	res, err := SyncAddressBook(ctx, s.db, s.path)
	s.totalSyncs.Add(1)
	if err != nil {
		s.lastError.Store(err.Error())
		return res, err
	}
	s.lastError.Store("")
	s.lastSyncUnix.Store(res.SyncedAt)
	s.lastNamesChanged.Store(int64(res.NamesChanged))
	s.lastInserted.Store(int64(res.ContactsInserted))
	return res, nil
}

// Stats returns the healthcheck view of the sweeper itself, as distinct from
// computeAddressBookCoverage, which reports what is in the database.
func (s *AddressBookSyncer) Stats() map[string]any {
	lastErr, _ := s.lastError.Load().(string)
	return map[string]any{
		"sync_interval_seconds": s.intervalSeconds,
		"sync_count":            s.totalSyncs.Load(),
		"last_sync_unix":        s.lastSyncUnix.Load(),
		"last_names_changed":    s.lastNamesChanged.Load(),
		"last_contacts_added":   s.lastInserted.Load(),
		"last_error":            lastErr,
	}
}

// AddressBookCoverage is the healthcheck view. Names the operator can search by
// are the whole point of migration 004, so the count of contacts carrying one
// belongs next to alias coverage rather than in a log line nobody reads.
type AddressBookCoverage struct {
	SourcePath          string `json:"source_path"`
	SourcePresent       bool   `json:"source_present"`
	TotalContacts       int    `json:"total_contacts"`
	ContactsWithABName  int    `json:"contacts_with_address_book_name"`
	DirectChatsNamed    int    `json:"direct_chats_with_address_book_name"`
	DirectChatsTotal    int    `json:"direct_chats_total"`
	LastSyncedAt        int64  `json:"last_synced_at"`
	// Syncer reports the sweeper's own state, including last_error. Coverage
	// counts alone cannot distinguish "nothing changed" from "the sync has
	// been failing since Tuesday".
	Syncer map[string]any `json:"syncer,omitempty"`
}

func computeAddressBookCoverage(ctx context.Context, db *sql.DB, path string) (AddressBookCoverage, error) {
	c := AddressBookCoverage{SourcePath: path}
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			c.SourcePresent = true
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts`).Scan(&c.TotalContacts); err != nil {
		return c, err
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM contacts WHERE address_book_name IS NOT NULL AND address_book_name <> ''
	`).Scan(&c.ContactsWithABName); err != nil {
		return c, err
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM chats WHERE chat_type = 'direct'
	`).Scan(&c.DirectChatsTotal); err != nil {
		return c, err
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM chats c
		JOIN contacts ct ON ct.jid = c.jid
		WHERE c.chat_type = 'direct' AND ct.address_book_name IS NOT NULL AND ct.address_book_name <> ''
	`).Scan(&c.DirectChatsNamed); err != nil {
		return c, err
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(address_book_synced_at), 0) FROM contacts
	`).Scan(&c.LastSyncedAt); err != nil {
		return c, err
	}
	return c, nil
}
