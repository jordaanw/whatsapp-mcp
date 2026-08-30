package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	_ "github.com/mutecomm/go-sqlcipher/v4"
)

// Coverage for the address-book sync (migration 004 / address_book.go).
//
// The defect these guard: every name column before 004 was chosen by the
// contact, so search_contacts could return zero matches for a contact with
// years of history, and a zero result read as evidence of no relationship.
// The tests below pin the three things that make the fix real — the address
// book is parsed into the JID shapes the bridge stores, its names land in a
// column the live message path cannot clobber, and each row's (LID, phone)
// pair becomes an alias edge.
//
// All numbers are fictional: US 555-reserved range for phones, opaque digits
// for LIDs. No real contact is referenced.

// newBridgeTestDB returns an in-memory DB with the full migration chain
// applied, so tests exercise the same schema production boots with.
func newBridgeTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open in-memory db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := applyMigrations(db); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return db
}

// writeFixtureAddressBook builds a stand-in ContactsV2.sqlite carrying only the
// columns the sync reads. Returns its path.
func writeFixtureAddressBook(t *testing.T, rows [][4]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ContactsV2.sqlite")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("create fixture: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE ZWAADDRESSBOOKCONTACT (
		Z_PK INTEGER PRIMARY KEY, ZFULLNAME VARCHAR, ZLID VARCHAR,
		ZWHATSAPPID VARCHAR, ZPHONENUMBER VARCHAR
	)`); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	for i, r := range rows {
		if _, err := db.Exec(
			`INSERT INTO ZWAADDRESSBOOKCONTACT (Z_PK, ZFULLNAME, ZLID, ZWHATSAPPID, ZPHONENUMBER) VALUES (?,?,?,?,?)`,
			i+1, nullable(r[0]), nullable(r[1]), nullable(r[2]), nullable(r[3]),
		); err != nil {
			t.Fatalf("insert fixture row: %v", err)
		}
	}
	return path
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// --- Row parsing ------------------------------------------------------------

// TestEntryFromAddressBookRow pins the column-shape asymmetry that makes this
// parser necessary: ZLID arrives already suffixed, ZWHATSAPPID arrives already
// suffixed, and ZPHONENUMBER arrives as "+E.164" while contacts.phone stores
// bare digits. Getting the "+" wrong silently produces a phone column that
// never matches anything whatsmeow wrote.
func TestEntryFromAddressBookRow(t *testing.T) {
	cases := []struct {
		name                            string
		fullName, lid, waID, phone      string
		wantOK                          bool
		wantLIDJID, wantPhoneJID        string
		wantLIDUser, wantPhoneUser      string
	}{
		{
			name: "fully populated row",
			fullName: "Jane Smith", lid: "107468805898327@lid",
			waID: "15555550100@s.whatsapp.net", phone: "+15555550100",
			wantOK:     true,
			wantLIDJID: "107468805898327@lid", wantPhoneJID: "15555550100@s.whatsapp.net",
			wantLIDUser: "107468805898327", wantPhoneUser: "15555550100",
		},
		{
			name: "bare lid gets suffixed",
			fullName: "Jane Smith", lid: "107468805898327",
			waID: "", phone: "+15555550100",
			wantOK:     true,
			wantLIDJID: "107468805898327@lid", wantPhoneJID: "15555550100@s.whatsapp.net",
			wantLIDUser: "107468805898327", wantPhoneUser: "15555550100",
		},
		{
			name: "phone only, no lid",
			fullName: "Jane Smith", lid: "", waID: "", phone: "+15555550101",
			wantOK:      true,
			wantPhoneJID: "15555550101@s.whatsapp.net", wantPhoneUser: "15555550101",
		},
		{
			name: "lid only, no phone",
			fullName: "Jane Smith", lid: "107468805898327@lid",
			wantOK:     true,
			wantLIDJID: "107468805898327@lid", wantLIDUser: "107468805898327",
		},
		{
			name: "blank name is unusable even with both JIDs",
			fullName: "   ", lid: "107468805898327@lid", waID: "15555550100@s.whatsapp.net",
			wantOK: false,
		},
		{
			name: "name with no JID at all is unusable",
			fullName: "Jane Smith",
			wantOK: false,
		},
		{
			name: "name is trimmed",
			fullName: "  Jane Smith  ", phone: "+15555550102",
			wantOK:      true,
			wantPhoneJID: "15555550102@s.whatsapp.net", wantPhoneUser: "15555550102",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := entryFromAddressBookRow(tc.fullName, tc.lid, tc.waID, tc.phone)
			if ok != tc.wantOK {
				t.Fatalf("usable = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if got.LIDJID != tc.wantLIDJID || got.PhoneJID != tc.wantPhoneJID {
				t.Errorf("JIDs = (%q, %q), want (%q, %q)", got.LIDJID, got.PhoneJID, tc.wantLIDJID, tc.wantPhoneJID)
			}
			if got.LIDUser != tc.wantLIDUser || got.PhoneUser != tc.wantPhoneUser {
				t.Errorf("users = (%q, %q), want (%q, %q)", got.LIDUser, got.PhoneUser, tc.wantLIDUser, tc.wantPhoneUser)
			}
			if got.FullName != "Jane Smith" {
				t.Errorf("FullName = %q, want %q", got.FullName, "Jane Smith")
			}
		})
	}
}

// --- Migration --------------------------------------------------------------

// TestMigration004AddsAddressBookColumns fails if 004 is dropped or renamed, or
// if the loader stops running it. Everything else here depends on the columns.
func TestMigration004AddsAddressBookColumns(t *testing.T) {
	db := newBridgeTestDB(t)
	for _, col := range []string{"address_book_name", "address_book_normalized", "address_book_synced_at"} {
		var n int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM pragma_table_info('contacts') WHERE name = ?`, col,
		).Scan(&n); err != nil {
			t.Fatalf("pragma_table_info: %v", err)
		}
		if n != 1 {
			t.Errorf("contacts.%s missing after migrations", col)
		}
	}
	var ver int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&ver); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	if ver < 4 {
		t.Errorf("schema version = %d, want >= 4", ver)
	}
}

