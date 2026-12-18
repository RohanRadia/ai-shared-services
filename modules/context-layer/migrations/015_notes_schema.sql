-- VL-01: derived notes index, reconciliation tables, context_notes role, and
-- the reserve-before-call spend ledger (Security Reviewer SA-002, SA-005, SA-006).
-- Expand-only: no existing table, column, grant or constraint is removed or
-- widened except the sync_requests.source CHECK, which only gains values.
--
-- NEW GRANTS (every one in this file)
--   context_notes (new role): CONNECT on the database, USAGE on schema public,
--     SELECT on schema_migrations;
--     SELECT, INSERT, UPDATE on note_files, note_chunks, notes_checkpoint,
--       notes_pending, notes_audit, reconcile_runs, reconcile_proposals,
--       reconcile_pair_decisions;
--     SELECT, INSERT, UPDATE (actual_usd, state) on llm_spend;
--     DELETE on note_chunks ONLY (no DELETE on any other table);
--     USAGE, SELECT on SEQUENCE llm_spend_id_seq;
--     EXECUTE on record_llm_cap_hit(text).
--   context_mcp: SELECT on note_files, note_chunks, reconcile_proposals;
--     UPDATE (status, pr_url, decided_by, decided_at) on reconcile_proposals
--       (not confidence or any other column);
--     SELECT, INSERT, UPDATE (actual_usd, state) on llm_spend, limited to
--       purpose embed_query by the llm_spend_mcp_purpose trigger;
--   llm_spend rows are also shaped by the llm_spend_guard trigger for every
--   role: INSERT only as 'reserved' with actual_usd NULL and `at` within one
--   minute of now(); UPDATE only reserved -> settled|failed, actual_usd >= 0
--   (0 when failed), every other column frozen (Security Reviewer SA-RPT-20261124-12 C1).
--     USAGE, SELECT on SEQUENCE llm_spend_id_seq;
--     EXECUTE on record_llm_cap_hit(text).
--     (INSERT on sync_requests is unchanged.)
--   context_retention: SELECT, DELETE on note_chunks; SELECT (blob_sha,
--     present) on note_files, so the note_chunks_retention_guard trigger can
--     refuse to delete a chunk a present file still references.
--   context_migrator: SELECT on every new table, for operations.
--   Nothing is granted to context_writer or context_processor. No DELETE on
--   any new table other than note_chunks. No grant is widened.

CREATE EXTENSION IF NOT EXISTS vector;

-- 1. Role (002 / 007 pattern) -------------------------------------------------
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_notes') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_notes LOGIN PASSWORD 'context_notes';
    ELSE
      CREATE ROLE context_notes LOGIN;
    END IF;
  END IF;
END $$;

DO $$
DECLARE
  r record;
  attrs text;
BEGIN
  FOR r IN
    SELECT rolname, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls
    FROM pg_roles WHERE rolname = 'context_notes'
  LOOP
    attrs := '';
    IF r.rolcreaterole THEN attrs := attrs || ' NOCREATEROLE'; END IF;
    IF r.rolcreatedb THEN attrs := attrs || ' NOCREATEDB'; END IF;
    IF r.rolreplication THEN attrs := attrs || ' NOREPLICATION'; END IF;
    IF r.rolbypassrls THEN attrs := attrs || ' NOBYPASSRLS'; END IF;
    IF attrs <> '' THEN
      BEGIN
        EXECUTE format('ALTER ROLE %I%s', r.rolname, attrs);
      EXCEPTION
        WHEN insufficient_privilege THEN
          RAISE EXCEPTION 'cannot alter role %: ADMIN OPTION on it is required', r.rolname;
      END;
    END IF;
  END LOOP;
END $$;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser')
     AND pg_has_role('context_notes', 'cloudsqlsuperuser', 'MEMBER') THEN
    BEGIN
      EXECUTE 'REVOKE cloudsqlsuperuser FROM context_notes';
    EXCEPTION
      WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_notes: ADMIN OPTION on cloudsqlsuperuser is required';
    END;
    IF pg_has_role('context_notes', 'cloudsqlsuperuser', 'MEMBER') THEN
      RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_notes: the executing role cannot drop a grant it did not make';
    END IF;
  END IF;
