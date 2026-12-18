-- c-16b: pending IMAP UID visibility on source_health, plus acknowledgement
-- columns on ingest_quarantine so reviewed skipped / PARSE rows can stop
-- failing observe. One migration (014 does both). Expand-only columns;
-- no SECURITY DEFINER.
--
-- source_health grants from 002_roles.sql already cover the new pending
-- columns (writer UPDATE, mcp SELECT). ingest_quarantine grants are
-- tightened here: the writer keeps column-level INSERT/UPDATE on the
-- operational columns only and cannot set the ack columns.

ALTER TABLE source_health ADD COLUMN IF NOT EXISTS pending_uids integer NOT NULL DEFAULT 0;
ALTER TABLE source_health ADD COLUMN IF NOT EXISTS oldest_pending_at timestamptz;
ALTER TABLE source_health ADD COLUMN IF NOT EXISTS last_run_deferred integer NOT NULL DEFAULT 0;

ALTER TABLE ingest_quarantine ADD COLUMN IF NOT EXISTS acknowledged_at timestamptz;
ALTER TABLE ingest_quarantine ADD COLUMN IF NOT EXISTS acknowledged_by text;
ALTER TABLE ingest_quarantine ADD COLUMN IF NOT EXISTS ack_reason text;

REVOKE INSERT, UPDATE ON ingest_quarantine FROM context_writer;
GRANT INSERT (source, item_id, mailbox, uid, sqlstate, first_seen_at, last_seen_at, attempts)
    ON ingest_quarantine TO context_writer;
GRANT UPDATE (source, item_id, mailbox, uid, sqlstate, first_seen_at, last_seen_at, attempts)
    ON ingest_quarantine TO context_writer;

GRANT SELECT, INSERT, UPDATE ON ingest_quarantine TO context_migrator;
GRANT SELECT ON ingest_quarantine TO context_mcp;

-- Backfill POISN rows for the two pre-SA-448 skipped UIDs that never got a
-- row. item_id is the 12-hex of SHA-256("INBOX/1383598554/<uid>"). No
-- Message-ID, subject or body. first_seen_at is the documented skip time.
-- ON CONFLICT DO NOTHING so a re-run is safe. Do not touch 119450.
INSERT INTO ingest_quarantine (
    source, item_id, mailbox, uid, sqlstate, first_seen_at, last_seen_at, attempts
) VALUES
    ('email', 'b6d63f570568', 'INBOX', 15414,  'POISN', '2026-11-23 08:57:05+00', '2026-11-23 08:57:05+00', 1),
    ('email', 'f69ede0290e7', 'INBOX', 118126, 'POISN', '2026-11-23 10:51:17+00', '2026-11-23 10:51:17+00', 1)
ON CONFLICT DO NOTHING;