// --- End-to-end sync --------------------------------------------------------

// TestSyncAddressBookWritesNamesAndAliases is the whole feature in one pass: a
// fixture address book becomes contact rows under BOTH JID forms, each row's
// LID/phone pair becomes a symmetric alias edge, and the counts reported back
// match what landed.
func TestSyncAddressBookWritesNamesAndAliases(t *testing.T) {
	db := newBridgeTestDB(t)
	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", "15555550100@s.whatsapp.net", "+15555550100"},
		{"Ade Okonkwo", "222560994230408@lid", "15555550101@s.whatsapp.net", "+15555550101"},
		{"", "155512343683135@lid", "15555550102@s.whatsapp.net", "+15555550102"}, // unusable: no name
	})

	res, err := SyncAddressBook(context.Background(), db, path)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !res.SourcePresent || res.Skipped != "" {
		t.Fatalf("source not used: present=%v skipped=%q", res.SourcePresent, res.Skipped)
	}
	if res.RowsRead != 3 || res.RowsUsable != 2 {
		t.Errorf("rows read/usable = %d/%d, want 3/2", res.RowsRead, res.RowsUsable)
	}
	// Two usable rows x two JID forms each.
	if res.ContactsInserted != 4 {
		t.Errorf("contacts inserted = %d, want 4", res.ContactsInserted)
	}
	// Two pairs x two directions.
	if res.AliasEdges != 4 {
		t.Errorf("alias edges = %d, want 4", res.AliasEdges)
	}

	// The name is reachable from BOTH forms. A contact whose recent traffic
	// moved to LID must be findable by the same name as their legacy thread.
	for _, jid := range []string{"107468805898327@lid", "15555550100@s.whatsapp.net"} {
		var name, normalized string
		if err := db.QueryRow(
			`SELECT COALESCE(address_book_name,''), COALESCE(address_book_normalized,'') FROM contacts WHERE jid = ?`, jid,
		).Scan(&name, &normalized); err != nil {
			t.Fatalf("read contact %s: %v", jid, err)
		}
		if name != "Jane Smith" {
			t.Errorf("%s address_book_name = %q, want %q", jid, name, "Jane Smith")
		}
		if normalized != "jane smith" {
			t.Errorf("%s address_book_normalized = %q, want %q", jid, normalized, "jane smith")
		}
	}

	// The unusable row must not have produced a nameless contact.
	if n := countRows(t, db, "contacts"); n != 4 {
		t.Errorf("contacts = %d, want 4 (the unnamed row must be skipped)", n)
	}

	// Alias edges resolve in both directions.
	got, err := resolveAliases(context.Background(), db, "107468805898327@lid")
	if err != nil {
		t.Fatalf("resolveAliases: %v", err)
	}
	if len(got) != 2 || got[1] != "15555550100@s.whatsapp.net" {
		t.Errorf("resolveAliases = %v, want the phone form as the single alias", got)
	}
}