END $$;

GRANT CONNECT ON DATABASE context TO context_notes;
GRANT USAGE ON SCHEMA public TO context_notes;
GRANT SELECT ON schema_migrations TO context_notes;

-- 2. Notes index (vector-layer.md 7.1) ----------------------------------------
CREATE TABLE note_files (
  path            text PRIMARY KEY,
  blob_sha        text NOT NULL,
  commit_sha      text NOT NULL,
  note_id         text,
  note_type       text,
  status          text NOT NULL DEFAULT 'active',
  sensitivity     text,                       -- NULL = unlabelled; deliberately NO default (SA-005)
  audience        text[] NOT NULL DEFAULT '{all}',
  author_agent    text,
  task_id         text,
  superseded_by   text,
  title           text NOT NULL DEFAULT '',
  front_matter    jsonb NOT NULL DEFAULT '{}',
  note_updated    date,
  present         boolean NOT NULL DEFAULT true,
  indexed_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX note_files_note_id_idx ON note_files (note_id);
CREATE INDEX note_files_status_idx  ON note_files (status) WHERE present;
CREATE INDEX note_files_blob_idx    ON note_files (blob_sha);

CREATE TABLE note_chunks (
  blob_sha     text NOT NULL,
  ordinal      int  NOT NULL,
  embed_model  text NOT NULL,
  heading      text NOT NULL DEFAULT '',
  content      text NOT NULL,
  content_sha  text NOT NULL,
  tokens_est   int  NOT NULL,
  embedding    vector(768),
  created_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (blob_sha, ordinal, embed_model)
);
ALTER TABLE note_chunks ADD COLUMN search_vector tsvector GENERATED ALWAYS AS (
  setweight(to_tsvector('english', heading), 'A') || setweight(to_tsvector('english', content), 'B')) STORED;
CREATE INDEX note_chunks_fts_idx ON note_chunks USING gin (search_vector);
CREATE INDEX note_chunks_vec_idx ON note_chunks USING hnsw (embedding vector_cosine_ops);

CREATE TABLE notes_checkpoint (
  repo text PRIMARY KEY, last_indexed_sha text, last_indexed_committed_at timestamptz,
  chunker_version int NOT NULL, embed_model text NOT NULL,
  etag text, updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE notes_pending (
  path text PRIMARY KEY, blob_sha text NOT NULL, reason text NOT NULL,
  attempts int NOT NULL DEFAULT 1, first_seen timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE notes_audit (
  run_at timestamptz PRIMARY KEY, head_sha text NOT NULL, files int NOT NULL,
  missing int NOT NULL, stale int NOT NULL, orphan_chunks int NOT NULL, repaired int NOT NULL
);

CREATE TABLE llm_spend (
  id bigserial PRIMARY KEY, at timestamptz NOT NULL DEFAULT now(),
  purpose text NOT NULL CHECK (purpose IN ('embed_doc','embed_query','judge')),
  caller text NOT NULL,
  model text NOT NULL, run_id text,
  reserved_usd numeric(10,5) NOT NULL,
  actual_usd numeric(10,5),
  state text NOT NULL CHECK (state IN ('reserved','settled','failed')),
  CONSTRAINT llm_spend_reserved_usd_check CHECK (reserved_usd > 0 AND reserved_usd <> 'NaN'),
  CONSTRAINT llm_spend_actual_usd_check CHECK (actual_usd IS NULL OR (actual_usd >= 0 AND actual_usd <> 'NaN'))
);
CREATE INDEX llm_spend_at_idx ON llm_spend (at);
CREATE INDEX llm_spend_run_idx ON llm_spend (run_id) WHERE run_id IS NOT NULL;

-- 3. Reconciliation (memory-reconciliation.md 6) ------------------------------
CREATE TABLE reconcile_runs (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), started_at timestamptz NOT NULL DEFAULT now(),
  finished_at timestamptz, scope_from_commit text, scope_to_commit text,
  candidates int NOT NULL DEFAULT 0, judged int NOT NULL DEFAULT 0, proposed int NOT NULL DEFAULT 0,
  status text NOT NULL DEFAULT 'running' CHECK (status IN ('running','done','aborted','failed')),
  est_usd numeric(10,4) NOT NULL DEFAULT 0);
CREATE TABLE reconcile_proposals (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(), run_id uuid NOT NULL REFERENCES reconcile_runs(id),
  op text NOT NULL CHECK (op IN ('ARCHIVE','LINK','MERGE_SUGGESTION','REVIEW')),
  old_note_id text NOT NULL, old_blob text NOT NULL, new_note_id text NOT NULL, new_blob text NOT NULL,
  relation text NOT NULL, confidence real NOT NULL, evidence jsonb NOT NULL,
  auto_eligible boolean NOT NULL DEFAULT false,
  status text NOT NULL DEFAULT 'proposed' CHECK (status IN ('proposed','in_pr','applied','rejected','expired')),
  pr_url text, decided_by text, decided_at timestamptz);
CREATE TABLE reconcile_pair_decisions (
  old_blob text NOT NULL, new_blob text NOT NULL, decision text NOT NULL, decided_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (old_blob, new_blob));

-- 4. Grants -------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE ON note_files, note_chunks, notes_checkpoint, notes_pending,
  notes_audit, reconcile_runs, reconcile_proposals, reconcile_pair_decisions
  TO context_notes;
GRANT SELECT, INSERT, UPDATE (actual_usd, state) ON llm_spend TO context_notes;
GRANT DELETE ON note_chunks TO context_notes;
GRANT USAGE, SELECT ON SEQUENCE llm_spend_id_seq TO context_notes;

GRANT SELECT ON note_files, note_chunks, reconcile_proposals TO context_mcp;
GRANT UPDATE (status, pr_url, decided_by, decided_at) ON reconcile_proposals TO context_mcp;
GRANT SELECT, INSERT, UPDATE (actual_usd, state) ON llm_spend TO context_mcp;
GRANT USAGE, SELECT ON SEQUENCE llm_spend_id_seq TO context_mcp;

GRANT SELECT, DELETE ON note_chunks TO context_retention;
GRANT SELECT (blob_sha, present) ON note_files TO context_retention;

GRANT SELECT ON note_files, note_chunks, notes_checkpoint, notes_pending, notes_audit,
  llm_spend, reconcile_runs, reconcile_proposals, reconcile_pair_decisions
  TO context_migrator;

-- 5. context_mcp may only spend on query embeddings (SA-006) ------------------
CREATE FUNCTION llm_spend_mcp_purpose() RETURNS trigger LANGUAGE plpgsql AS
$$
BEGIN
  IF current_user = 'context_mcp' THEN
    IF NEW.purpose <> 'embed_query' THEN
      RAISE EXCEPTION 'llm_spend: context_mcp may only record embed_query';
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.purpose <> 'embed_query' THEN
      RAISE EXCEPTION 'llm_spend: context_mcp may only change embed_query rows';
    END IF;
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER llm_spend_mcp_purpose BEFORE INSERT OR UPDATE ON llm_spend
  FOR EACH ROW EXECUTE FUNCTION llm_spend_mcp_purpose();

-- 5b. llm_spend row lifecycle (Security Reviewer SA-RPT-20261124-12 C1) ---------------
-- Applies to every role. A reservation is born 'reserved' with no actual and
-- a current timestamp; it moves once, to settled (actual >= 0) or failed
-- (actual = 0, a call provably never sent); reserved_usd and actual_usd reject
-- NaN (a numeric NaN would sort above every cap and bypass the sums); nothing else on the row changes.
CREATE FUNCTION llm_spend_guard() RETURNS trigger LANGUAGE plpgsql AS
$$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.state <> 'reserved' OR NEW.actual_usd IS NOT NULL THEN
      RAISE EXCEPTION 'llm_spend: insert must be reserved with no actual';
    END IF;
    IF NEW.at < now() - interval '1 minute' OR NEW.at > now() + interval '1 minute' THEN
      RAISE EXCEPTION 'llm_spend: at must be within one minute of now()';
    END IF;
    IF NEW.reserved_usd IS NULL OR NEW.reserved_usd = 'NaN' OR NOT (NEW.reserved_usd > 0) THEN
      RAISE EXCEPTION 'llm_spend: reserved_usd must be a positive non-NaN amount';
    END IF;
    RETURN NEW;
  END IF;
  IF OLD.state <> 'reserved' OR NEW.state NOT IN ('settled', 'failed') THEN
    RAISE EXCEPTION 'llm_spend: only reserved -> settled|failed is allowed';
  END IF;
  IF NEW.actual_usd IS NULL OR NEW.actual_usd = 'NaN' OR NEW.actual_usd < 0 THEN
    RAISE EXCEPTION 'llm_spend: actual_usd must be a non-negative non-NaN amount';
  END IF;
  IF NEW.state = 'failed' AND NEW.actual_usd <> 0 THEN
    RAISE EXCEPTION 'llm_spend: failed means never sent, actual_usd = 0';
  END IF;
  IF NEW.id IS DISTINCT FROM OLD.id OR NEW.at IS DISTINCT FROM OLD.at
     OR NEW.purpose IS DISTINCT FROM OLD.purpose OR NEW.caller IS DISTINCT FROM OLD.caller
     OR NEW.model IS DISTINCT FROM OLD.model OR NEW.run_id IS DISTINCT FROM OLD.run_id
     OR NEW.reserved_usd IS DISTINCT FROM OLD.reserved_usd THEN
    RAISE EXCEPTION 'llm_spend: only actual_usd and state may change';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER llm_spend_guard BEFORE INSERT OR UPDATE ON llm_spend
  FOR EACH ROW EXECUTE FUNCTION llm_spend_guard();

-- 6. Retention backstop (SA-002): never delete a chunk a present file uses ----
CREATE FUNCTION note_chunks_retention_guard() RETURNS trigger LANGUAGE plpgsql AS
$$
BEGIN
  IF current_user = 'context_retention'
     AND EXISTS (SELECT 1 FROM note_files WHERE blob_sha = OLD.blob_sha AND present) THEN
    RAISE EXCEPTION 'note_chunks: chunk is referenced by a present note_files row';
  END IF;
  RETURN OLD;
END
$$;
CREATE TRIGGER note_chunks_retention_guard BEFORE DELETE ON note_chunks
  FOR EACH ROW EXECUTE FUNCTION note_chunks_retention_guard();

-- 7. llm_cap_hit is record-only (never flips status to error) -----------------
-- One fixed row in source_health, written through a function so neither
-- context_notes nor context_mcp needs a grant on source_health. The argument
-- is a cap name chosen by the caller's code, truncated; no note text.
CREATE FUNCTION record_llm_cap_hit(p_cap text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
  INSERT INTO source_health (source, status, last_error, last_error_at, updated_at)
  VALUES ('llm_spend', 'ok', 'llm_cap_hit: ' || left(coalesce(p_cap, ''), 40), now(), now())
  ON CONFLICT (source) DO UPDATE SET
    last_error = EXCLUDED.last_error, last_error_at = now(), updated_at = now();
END
$$;
REVOKE ALL ON FUNCTION record_llm_cap_hit(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION record_llm_cap_hit(text) TO context_notes, context_mcp;

-- Own the definer function so a migration run as the bootstrap user does not
-- leave it running as a superuser. context_migrator already owns source_health
-- after 002_roles. The 002 GRANT lets the executor SET ROLE / ALTER OWNER.
ALTER FUNCTION record_llm_cap_hit(text) OWNER TO context_migrator;

-- 8. sync_now sources (expand only) -------------------------------------------
ALTER TABLE sync_requests DROP CONSTRAINT sync_requests_source_check;
ALTER TABLE sync_requests ADD CONSTRAINT sync_requests_source_check
  CHECK (source IN ('icloud_mail','icloud_calendar','icloud_contacts','notes','reconcile'));
