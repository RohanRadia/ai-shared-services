-- SA-445: a raw item that still fails to land after sanitising is quarantined
-- so it cannot block every later item of its source (head-of-line). The row
-- holds no content: a 12-hex id (first 12 hex of SHA-256 of the Message-ID,
-- or of the source id for other sources), the mailbox and UID for mail, and
-- the SQLSTATE. No subject, address or body.
--
-- source_health gains a count of quarantined items, shown by housekeeping
-- observe, and the time a source was halted because too many were
-- quarantined (more than 5 in one run, or more than 1% of the run). A halt
-- stays until the owner clears it (context ingest --clear-quarantine-halt).
--
-- Expand-only: the previous revision never reads these, and table-level
-- grants from 002_roles.sql cover the new source_health columns.

ALTER TABLE source_health ADD COLUMN IF NOT EXISTS quarantined integer NOT NULL DEFAULT 0;
ALTER TABLE source_health ADD COLUMN IF NOT EXISTS quarantine_halted_at timestamptz;

CREATE TABLE ingest_quarantine (
    source         text NOT NULL,
    item_id        text NOT NULL CHECK (item_id ~ '^[0-9a-f]{12}$'),
    mailbox        text,
    uid            bigint,
    sqlstate       text NOT NULL CHECK (sqlstate ~ '^[0-9A-Z]{5}$'),
    first_seen_at  timestamptz NOT NULL DEFAULT now(),
    last_seen_at   timestamptz NOT NULL DEFAULT now(),
    attempts       integer NOT NULL DEFAULT 1,
    PRIMARY KEY (source, item_id)
);

-- The writer records quarantines; nothing else needs the table. No DELETE.
GRANT SELECT, INSERT, UPDATE ON ingest_quarantine TO context_writer;
GRANT SELECT ON ingest_quarantine TO context_migrator;