// TestSyncAddressBookIsIdempotent guards the operational property that matters:
// the sync runs on every boot and on demand, so a second pass over unchanged
// data must add nothing and must not re-report work it did not do.
func TestSyncAddressBookIsIdempotent(t *testing.T) {
	db := newBridgeTestDB(t)
	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", "15555550100@s.whatsapp.net", "+15555550100"},
	})
	ctx := context.Background()

	if _, err := SyncAddressBook(ctx, db, path); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	second, err := SyncAddressBook(ctx, db, path)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if second.ContactsInserted != 0 || second.NamesChanged != 0 {
		t.Errorf("second sync inserted=%d changed=%d, want 0/0", second.ContactsInserted, second.NamesChanged)
	}
	if second.NamesUnchanged != 2 {
		t.Errorf("second sync unchanged = %d, want 2", second.NamesUnchanged)
	}
	if second.AliasEdges != 0 {
		t.Errorf("second sync wrote %d alias edges, want 0", second.AliasEdges)
	}
	if n := countRows(t, db, "contacts"); n != 2 {
		t.Errorf("contacts = %d after two syncs, want 2", n)
	}
}

// TestSyncAddressBookPreservesPushNameAndRecency pins the two things a naive
// implementation gets wrong. Option 1 in the 2026-08-29 handoff (overwrite
// push_name in place) destroys the contact's real name and is undone by the
// next inbound message; and bumping updated_at on every synced row would
// flatten search_contacts' recency ordering into address-book order.
func TestSyncAddressBookPreservesPushNameAndRecency(t *testing.T) {
	db := newBridgeTestDB(t)
	ctx := context.Background()

	const jid = "15555550100@s.whatsapp.net"
	if _, err := db.Exec(`
		INSERT INTO contacts (jid, phone, push_name, normalized_name, is_business, created_at, updated_at)
		VALUES (?, ?, ?, ?, 0, ?, ?)
	`, jid, "15555550100", "J 🌴", Normalize("J 🌴"), 1000, 1000); err != nil {
		t.Fatalf("seed contact: %v", err)
	}

	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", jid, "+15555550100"},
	})
	if _, err := SyncAddressBook(ctx, db, path); err != nil {
		t.Fatalf("sync: %v", err)
	}

	var pushName, abName string
	var updatedAt int64
	if err := db.QueryRow(
		`SELECT push_name, COALESCE(address_book_name,''), updated_at FROM contacts WHERE jid = ?`, jid,
	).Scan(&pushName, &abName, &updatedAt); err != nil {
		t.Fatalf("read contact: %v", err)
	}
	if pushName != "J 🌴" {
		t.Errorf("push_name = %q, want it untouched (%q)", pushName, "J 🌴")
	}
	if abName != "Jane Smith" {
		t.Errorf("address_book_name = %q, want %q", abName, "Jane Smith")
	}
	if updatedAt != 1000 {
		t.Errorf("updated_at = %d, want it untouched (1000)", updatedAt)
	}
}

