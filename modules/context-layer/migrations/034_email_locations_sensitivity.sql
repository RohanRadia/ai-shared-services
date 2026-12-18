-- MS-11: where each stored email came from, and a sensitivity label that mail
-- cannot lower. NOTHING in this file sends anything, creates a role, a secret or
-- a function, or changes how the worker reads mail by itself (IMAP_FOLDER_MODE
-- stays "list" until a reviewed env change).
--
-- 1. email_locations (AC2). Dedupe stays on Message-ID: one raw_items row and one
--    document per message (source_id 'mid:<Message-ID>'). Every place the
--    message was seen is a row here, keyed UNIQUE (folder, uidvalidity, uid).
--    documents.raw_item_id is UNIQUE, so raw_item_id identifies the document;
--    the row is written when the item lands (before the processor has made the
--    document), which is why it points at raw_items. ON DELETE CASCADE from
--    raw_items means a purge or a tombstone that deletes the raw row (and its
--    document) deletes the locations in the same statement.
--    UIDVALIDITY change (AC3): a row for the same folder under an older
--    uidvalidity is stamped superseded_at (marked, not deleted) the first time a
--    row for a newer one is written. Readers use the rows with superseded_at NULL.
-- 2. documents.sensitivity (AC7). Every document is 'personal' (fail closed).
--    The CHECK has no value below 'personal', the column default is 'personal',
--    and no ingest code writes the column. 'confidential' is allowed by the
--    CHECK only so a later, separately decided label needs no table rewrite.
--
-- Expand-only: a revision that predates this file inserts documents without the
-- column and gets the default 'personal'.

CREATE TABLE email_locations (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    raw_item_id    uuid NOT NULL REFERENCES raw_items (id) ON DELETE CASCADE,
    folder         text NOT NULL CHECK (folder <> '' AND length(folder) <= 1024),
    uidvalidity    bigint NOT NULL CHECK (uidvalidity > 0),
    uid            bigint NOT NULL CHECK (uid > 0),
    first_seen_at  timestamptz NOT NULL DEFAULT now(),
    last_seen_at   timestamptz NOT NULL DEFAULT now(),
    superseded_at  timestamptz,
    UNIQUE (folder, uidvalidity, uid)
);
CREATE INDEX email_locations_raw_idx ON email_locations (raw_item_id);

-- The writer records locations when it lands mail; it never deletes (cascade
-- from retention's DELETE on raw_items does that).
GRANT SELECT, INSERT ON email_locations TO context_writer;
GRANT UPDATE (raw_item_id, last_seen_at, superseded_at) ON email_locations TO context_writer;
-- Read side: the corpus role may read it (no MCP tool exposes it yet).
GRANT SELECT ON email_locations TO context_mcp;

ALTER TABLE documents
    ADD COLUMN sensitivity text NOT NULL DEFAULT 'personal'
    CHECK (sensitivity IN ('personal', 'confidential'));
