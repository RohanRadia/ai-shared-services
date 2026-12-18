-- MS-00a: WhatsApp group sender identity join.
--
-- A WhatsApp-only person can be re-parented onto the one contacts-sourced
-- person that holds the sender's exact E.164 number. Every such merge is
-- recorded here so the owner can split it exactly (context people-unmerge).
-- Rows hold ids and codes only: no number, JID, name or message text.
--
-- NEW GRANTS (every one in this file; least privilege)
--   context_processor : SELECT, INSERT person_merges, person_merge_items
--                       (the join runs in Finish and in the backfill);
--                       column-level INSERT/UPDATE on identities that excludes
--                       owner_confirmed_at, so the processor can never mark an
--                       identity as owner-confirmed (021).
--   context_retention : the owner role (purge, un-merge, confirm). SELECT and
--                       DELETE on the ledger and audit (erasure); UPDATE of
--                       undone_at/undone_by on person_merges; UPDATE of
--                       person_id/confirmed/owner_confirmed_at on identities
--                       and of person_id on documents; INSERT on identity_audit.
--   context_mcp       : none on the new tables. It already has SELECT on
--                       people, identities and documents (sender object).
--   context_writer    : none.
--   context_migrator  : SELECT (tables are owned by it).
-- Nobody gets TRUNCATE. context_writer and context_processor keep no DELETE.

-- An identity is "owner-confirmed" only when an owner action set this column.
-- identities.confirmed also covers the owner's own e-mail addresses, so class A
-- (MS-02) tests this column, not confirmed alone.
ALTER TABLE identities ADD COLUMN owner_confirmed_at timestamptz;

CREATE TABLE person_merges (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    from_person       uuid NOT NULL REFERENCES people (id) ON DELETE CASCADE,
    into_person       uuid NOT NULL REFERENCES people (id) ON DELETE CASCADE,
    phone_identity_id uuid REFERENCES identities (id) ON DELETE SET NULL,
    reason            text NOT NULL CHECK (reason ~ '^[a-z_]{1,40}$'),
    origin            text NOT NULL CHECK (origin IN ('ingest', 'backfill', 'contact_arrival')),
    created_at        timestamptz NOT NULL DEFAULT now(),
    undone_at         timestamptz,
    undone_by         text CHECK (undone_by IS NULL OR undone_by ~ '^[a-z_]{1,40}$'),
    CHECK (from_person <> into_person)
);

-- One open merge per pair; an undone pair stays as a tombstone so the same
-- merge is not re-made by the next ingest or backfill ("owner_split").
CREATE UNIQUE INDEX person_merges_open_pair ON person_merges (from_person, into_person) WHERE undone_at IS NULL;
CREATE INDEX person_merges_pair_idx ON person_merges (from_person, into_person);
CREATE INDEX person_merges_into_idx ON person_merges (into_person);

-- What a merge moved: exactly one of identity_id, document_id per row. The
-- previous owner is always person_merges.from_person.
CREATE TABLE person_merge_items (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    merge_id    uuid NOT NULL REFERENCES person_merges (id) ON DELETE CASCADE,
    identity_id uuid REFERENCES identities (id) ON DELETE CASCADE,
    document_id uuid REFERENCES documents (id) ON DELETE CASCADE,
    CHECK ((identity_id IS NULL) <> (document_id IS NULL))
);
CREATE INDEX person_merge_items_merge_idx ON person_merge_items (merge_id);
CREATE INDEX person_merge_items_identity_idx ON person_merge_items (identity_id);
CREATE INDEX person_merge_items_document_idx ON person_merge_items (document_id);

-- Owner actions on identities. Codes and ids only. No FKs: an audit row must
-- survive nothing but an explicit erasure (purge deletes rows whose ids it
-- erased), and it holds no personal data once those rows are gone.
CREATE TABLE identity_audit (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at          timestamptz NOT NULL DEFAULT now(),
    action      text NOT NULL CHECK (action IN ('unmerge', 'confirm')),
    code        text NOT NULL CHECK (code ~ '^[a-z_]{1,40}$'),
    merge_id    uuid,
    person_id   uuid,
    identity_id uuid,
    n           integer NOT NULL DEFAULT 0
);

GRANT SELECT ON person_merges, person_merge_items, identity_audit TO context_migrator;

GRANT SELECT, INSERT ON person_merges, person_merge_items TO context_processor;
GRANT USAGE, SELECT ON SEQUENCE person_merge_items_id_seq TO context_processor;

GRANT SELECT, DELETE ON person_merges, person_merge_items, identity_audit TO context_retention;
GRANT UPDATE (undone_at, undone_by) ON person_merges TO context_retention;
GRANT INSERT ON identity_audit TO context_retention;
GRANT USAGE, SELECT ON SEQUENCE identity_audit_id_seq TO context_retention;
GRANT UPDATE (person_id, confirmed, owner_confirmed_at) ON identities TO context_retention;
GRANT UPDATE (person_id) ON documents TO context_retention;