// TestSyncAddressBookRenameIsCounted covers the operator renaming a contact on
// their phone: the new name must win and be reported as a change, not silently
// counted as unchanged.
func TestSyncAddressBookRenameIsCounted(t *testing.T) {
	db := newBridgeTestDB(t)
	ctx := context.Background()

	first := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "", "15555550100@s.whatsapp.net", "+15555550100"},
	})
	if _, err := SyncAddressBook(ctx, db, first); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	second := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith-Okonkwo", "", "15555550100@s.whatsapp.net", "+15555550100"},
	})
	res, err := SyncAddressBook(ctx, db, second)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if res.NamesChanged != 1 || res.ContactsInserted != 0 {
		t.Errorf("changed=%d inserted=%d, want 1/0", res.NamesChanged, res.ContactsInserted)
	}
	var name string
	if err := db.QueryRow(
		`SELECT address_book_name FROM contacts WHERE jid = ?`, "15555550100@s.whatsapp.net",
	).Scan(&name); err != nil {
		t.Fatalf("read contact: %v", err)
	}
	if name != "Jane Smith-Okonkwo" {
		t.Errorf("address_book_name = %q, want the renamed value", name)
	}
}

// TestSyncAddressBookMissingSourceIsNotAnError pins the cross-platform
// contract: a machine with no WhatsApp Desktop must boot normally and say so,
// rather than failing startup or reporting a silent zero.
func TestSyncAddressBookMissingSourceIsNotAnError(t *testing.T) {
	db := newBridgeTestDB(t)
	ctx := context.Background()

	for _, path := range []string{"", filepath.Join(t.TempDir(), "absent.sqlite")} {
		res, err := SyncAddressBook(ctx, db, path)
		if err != nil {
			t.Fatalf("path %q: unexpected error: %v", path, err)
		}
		if res.Skipped == "" {
			t.Errorf("path %q: Skipped is empty; a no-op must explain itself", path)
		}
		if res.SourcePresent {
			t.Errorf("path %q: SourcePresent = true", path)
		}
	}
}

