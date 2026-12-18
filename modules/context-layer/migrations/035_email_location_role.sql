-- MS-11b: the role of the folder an email was seen in, recorded at ingest.
-- Nothing here sends anything, creates a role, a secret or a function.
--
-- email_locations.role (inbox | sent | archive | user) comes from SPECIAL-USE
-- (\Sent, \Archive) or, failing that, the Sent-name fallback the puller already
-- uses (imap.RoleFor); list mode applies the same rules to the configured names.
-- The class A 90-day outbound rule (store.ClassAEligibleIdentity) reads it: a
-- document is outbound mail if ANY non-superseded location has role 'sent'.
-- It is nullable: rows written under 034 have no role, and for a document with
-- no role at all the old documents.metadata->>'mailbox' name match still
-- applies (documented in docs/PRIVACY.md).
--
-- Grants are unchanged in spirit: context_writer already has table-level INSERT,
-- so it can set role when it inserts a location. Its UPDATE grant is by column
-- (raw_item_id, last_seen_at, superseded_at) and does NOT include role: a role
-- is written once and cannot be rewritten. context_processor reads it so the
-- dispatcher's claim-time eligibility check (which passes a processor-role
-- store) sees the same rows as the MCP role. Expand-only: the previous revision
-- inserts without the column and gets NULL.

ALTER TABLE email_locations
    ADD COLUMN role text CHECK (role IS NULL OR role IN ('inbox', 'sent', 'archive', 'user'));

GRANT SELECT ON email_locations TO context_processor;
