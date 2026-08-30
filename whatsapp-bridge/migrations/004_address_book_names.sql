-- 004: address_book_name — the name the OPERATOR knows a contact by.
--
-- Background: every name column the bridge had until now is chosen by the
-- contact, not by the operator. `push_name` is the contact's own pushname,
-- `verified_name` is the WhatsApp Business display name, and `chats.name` is
-- populated from whichever pushname the last message carried — which on a
-- direct chat is frequently the operator's own name. `search_contacts`
-- matched only `normalized_name` (derived from push_name), so a contact whose
-- self-chosen pushname does not contain the name the operator knows them by
-- was unfindable by name. Reported as "no evidenced contact in any channel"
-- for four contacts on 2026-07-30, all of whom in fact had history.
--
-- Fix: a distinct address-book name column, sourced from the WhatsApp Desktop
-- address book (macOS: ContactsV2.sqlite, table ZWAADDRESSBOOKCONTACT, which
-- carries ZFULLNAME + ZLID + ZWHATSAPPID together on every row). Kept in its
-- OWN column so live message events, which overwrite push_name on every
-- inbound message, cannot clobber it. See address_book.go.
--
-- Idempotent at the migration-loader level: db.go skips versions already
-- recorded in schema_version, so the non-idempotent ALTER TABLE runs once.

ALTER TABLE contacts ADD COLUMN address_book_name TEXT;
ALTER TABLE contacts ADD COLUMN address_book_normalized TEXT;
ALTER TABLE contacts ADD COLUMN address_book_synced_at INTEGER;

CREATE INDEX IF NOT EXISTS idx_contacts_address_book_normalized
    ON contacts(address_book_normalized);

INSERT OR IGNORE INTO schema_version (version, applied_at, description)
VALUES (4, strftime('%s', 'now'), 'contacts.address_book_name: operator-facing names from the local WhatsApp address book');