// TestSyncAddressBookWrongSchemaIsAnError is the opposite case: the file is
// there but WhatsApp changed its schema. That must surface loudly, because
// silently returning zero names is exactly the "absence read as evidence"
// failure this work exists to remove.
func TestSyncAddressBookWrongSchemaIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ContactsV2.sqlite")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("create fixture: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE SOMETHING_ELSE (x INTEGER)`); err != nil {
		t.Fatalf("create fixture table: %v", err)
	}
	db.Close()

	if _, err := SyncAddressBook(context.Background(), newBridgeTestDB(t), path); err == nil {
		t.Fatal("expected an error when ZWAADDRESSBOOKCONTACT is absent")
	}
}

// TestSnapshotSQLiteCopiesSidecars pins the read-discipline rule: the source is
// a live database owned by another application, so we copy it (WAL and shm
// included) and read the copy. Dropping the -wal would read as of the last
// checkpoint and silently miss recent contact edits.
func TestSnapshotSQLiteCopiesSidecars(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "src.sqlite")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.WriteFile(src+suffix, []byte("payload"+suffix), 0o600); err != nil {
			t.Fatalf("write %s: %v", src+suffix, err)
		}
	}
	dst := filepath.Join(t.TempDir(), "dst.sqlite")
	if err := snapshotSQLite(src, dst); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		got, err := os.ReadFile(dst + suffix)
		if err != nil {
			t.Fatalf("read %s: %v", dst+suffix, err)
		}
		if want := "payload" + suffix; string(got) != want {
			t.Errorf("%s = %q, want %q", dst+suffix, got, want)
		}
	}

	// A DB with no sidecars must snapshot cleanly rather than erroring.
	bare := filepath.Join(srcDir, "bare.sqlite")
	if err := os.WriteFile(bare, []byte("bare"), 0o600); err != nil {
		t.Fatalf("write bare: %v", err)
	}
	if err := snapshotSQLite(bare, filepath.Join(t.TempDir(), "bare-copy.sqlite")); err != nil {
		t.Fatalf("snapshot without sidecars: %v", err)
	}
}

// TestAddressBookCoverage checks the healthcheck numbers an operator uses to
// tell "no contacts match" from "the sync never ran".
func TestAddressBookCoverage(t *testing.T) {
	db := newBridgeTestDB(t)
	ctx := context.Background()

	const jid = "15555550100@s.whatsapp.net"
	if _, err := db.Exec(`
		INSERT INTO chats (jid, chat_type, name, normalized_name, created_at, updated_at)
		VALUES (?, 'direct', 'Wynand', 'wynand', 1, 1)
	`, jid); err != nil {
		t.Fatalf("seed chat: %v", err)
	}

	before, err := computeAddressBookCoverage(ctx, db, "")
	if err != nil {
		t.Fatalf("coverage before: %v", err)
	}
	if before.ContactsWithABName != 0 || before.DirectChatsNamed != 0 || before.DirectChatsTotal != 1 {
		t.Errorf("before = %+v, want no names over 1 direct chat", before)
	}

	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", jid, "+15555550100"},
	})
	if _, err := SyncAddressBook(ctx, db, path); err != nil {
		t.Fatalf("sync: %v", err)
	}

	after, err := computeAddressBookCoverage(ctx, db, path)
	if err != nil {
		t.Fatalf("coverage after: %v", err)
	}
	if !after.SourcePresent {
		t.Error("SourcePresent = false for a file that exists")
	}
	if after.ContactsWithABName != 2 {
		t.Errorf("ContactsWithABName = %d, want 2", after.ContactsWithABName)
	}
	if after.DirectChatsNamed != 1 {
		t.Errorf("DirectChatsNamed = %d, want 1", after.DirectChatsNamed)
	}
	if after.LastSyncedAt == 0 {
		t.Error("LastSyncedAt = 0 after a successful sync")
	}
}

// TestSearchMatchesAddressBookName is the completion test from the 2026-08-29
// handoff, expressed as code: a contact whose self-chosen pushname shares
// nothing with the name the operator knows them by must still be found by that
// name. Before 004 this query returned zero rows.
func TestSearchMatchesAddressBookName(t *testing.T) {
	db := newBridgeTestDB(t)
	ctx := context.Background()

	const jid = "15555550100@s.whatsapp.net"
	if _, err := db.Exec(`
		INSERT INTO contacts (jid, phone, push_name, normalized_name, is_business, created_at, updated_at)
		VALUES (?, ?, ?, ?, 0, 1, 1)
	`, jid, "15555550100", "🌴 island time 🌴", Normalize("🌴 island time 🌴")); err != nil {
		t.Fatalf("seed contact: %v", err)
	}

	assertMatches := func(query string, want int) {
		t.Helper()
		like := "%" + Normalize(query) + "%"
		var n int
		if err := db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM contacts
			WHERE address_book_normalized LIKE ? OR normalized_name LIKE ? OR phone LIKE ? OR lid LIKE ?
		`, like, like, "%"+query+"%", "%"+query+"%").Scan(&n); err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		if n != want {
			t.Errorf("search %q matched %d rows, want %d", query, n, want)
		}
	}

	assertMatches("Jane Smith", 0)

	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", jid, "+15555550100"},
	})
	if _, err := SyncAddressBook(ctx, db, path); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// Both JID forms now carry the name, so the operator's search finds the
	// contact under either thread.
	assertMatches("Jane Smith", 2)
	// Accent-insensitivity still routes through Normalize.
	assertMatches("jane smith", 2)
	// The contact's own pushname keeps working.
	assertMatches("island time", 1)
}

// TestDefaultAddressBookPath keeps the platform contract explicit: a real path
// on macOS, nothing invented elsewhere.
func TestDefaultAddressBookPath(t *testing.T) {
	got := defaultAddressBookPath("/Users/example")
	switch runtime.GOOS {
	case "darwin":
		want := fmt.Sprintf("/Users/example/%s", macOSAddressBookPath)
		if got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
	default:
		if got != "" {
			t.Errorf("path = %q, want empty on this platform", got)
		}
	}
	if defaultAddressBookPath("") != "" {
		t.Error("empty home must yield an empty path, not a relative one")
	}
}

// --- Periodic syncer ---------------------------------------------------------

// TestAddressBookSyncerStats covers what the sweeper adds over a bare
// SyncAddressBook call: counters the healthcheck reads, and a last_error that
// clears once a sync succeeds again. Coverage counts alone cannot tell
// "nothing changed" apart from "the sync has been failing for days", which is
// the same absence-read-as-evidence trap this whole feature exists to close.
func TestAddressBookSyncerStats(t *testing.T) {
	db := newBridgeTestDB(t)
	ctx := context.Background()
	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", "15555550100@s.whatsapp.net", "+15555550100"},
	})

	syncer := NewAddressBookSyncer(db, path, 3600)
	if got := syncer.Stats()["last_error"]; got != "" {
		t.Errorf("fresh syncer last_error = %q, want empty", got)
	}

	if _, err := syncer.SyncNow(ctx); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	st := syncer.Stats()
	if st["sync_count"] != int64(1) {
		t.Errorf("sync_count = %v, want 1", st["sync_count"])
	}
	if st["last_contacts_added"] != int64(2) {
		t.Errorf("last_contacts_added = %v, want 2", st["last_contacts_added"])
	}
	if st["last_sync_unix"] == int64(0) {
		t.Error("last_sync_unix = 0 after a successful sync")
	}

	// A failing source must surface on the stats, not only in the log.
	broken := filepath.Join(t.TempDir(), "broken.sqlite")
	if err := os.WriteFile(broken, []byte("not a database"), 0o600); err != nil {
		t.Fatalf("write broken source: %v", err)
	}
	failing := NewAddressBookSyncer(db, broken, 3600)
	if _, err := failing.SyncNow(ctx); err == nil {
		t.Fatal("expected an error from an unreadable source")
	}
	if failing.Stats()["last_error"] == "" {
		t.Error("last_error is empty after a failed sync")
	}

	// And a later success must clear it, so a stale error cannot be mistaken
	// for a live one.
	failing.path = path
	if _, err := failing.SyncNow(ctx); err != nil {
		t.Fatalf("recovery sync: %v", err)
	}
	if got := failing.Stats()["last_error"]; got != "" {
		t.Errorf("last_error = %q after recovery, want empty", got)
	}
}

// TestAddressBookSyncerRunSyncsImmediately pins the startup contract: Run does
// its first pass without waiting for a tick, so a restart repairs names at once
// rather than an interval later.
func TestAddressBookSyncerRunSyncsImmediately(t *testing.T) {
	db := newBridgeTestDB(t)
	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", "15555550100@s.whatsapp.net", "+15555550100"},
	})

	// An interval far longer than the test: anything that lands must be the
	// immediate pass, never a tick.
	syncer := NewAddressBookSyncer(db, path, 86400)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() { syncer.Run(ctx); close(done) }()

	deadline := time.After(5 * time.Second)
	for syncer.Stats()["sync_count"] == int64(0) {
		select {
		case <-deadline:
			t.Fatal("Run did not sync within 5s of starting")
		case <-time.After(10 * time.Millisecond):
		}
	}

	var n int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM contacts WHERE address_book_name = ?`, "Jane Smith",
	).Scan(&n); err != nil {
		t.Fatalf("count contacts: %v", err)
	}
	if n != 2 {
		t.Errorf("contacts named after immediate sync = %d, want 2", n)
	}

	// And it must stop when the context is canceled.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after ctx cancel")
	}
}

// TestNewAddressBookSyncerIntervalFloor guards the config path: a zero or
// negative interval from a mistyped env var must fall back to the default,
// never spin.
func TestNewAddressBookSyncerIntervalFloor(t *testing.T) {
	for _, in := range []int{0, -1, -3600} {
		if got := NewAddressBookSyncer(nil, "", in).intervalSeconds; got != 3600 {
			t.Errorf("interval %d became %d, want the 3600 default", in, got)
		}
	}
	if got := NewAddressBookSyncer(nil, "", 60).intervalSeconds; got != 60 {
		t.Errorf("explicit interval 60 became %d", got)
	}
}

// TestSyncAddressBookNoOpDoesNotWrite is a performance contract with teeth.
//
// The bridge opens its DB with SetMaxOpenConns(1), so a transaction spanning
// every address-book row holds the only connection and blocks live message
// ingest behind it. Written as an unconditional upsert, a no-op pass measured
// 58 seconds on 2026-08-30 — unacceptable for something now running hourly.
// A pass that changes nothing must write nothing, which we prove by pinning
// address_book_synced_at: it moves only when a row's name is actually written.
func TestSyncAddressBookNoOpDoesNotWrite(t *testing.T) {
	db := newBridgeTestDB(t)
	ctx := context.Background()
	path := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith", "107468805898327@lid", "15555550100@s.whatsapp.net", "+15555550100"},
		{"Ade Okonkwo", "222560994230408@lid", "15555550101@s.whatsapp.net", "+15555550101"},
	})

	if _, err := SyncAddressBook(ctx, db, path); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	syncedAt := func() int64 {
		t.Helper()
		var v int64
		if err := db.QueryRow(`SELECT COALESCE(MAX(address_book_synced_at), 0) FROM contacts`).Scan(&v); err != nil {
			t.Fatalf("read synced_at: %v", err)
		}
		return v
	}
	before := syncedAt()
	if before == 0 {
		t.Fatal("first sync did not stamp address_book_synced_at")
	}

	// Force a detectable stamp if anything writes: rewind every row well into
	// the past, then re-sync unchanged data.
	if _, err := db.Exec(`UPDATE contacts SET address_book_synced_at = 1`); err != nil {
		t.Fatalf("rewind: %v", err)
	}

	res, err := SyncAddressBook(ctx, db, path)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if res.NamesUnchanged != 4 {
		t.Errorf("NamesUnchanged = %d, want 4", res.NamesUnchanged)
	}
	if got := syncedAt(); got != 1 {
		t.Errorf("a no-change sync wrote to contacts (synced_at %d, want the rewound 1)", got)
	}

	// A single real change must still be written, and must write only that row.
	changed := writeFixtureAddressBook(t, [][4]string{
		{"Jane Smith-Okonkwo", "107468805898327@lid", "15555550100@s.whatsapp.net", "+15555550100"},
		{"Ade Okonkwo", "222560994230408@lid", "15555550101@s.whatsapp.net", "+15555550101"},
	})
	if _, err := SyncAddressBook(ctx, db, changed); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	var touched int
	if err := db.QueryRow(`SELECT COUNT(*) FROM contacts WHERE address_book_synced_at > 1`).Scan(&touched); err != nil {
		t.Fatalf("count touched: %v", err)
	}
	if touched != 2 {
		t.Errorf("rows written = %d, want 2 (only the renamed contact's two JID forms)", touched)
	}
}
