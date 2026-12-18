-- MS-01: outbox and send_audit foundations (messaging-send v2 / v2.1 / v2.2).
-- Driven by F06, F07, F08, F11; C-07, C-08, C-09 (and C-02's removal of
-- recipient_seen). NOTHING in this file can send a message: it adds tables,
-- a kill-switch row that defaults to DISABLED, and transition functions.
-- No dispatcher exists yet (MS-03 mail, MS-04 WhatsApp) and no provider
-- credential is created here.
--
-- Shape
--   Schemas outbox and send_audit, and every table and function in them, are
--   owned by context_outbox_owner, a NOLOGIN role that is not the migrator and
--   not a superuser. The migration builds them under SET LOCAL ROLE, so there
--   are no ALTER ... OWNER statements to forget.
--   No login role holds any privilege on any table in either schema. Every
--   read and write goes through a SECURITY DEFINER function with
--   SET search_path = pg_catalog, <schema>, pg_temp, schema-qualified names,
--   no dynamic SQL, and EXECUTE revoked from PUBLIC and granted by name.
--   Login roles get USAGE on schema outbox only; none gets USAGE on send_audit.
--   send_audit.audit_append is executable by nobody except its owner: it is
--   reached only from inside the outbox transition functions, in the same
--   transaction as the state change (F06 / C-07).
--
-- NEW ROLES
--   context_outbox_owner : NOLOGIN. Owns both schemas. context_migrator is a
--     member WITH INHERIT FALSE, SET TRUE so a later migration can SET ROLE to
--     alter these objects, while has_*_privilege for the migrator stays false.
--   context_dispatcher   : LOGIN (002 / 015 pattern). The one worker process
--     that will send. No DSN secret, Terraform user or pool exists yet (MS-03/04).
--
-- NEW GRANTS (every one in this file). Function names are in schema outbox.
--   context_dispatcher : CONNECT; USAGE on schema outbox; EXECUTE on
--       outbox_claim, outbox_store_raw_mime, outbox_mark_sent,
--       outbox_mark_unknown, outbox_mark_failed, outbox_approve_selfchat,
--       outbox_reject_selfchat, outbox_send_caps_check, outbox_expire_due,
--       outbox_reap_stale, outbox_resolve_unknown, outbox_link_raw,
--       outbox_provider_lookup, outbox_control_enabled, outbox_control_get,
--       outbox_control_trip.
--   context_mcp        : USAGE on schema outbox; EXECUTE on outbox_create_draft,
--       outbox_approve_token, outbox_cancel, outbox_reject, outbox_get,
--       outbox_list, outbox_get_for_approval, outbox_audit_list,
--       outbox_control_get, outbox_control_disable, outbox_control_trip.
--   context_owner     : (the login role from 023; no second owner role is
--       created here) USAGE on schema outbox; EXECUTE on
--       outbox_control_enable (the ONLY enable path), outbox_control_disable,
--       outbox_control_get, outbox_resolve_unknown (the owner marks failed),
--       outbox_audit_verify (read-only; the enable challenge shows the tip).
--   context_retention  : USAGE on schema outbox; EXECUTE on
--       outbox_control_disable, outbox_control_get, outbox_control_trip,
--       outbox_audit_verify, outbox_audit_purge, outbox_purge_bodies,
--       outbox_tip_get, outbox_tip_record (AC8 anchor). It can
--       NOT enable and has no audit-owner path.
--   context_writer     : USAGE on schema outbox; EXECUTE on outbox_link_raw,
--       outbox_provider_lookup (own-send echo join at landing).
--   context_processor  : USAGE on schema outbox; EXECUTE on outbox_link_document,
--       outbox_provider_lookup.
--   context_notes, context_migrator : nothing (migrator: membership only).
--   Nobody gets a table privilege. Nobody but the owner gets EXECUTE on
--   audit_append, row_digest, audit_verify, audit_purge or any _internal helper.

-- 1. Roles ----------------------------------------------------------------------
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_outbox_owner') THEN
    CREATE ROLE context_outbox_owner NOLOGIN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_dispatcher') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_dispatcher LOGIN PASSWORD 'context_dispatcher';
    ELSE
      CREATE ROLE context_dispatcher LOGIN;
    END IF;
  END IF;
END $$;

DO $$
DECLARE
  r record;
  attrs text;
BEGIN
  FOR r IN
    SELECT rolname, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls, rolcanlogin
    FROM pg_roles WHERE rolname IN ('context_outbox_owner', 'context_dispatcher')
  LOOP
    attrs := '';
    IF r.rolcreaterole THEN attrs := attrs || ' NOCREATEROLE'; END IF;
    IF r.rolcreatedb THEN attrs := attrs || ' NOCREATEDB'; END IF;
    IF r.rolreplication THEN attrs := attrs || ' NOREPLICATION'; END IF;
    IF r.rolbypassrls THEN attrs := attrs || ' NOBYPASSRLS'; END IF;
    IF r.rolname = 'context_outbox_owner' AND r.rolcanlogin THEN attrs := attrs || ' NOLOGIN'; END IF;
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
DECLARE
  r text;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser') THEN
    RETURN;
  END IF;
  FOREACH r IN ARRAY ARRAY['context_outbox_owner', 'context_dispatcher']
  LOOP
    IF NOT pg_has_role(r, 'cloudsqlsuperuser', 'MEMBER') THEN
      CONTINUE;
    END IF;
    BEGIN
      EXECUTE format('REVOKE cloudsqlsuperuser FROM %I', r);
    EXCEPTION
      WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from %: ADMIN OPTION on cloudsqlsuperuser is required', r;
    END;
    IF pg_has_role(r, 'cloudsqlsuperuser', 'MEMBER') THEN
      RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from %: the executing role cannot drop a grant it did not make', r;
    END IF;
  END LOOP;
END $$;

DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO context_dispatcher', current_database());
END $$;

-- The executing role (Cloud SQL's postgres is not a superuser) must be able to
-- SET ROLE to the owner to build the objects. INHERIT FALSE keeps owner
-- privileges out of its has_function_privilege answers. The migrator gets the
-- same non-inheriting membership for later DDL.
DO $$
DECLARE
  exec_super boolean;
BEGIN
  SELECT rolsuper INTO exec_super FROM pg_roles WHERE rolname = current_user;
  IF NOT exec_super AND NOT pg_has_role(current_user, 'context_outbox_owner', 'SET') THEN
    EXECUTE format('GRANT context_outbox_owner TO %I WITH INHERIT FALSE, SET TRUE', current_user);
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_migrator')
     AND current_user <> 'context_migrator'
     AND NOT pg_has_role('context_migrator', 'context_outbox_owner', 'SET') THEN
    GRANT context_outbox_owner TO context_migrator WITH INHERIT FALSE, SET TRUE;
  END IF;
END $$;

-- New schemas need CREATE on the database. When context_migrator runs this file
-- (it is not a superuser and does not own the database) Cloud SQL's postgres
-- must grant it once, before this migration, like the CREATE ON SCHEMA public
-- grant 011 needs: GRANT CREATE ON DATABASE <db> TO context_migrator (docs/SETUP.md).
DO $$
BEGIN
  IF NOT has_database_privilege(current_user, current_database(), 'CREATE') THEN
    RAISE EXCEPTION 'migration 025 needs CREATE on database % for role %: run GRANT CREATE ON DATABASE % TO % as the database owner once (docs/SETUP.md)',
      current_database(), current_user, current_database(), current_user;
  END IF;
END $$;

CREATE SCHEMA outbox AUTHORIZATION context_outbox_owner;
CREATE SCHEMA send_audit AUTHORIZATION context_outbox_owner;

SET LOCAL ROLE context_outbox_owner;

-- Functions created from here on carry no PUBLIC execute.
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 2. send_audit: append-only, hash-chained evidence (C-07) ---------------------
-- No recipient_hash and no recipient of any kind (C-02 / C-07): the audit needs
-- draft id, actor, event, class and content_sha256. detail holds codes only
-- (audit_append rejects anything that is not a short code, number or boolean).
CREATE TABLE send_audit.events (
  id           bigint PRIMARY KEY,
  at           timestamptz NOT NULL,
  draft_id     uuid,
  actor        text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  -- 'owner_selfchat' is deliberately not a class: a self-chat approval is made by the
  -- dispatcher role and is recorded as 'dispatcher' with detail via=selfchat (SA-RPT-27 F1).
  actor_class  text NOT NULL CHECK (actor_class IN ('client', 'dispatcher', 'owner_cli', 'system', 'ingest')),
  event        text NOT NULL CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked',
                                              'unknown', 'failed', 'cancelled', 'expired', 'kill_switch', 'policy_denied')),
  from_state   text,
  to_state     text,
  channel      text CHECK (channel IN ('whatsapp', 'email')),
  risk_class   text,
  content_sha256 text CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
  detail       jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(detail) = 'object'),
  prev_hash    text NOT NULL,
  row_hash     text NOT NULL
);
CREATE INDEX events_draft_idx ON send_audit.events (draft_id) WHERE draft_id IS NOT NULL;

-- One row. After the 400-day purge removes the oldest rows, the chain starts
-- from the last purged row's id and hash. Initially: id 0, 64 zeros.
CREATE TABLE send_audit.chain_base (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  base_id   bigint NOT NULL,
  base_hash text NOT NULL
);
INSERT INTO send_audit.chain_base (base_id, base_hash) VALUES (0, repeat('0', 64));

CREATE FUNCTION send_audit.row_digest(
  p_id bigint, p_prev text, p_at timestamptz, p_draft uuid, p_actor text, p_actor_class text,
  p_event text, p_from text, p_to text, p_channel text, p_risk text, p_sha text, p_detail jsonb)
RETURNS text LANGUAGE sql STABLE
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
  SELECT pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(
    pg_catalog.jsonb_build_array(
      p_prev, p_id,
      pg_catalog.to_char(p_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
      p_draft::text, p_actor, p_actor_class, p_event, p_from, p_to, p_channel, p_risk, p_sha, p_detail)::text,
    'UTF8')), 'hex')
$$;

-- A BEFORE trigger (an AFTER trigger would have to UPDATE the row, which the
-- append-only guard forbids). The transaction-scoped advisory lock serialises
-- appenders until commit, so chain order equals commit order. id is assigned
-- here (gapless) for the same reason; an identity column would be handed out
-- before the lock and could land out of order.
CREATE FUNCTION send_audit.events_chain() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
DECLARE
  v_id bigint;
  v_hash text;
BEGIN
  PERFORM pg_catalog.pg_advisory_xact_lock(7143210);
  SELECT e.id, e.row_hash INTO v_id, v_hash FROM send_audit.events e ORDER BY e.id DESC LIMIT 1;
  IF NOT FOUND THEN
    SELECT b.base_id, b.base_hash INTO v_id, v_hash FROM send_audit.chain_base b;
  END IF;
  NEW.id := v_id + 1;
  NEW.prev_hash := v_hash;
  NEW.at := pg_catalog.clock_timestamp();
  NEW.row_hash := send_audit.row_digest(NEW.id, NEW.prev_hash, NEW.at, NEW.draft_id, NEW.actor, NEW.actor_class,
                                        NEW.event, NEW.from_state, NEW.to_state, NEW.channel, NEW.risk_class,
                                        NEW.content_sha256, NEW.detail);
  RETURN NEW;
END
$$;
CREATE TRIGGER events_chain BEFORE INSERT ON send_audit.events
  FOR EACH ROW EXECUTE FUNCTION send_audit.events_chain();

-- Second layer under the grants: no UPDATE, no TRUNCATE, and DELETE only from
-- the owner's purge function inside its own transaction.
CREATE FUNCTION send_audit.events_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
BEGIN
  IF TG_OP = 'DELETE'
     AND current_user = 'context_outbox_owner'
     AND pg_catalog.current_setting('send_audit.purging', true) = 'on' THEN
    RETURN OLD;
  END IF;
  RAISE EXCEPTION 'send_audit.events is append-only';
END
$$;
CREATE TRIGGER events_guard BEFORE UPDATE OR DELETE ON send_audit.events
  FOR EACH ROW EXECUTE FUNCTION send_audit.events_guard();
CREATE TRIGGER events_no_truncate BEFORE TRUNCATE ON send_audit.events
  FOR EACH STATEMENT EXECUTE FUNCTION send_audit.events_guard();

CREATE FUNCTION send_audit.chain_base_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
BEGIN
  IF TG_OP = 'UPDATE'
     AND current_user = 'context_outbox_owner'
     AND pg_catalog.current_setting('send_audit.purging', true) = 'on' THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'send_audit.chain_base moves only with the 400-day purge';
END
$$;
CREATE TRIGGER chain_base_guard BEFORE INSERT OR UPDATE OR DELETE ON send_audit.chain_base
  FOR EACH ROW EXECUTE FUNCTION send_audit.chain_base_guard();
-- The seed row above was inserted before the guard existed.

-- The only writer. Owner-only EXECUTE; called from the transition functions.
CREATE FUNCTION send_audit.audit_append(
  p_draft_id uuid, p_actor text, p_actor_class text, p_event text, p_from_state text, p_to_state text,
  p_channel text, p_risk_class text, p_content_sha256 text, p_detail jsonb DEFAULT '{}')
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
DECLARE
  v_key text;
  v_val jsonb;
  v_id bigint;
BEGIN
  IF p_detail IS NULL OR pg_catalog.jsonb_typeof(p_detail) <> 'object' THEN
    RAISE EXCEPTION 'audit_detail_invalid';
  END IF;
  FOR v_key, v_val IN SELECT d.key, d.value FROM pg_catalog.jsonb_each(p_detail) d LOOP
    IF v_key !~ '^[a-z0-9_]{1,40}$' THEN
      RAISE EXCEPTION 'audit_detail_invalid';
    END IF;
    IF pg_catalog.jsonb_typeof(v_val) = 'string' THEN
      IF (v_val #>> '{}') !~ '^[A-Za-z0-9_.:-]{0,64}$' THEN
        RAISE EXCEPTION 'audit_detail_invalid';
      END IF;
    ELSIF pg_catalog.jsonb_typeof(v_val) NOT IN ('number', 'boolean', 'null') THEN
      RAISE EXCEPTION 'audit_detail_invalid';
    END IF;
  END LOOP;
  INSERT INTO send_audit.events (at, draft_id, actor, actor_class, event, from_state, to_state, channel,
                                 risk_class, content_sha256, detail, prev_hash, row_hash)
  VALUES (pg_catalog.now(), p_draft_id, p_actor, p_actor_class, p_event, p_from_state, p_to_state, p_channel,
          p_risk_class, p_content_sha256, p_detail, '', '')
  RETURNING id INTO v_id;
  RETURN v_id;
END
$$;

-- Walks the chain from chain_base. Detects a modified row, a broken link, a
-- gap (deleted middle row) and, given the last logged tip, a deleted or
-- replaced tail. Read-only.
CREATE FUNCTION send_audit.audit_verify(p_expected_id bigint DEFAULT NULL, p_expected_hash text DEFAULT NULL)
RETURNS TABLE (ok boolean, reason text, bad_id bigint, row_count bigint, tip_id bigint, tip_hash text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
DECLARE
  r record;
  v_base_id bigint;
  v_base_hash text;
  v_prev_id bigint;
  v_prev_hash text;
  v_n bigint := 0;
  v_bad bigint;
  v_reason text;
  v_exp_hash text;
BEGIN
  SELECT b.base_id, b.base_hash INTO v_base_id, v_base_hash FROM send_audit.chain_base b;
  v_prev_id := v_base_id;
  v_prev_hash := v_base_hash;
  FOR r IN SELECT e.* FROM send_audit.events e ORDER BY e.id LOOP
    v_n := v_n + 1;
    IF v_reason IS NULL THEN
      IF r.id <> v_prev_id + 1 THEN
        v_reason := 'gap'; v_bad := r.id;
      ELSIF r.prev_hash <> v_prev_hash THEN
        v_reason := 'broken_link'; v_bad := r.id;
      ELSIF r.row_hash <> send_audit.row_digest(r.id, r.prev_hash, r.at, r.draft_id, r.actor, r.actor_class, r.event,
                                                r.from_state, r.to_state, r.channel, r.risk_class,
                                                r.content_sha256, r.detail) THEN
        v_reason := 'modified_row'; v_bad := r.id;
      END IF;
    END IF;
    v_prev_id := r.id;
    v_prev_hash := r.row_hash;
  END LOOP;
  IF v_reason IS NULL AND p_expected_id IS NOT NULL THEN
    IF v_prev_id < p_expected_id THEN
      v_reason := 'tail_truncated'; v_bad := p_expected_id;
    ELSIF p_expected_id >= v_base_id THEN
      IF p_expected_id = v_base_id THEN
        v_exp_hash := v_base_hash;
      ELSE
        SELECT e.row_hash INTO v_exp_hash FROM send_audit.events e WHERE e.id = p_expected_id;
      END IF;
      IF v_exp_hash IS DISTINCT FROM p_expected_hash THEN
        v_reason := 'tip_mismatch'; v_bad := p_expected_id;
      END IF;
    END IF;
  END IF;
  RETURN QUERY SELECT v_reason IS NULL, COALESCE(v_reason, 'ok'), v_bad, v_n, v_prev_id, v_prev_hash;
END
$$;

-- 400-day retention. The policy allows only at < now() - 400 days; the oldest
-- contiguous prefix is deleted and chain_base moves to its last row, so the
-- remaining chain still verifies.
CREATE FUNCTION send_audit.audit_purge(p_days integer DEFAULT 400)
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
DECLARE
  v_last_id bigint;
  v_last_hash text;
  v_n bigint;
BEGIN
  IF p_days IS NULL OR p_days < 400 THEN
    RAISE EXCEPTION 'retention_floor';
  END IF;
  PERFORM pg_catalog.pg_advisory_xact_lock(7143210);
  -- Moving chain_base to the last purged row's hash would launder tampering in
  -- the purged range, so the whole chain must verify first (Architect 51-r1 S2).
  IF NOT (SELECT v.ok FROM send_audit.audit_verify() v) THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;
  SELECT e.id, e.row_hash INTO v_last_id, v_last_hash
  FROM send_audit.events e
  WHERE e.at < pg_catalog.now() - pg_catalog.make_interval(days => p_days)
  ORDER BY e.id DESC LIMIT 1;
  IF NOT FOUND THEN
    RETURN 0;
  END IF;
  PERFORM pg_catalog.set_config('send_audit.purging', 'on', true);
  UPDATE send_audit.chain_base SET base_id = v_last_id, base_hash = v_last_hash;
  DELETE FROM send_audit.events e WHERE e.id <= v_last_id;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  PERFORM pg_catalog.set_config('send_audit.purging', 'off', true);
  RETURN v_n;
END
$$;

-- 3. outbox: operational intent and state (v2 section 8.1) ---------------------
CREATE TABLE outbox.limits (
  name  text PRIMARY KEY,
  value integer NOT NULL CHECK (value > 0)
);
INSERT INTO outbox.limits (name, value) VALUES
  ('pending_cap', 5),               -- global drafts awaiting approval (C-09)
  ('drafts_per_client_hour', 20),   -- per client, any state (C-09)
  ('email_per_day', 20), ('email_per_hour', 5),
  ('whatsapp_per_day', 30), ('whatsapp_per_hour', 6), ('whatsapp_per_10min', 3),
  ('reaction_per_day', 60),
  ('draft_ttl_hours', 24), ('approved_ttl_minutes', 60);

-- Names allowed on the token approval path. There is no bot approver (D1/F01):
-- a client named grokbot-approver, or any DraftTools client, is simply absent.
CREATE TABLE outbox.approver_names (
  name text PRIMARY KEY CHECK (name ~ '^[a-z0-9_.:-]{1,64}$')
);
INSERT INTO outbox.approver_names (name) VALUES ('owner-approver');

CREATE TABLE outbox.transitions (
  from_state text NOT NULL,
  to_state   text NOT NULL,
  PRIMARY KEY (from_state, to_state)
);
INSERT INTO outbox.transitions (from_state, to_state) VALUES
  ('draft', 'approved'), ('draft', 'cancelled'), ('draft', 'expired'),
  ('approved', 'sending'), ('approved', 'expired'), ('approved', 'cancelled'),
  ('sending', 'sent'), ('sending', 'unknown'), ('sending', 'failed'),
  ('unknown', 'sent'), ('unknown', 'failed');

CREATE TABLE outbox.control (
  channel            text PRIMARY KEY CHECK (channel IN ('whatsapp', 'email')),
  enabled            boolean NOT NULL DEFAULT false,
  reason             text,
  changed_by         text,
  changed_at         timestamptz NOT NULL DEFAULT now(),
  consecutive_errors integer NOT NULL DEFAULT 0,
  tripped_code       text
);
-- Default DISABLED for both channels. A later migration must not touch these.
INSERT INTO outbox.control (channel, enabled, reason, changed_by)
VALUES ('whatsapp', false, 'default_disabled', 'migration'), ('email', false, 'default_disabled', 'migration');

CREATE TABLE outbox.items (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  channel             text NOT NULL CHECK (channel IN ('whatsapp', 'email')),
  kind                text NOT NULL CHECK (kind IN ('message', 'reply', 'reaction', 'email_new', 'email_reply',
                                                    'email_reply_all', 'email_forward', 'edit', 'delete', 'mark_read',
                                                    'move', 'approval_preview')),
  state               text NOT NULL DEFAULT 'draft'
                      CHECK (state IN ('draft', 'approved', 'sending', 'sent', 'unknown', 'failed', 'cancelled', 'expired')),
  created_by          text NOT NULL CHECK (created_by ~ '^[a-z0-9_.:-]{1,64}$'),
  approved_by         text CHECK (approved_by ~ '^[a-z0-9_.:-]{1,64}$'),
  approval_path       text CHECK (approval_path IN ('owner_selfchat', 'owner_token')),
  idempotency_key     text NOT NULL CHECK (idempotency_key ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  -- Class C (a phone number that is not a contact) is not approved: no row can hold it.
  risk_class          text NOT NULL CHECK (risk_class IN ('A', 'B', 'E', 'F', 'G', 'H', 'I')),
  target              jsonb NOT NULL,
  ref_document_id     uuid,
  ref_provider_id     text,
  payload             jsonb NOT NULL,
  content_sha256      text NOT NULL CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
  -- Write-ahead provider id (v2 section 10): a WhatsApp message id or an SMTP
  -- Message-ID chosen BEFORE the provider call, written with state 'sending'.
  provider_id         text,
  provider_chat_jid   text,
  -- approval_preview rows only: the draft this preview asks the owner about. The
  -- self-chat approval must quote a preview bound to its own draft (MS-05 creates them).
  preview_for         uuid REFERENCES outbox.items (id),
  raw_mime            bytea,
  lease_until         timestamptz,
  attempts            integer NOT NULL DEFAULT 0,
  raw_item_id         uuid,
  document_id         uuid,
  linked_at           timestamptz,
  link_method         text CHECK (link_method IN ('write_ahead', 'echo', 'sent_folder', 'heuristic')),
  result_code         text CHECK (result_code ~ '^[a-z0-9_]{1,40}$'),
  created_at          timestamptz NOT NULL DEFAULT now(),
  expires_at          timestamptz NOT NULL,
  approved_at         timestamptz,
  approved_expires_at timestamptz,
  claimed_at          timestamptz,
  sent_at             timestamptz,
  terminal_at         timestamptz,
  bodies_purged_at    timestamptz,
  UNIQUE (created_by, idempotency_key),
  CHECK ((approval_path IS NULL) = (approved_by IS NULL)),
  CHECK (preview_for IS NULL OR kind = 'approval_preview'),
  CHECK (state NOT IN ('sending', 'sent', 'unknown') OR provider_id IS NOT NULL)
);
-- The join key for own sends coming back through ingest, from either side.
CREATE UNIQUE INDEX items_provider_id_key ON outbox.items (provider_id) WHERE provider_id IS NOT NULL;
CREATE INDEX items_claim_idx ON outbox.items (channel, state, approved_at);
CREATE INDEX items_created_by_idx ON outbox.items (created_by, created_at);
CREATE INDEX items_claimed_idx ON outbox.items (channel, claimed_at) WHERE claimed_at IS NOT NULL;
CREATE INDEX items_terminal_idx ON outbox.items (terminal_at) WHERE terminal_at IS NOT NULL AND bodies_purged_at IS NULL;

-- Defence in depth under the grants (there are none for login roles).
CREATE FUNCTION outbox.items_insert_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.state <> 'draft' THEN
    RAISE EXCEPTION 'illegal_transition';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER items_insert_guard BEFORE INSERT ON outbox.items
  FOR EACH ROW EXECUTE FUNCTION outbox.items_insert_guard();

CREATE FUNCTION outbox.items_update_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.id <> OLD.id OR NEW.channel <> OLD.channel OR NEW.kind <> OLD.kind
     OR NEW.created_by <> OLD.created_by OR NEW.idempotency_key <> OLD.idempotency_key
     OR NEW.risk_class <> OLD.risk_class OR NEW.content_sha256 <> OLD.content_sha256
     OR NEW.created_at <> OLD.created_at OR NEW.expires_at <> OLD.expires_at THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF (NEW.target IS DISTINCT FROM OLD.target OR NEW.payload IS DISTINCT FROM OLD.payload
      OR NEW.ref_document_id IS DISTINCT FROM OLD.ref_document_id)
     AND NOT (OLD.bodies_purged_at IS NULL AND NEW.bodies_purged_at IS NOT NULL) THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF NEW.preview_for IS DISTINCT FROM OLD.preview_for THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF OLD.provider_id IS NOT NULL AND NEW.provider_id IS DISTINCT FROM OLD.provider_id THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF OLD.raw_mime IS NOT NULL AND NEW.raw_mime IS DISTINCT FROM OLD.raw_mime
     AND NOT (OLD.bodies_purged_at IS NULL AND NEW.bodies_purged_at IS NOT NULL AND NEW.raw_mime IS NULL) THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF OLD.approved_by IS NOT NULL AND (NEW.approved_by IS DISTINCT FROM OLD.approved_by
                                      OR NEW.approval_path IS DISTINCT FROM OLD.approval_path) THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF NEW.state <> OLD.state AND NOT EXISTS (
       SELECT 1 FROM outbox.transitions t WHERE t.from_state = OLD.state AND t.to_state = NEW.state) THEN
    RAISE EXCEPTION 'illegal_transition';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER items_update_guard BEFORE UPDATE ON outbox.items
  FOR EACH ROW EXECUTE FUNCTION outbox.items_update_guard();

CREATE FUNCTION outbox.no_delete_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  RAISE EXCEPTION 'outbox rows are never deleted; bodies are scrubbed by outbox_purge_bodies';
END
$$;
CREATE TRIGGER items_no_delete BEFORE DELETE ON outbox.items
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER items_no_truncate BEFORE TRUNCATE ON outbox.items
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER control_no_delete BEFORE DELETE ON outbox.control
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER control_no_truncate BEFORE TRUNCATE ON outbox.control
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

-- 4. Helpers (owner only) -------------------------------------------------------
CREATE FUNCTION outbox._limit(p_name text) RETURNS integer LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT l.value FROM outbox.limits l WHERE l.name = p_name $$;

-- Canonical hash over target, payload and ref. jsonb text is canonical in
-- Postgres (key order is fixed), so claim can recompute exactly what create stored.
CREATE FUNCTION outbox.content_digest(p_target jsonb, p_payload jsonb, p_ref uuid) RETURNS text
LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(
    pg_catalog.jsonb_build_array(p_target, p_payload, COALESCE(p_ref::text, ''))::text, 'UTF8')), 'hex')
$$;

-- Who is calling, from the session role (SECURITY DEFINER changes current_user,
-- not session_user). Used only to label the audit class.
CREATE FUNCTION outbox._caller_class() RETURNS text LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT CASE session_user
    WHEN 'context_owner' THEN 'owner_cli'
    WHEN 'context_dispatcher' THEN 'dispatcher'
    WHEN 'context_mcp' THEN 'client'
    WHEN 'context_writer' THEN 'ingest'
    WHEN 'context_processor' THEN 'ingest'
    ELSE 'system' END
$$;

CREATE FUNCTION outbox._check_actor(p_actor text) RETURNS void LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_actor IS NULL OR p_actor !~ '^[a-z0-9_.:-]{1,64}$' THEN
    RAISE EXCEPTION 'invalid_actor';
  END IF;
END
$$;

CREATE FUNCTION outbox._check_channel(p_channel text) RETURNS void LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_channel IS NULL OR p_channel NOT IN ('whatsapp', 'email') THEN
    RAISE EXCEPTION 'invalid_channel';
  END IF;
END
$$;

CREATE FUNCTION outbox._check_code(p_code text) RETURNS void LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_code IS NULL OR p_code !~ '^[a-z0-9_]{1,40}$' THEN
    RAISE EXCEPTION 'invalid_code';
  END IF;
END
$$;

-- Result codes the dispatcher may put on a row and into the permanent audit
-- (SA-RPT-27 R51-F6). A free string, a number or an error fragment is refused.
CREATE TABLE outbox.result_codes (
  code text NOT NULL CHECK (code ~ '^[a-z][a-z0-9_]{0,39}$'),
  kind text NOT NULL CHECK (kind IN ('failed', 'unknown')),
  PRIMARY KEY (code, kind)
);
INSERT INTO outbox.result_codes (code, kind) VALUES
  ('provider_refused', 'failed'), ('invalid_recipient', 'failed'), ('not_on_whatsapp', 'failed'),
  ('auth_failed', 'failed'), ('tls_failure', 'failed'), ('rate_limited', 'failed'), ('message_too_large', 'failed'),
  ('render_failed', 'failed'), ('policy_blocked', 'failed'), ('provider_error', 'failed'), ('send_failed', 'failed'),
  ('temporary_ban', 'failed'), ('logged_out', 'failed'), ('smtp_4xx', 'failed'), ('smtp_5xx', 'failed'),
  ('timeout', 'unknown'), ('no_ack', 'unknown'), ('connection_lost', 'unknown'), ('lease_expired', 'unknown'),
  ('provider_unreachable', 'unknown'), ('ack_timeout', 'unknown'), ('provider_error', 'unknown'),
  ('smtp_timeout', 'unknown');
CREATE TRIGGER result_codes_no_delete BEFORE DELETE ON outbox.result_codes
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();

CREATE FUNCTION outbox._check_result_code(p_code text, p_kind text) RETURNS void LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_code IS NULL OR NOT EXISTS (SELECT 1 FROM outbox.result_codes r WHERE r.code = p_code AND r.kind = p_kind) THEN
    RAISE EXCEPTION 'invalid_code';
  END IF;
END
$$;

-- One state change plus its audit row. The guard trigger raises on an illegal
-- move; a failing audit insert raises and rolls the state change back with it.
CREATE FUNCTION outbox._move(p_id uuid, p_to text, p_event text, p_actor text, p_actor_class text, p_code text,
                             p_extra jsonb DEFAULT '{}')
RETURNS void LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'not_found';
  END IF;
  UPDATE outbox.items i
  SET state = p_to,
      result_code = COALESCE(p_code, i.result_code),
      sent_at = CASE WHEN p_to = 'sent' THEN pg_catalog.now() ELSE i.sent_at END,
      terminal_at = CASE WHEN p_to IN ('sent', 'failed', 'cancelled', 'expired') THEN pg_catalog.now() ELSE i.terminal_at END
  WHERE i.id = p_id;
  PERFORM send_audit.audit_append(v.id, p_actor, p_actor_class, p_event, v.state, p_to, v.channel, v.risk_class,
                                  v.content_sha256,
                                  COALESCE(p_extra, '{}'::jsonb)
                                  || CASE WHEN p_code IS NULL THEN '{}'::jsonb ELSE pg_catalog.jsonb_build_object('code', p_code) END);
END
$$;

-- Count claims in a window; 0 when under the limit, else seconds until the
-- (count - limit + 1)th oldest claim leaves the window.
CREATE FUNCTION outbox._window_retry(p_channel text, p_kinds text[], p_window interval, p_limit integer)
RETURNS integer LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_cnt integer;
  v_ts timestamptz;
BEGIN
  SELECT pg_catalog.count(*) INTO v_cnt FROM outbox.items i
  WHERE i.channel = p_channel AND i.kind = ANY (p_kinds) AND i.claimed_at IS NOT NULL
    AND i.claimed_at > pg_catalog.clock_timestamp() - p_window;
  IF v_cnt < p_limit THEN
    RETURN 0;
  END IF;
  SELECT i.claimed_at INTO v_ts FROM outbox.items i
  WHERE i.channel = p_channel AND i.kind = ANY (p_kinds) AND i.claimed_at IS NOT NULL
    AND i.claimed_at > pg_catalog.clock_timestamp() - p_window
  ORDER BY i.claimed_at ASC OFFSET (v_cnt - p_limit) LIMIT 1;
  RETURN GREATEST(1, pg_catalog.ceil(extract(epoch FROM (v_ts + p_window - pg_catalog.clock_timestamp())))::integer);
END
$$;

-- 5. Kill switch (C-09 / F08) ---------------------------------------------------
CREATE FUNCTION outbox.outbox_control_enabled(p_channel text) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT COALESCE((SELECT c.enabled FROM outbox.control c WHERE c.channel = p_channel), false) $$;

CREATE FUNCTION outbox.outbox_control_get(p_channel text)
RETURNS TABLE (channel text, enabled boolean, reason text, changed_by text, changed_at timestamptz,
               consecutive_errors integer, tripped_code text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT c.channel, c.enabled, c.reason, c.changed_by, c.changed_at, c.consecutive_errors, c.tripped_code
  FROM outbox.control c WHERE c.channel = p_channel
$$;

-- The ONLY enable path. Granted to context_owner (the owner CLI, secret
-- database-url-owner that no service account can read) alone; no MCP tool and no
-- other role can call it. Refuses while the audit chain is broken.
CREATE FUNCTION outbox.outbox_control_enable(p_channel text, p_actor text, p_reason text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
BEGIN
  PERFORM outbox._check_channel(p_channel);
  PERFORM outbox._check_actor(p_actor);
  PERFORM outbox._check_code(p_reason);
  -- At least as strict as the daily job that may have tripped the channel: the
  -- chain must verify against the recorded tip, so a deleted tail or a missing
  -- anchor row refuses the enable (Architect 51-r1 S1, SA-RPT-27 R51-F3).
  SELECT a.tip_id, a.tip_hash INTO v_tip_id, v_tip_hash FROM send_audit.tip_anchor a WHERE a.singleton;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
  SELECT v.ok INTO v_ok FROM send_audit.audit_verify(v_tip_id, v_tip_hash) v;
  IF NOT v_ok THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;
  UPDATE outbox.control c
  SET enabled = true, reason = p_reason, changed_by = p_actor, changed_at = pg_catalog.now(),
      consecutive_errors = 0, tripped_code = NULL
  WHERE c.channel = p_channel AND NOT c.enabled;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  PERFORM send_audit.audit_append(NULL, p_actor, 'owner_cli', 'kill_switch', NULL, NULL, p_channel, NULL, NULL,
                                  pg_catalog.jsonb_build_object('enabled', true, 'reason', p_reason));
  RETURN true;
END
$$;

-- Disable is always safe, so it is allowed to the owner and to the audit class
-- (the MCP layer gates which client tokens may call it). No-op when already off.
CREATE FUNCTION outbox.outbox_control_disable(p_channel text, p_actor text, p_reason text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_channel(p_channel);
  PERFORM outbox._check_actor(p_actor);
  PERFORM outbox._check_code(p_reason);
  UPDATE outbox.control c
  SET enabled = false, reason = p_reason, changed_by = p_actor, changed_at = pg_catalog.now()
  WHERE c.channel = p_channel AND c.enabled;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'kill_switch', NULL, NULL, p_channel, NULL, NULL,
                                  pg_catalog.jsonb_build_object('enabled', false, 'reason', p_reason));
  RETURN true;
END
$$;

-- The C-09 trip set. WhatsApp-specific triggers (TemporaryBan, LoggedOut) are
-- wired in MS-04, the SMTP ones in MS-03; the row and its persistence are here.
CREATE FUNCTION outbox.outbox_control_trip(p_channel text, p_code text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_channel(p_channel);
  IF p_code IS NULL OR p_code NOT IN ('temporary_ban', 'logged_out', 'consecutive_errors', 'auth_failed',
                                      'tls_failure', 'chain_verify_failure') THEN
    RAISE EXCEPTION 'invalid_trip_code';
  END IF;
  UPDATE outbox.control c
  SET enabled = false, reason = p_code, changed_by = 'trip', changed_at = pg_catalog.now(), tripped_code = p_code
  WHERE c.channel = p_channel AND c.enabled;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  PERFORM send_audit.audit_append(NULL, 'trip', outbox._caller_class(), 'kill_switch', NULL, NULL, p_channel, NULL, NULL,
                                  pg_catalog.jsonb_build_object('enabled', false, 'trip', p_code));
  RETURN true;
END
$$;

-- Counts toward the three-consecutive-errors trip. A confirmed send resets it.
CREATE FUNCTION outbox._count_error(p_channel text) RETURNS void LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_n integer;
BEGIN
  UPDATE outbox.control c SET consecutive_errors = c.consecutive_errors + 1
  WHERE c.channel = p_channel RETURNING c.consecutive_errors INTO v_n;
  IF v_n >= 3 THEN
    PERFORM outbox.outbox_control_trip(p_channel, 'consecutive_errors');
  END IF;
END
$$;

-- 6. Caps (C-09), all in SQL ----------------------------------------------------
-- Send caps are counted from claimed_at, the moment a row went to 'sending'.
-- Email 20/day and 5/hour; WhatsApp 30/day, 6/hour and 3 per 10 minutes for
-- messages and replies; reactions have their own 60/day. A kind with no
-- enabled path yet is refused. MS-04 only has to call this through outbox_claim.
CREATE FUNCTION outbox.outbox_send_caps_check(p_channel text, p_kind text DEFAULT 'message')
RETURNS TABLE (allowed boolean, cap text, retry_after_seconds integer)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_day integer := 0;
  v_hour integer := 0;
  v_10 integer := 0;
BEGIN
  PERFORM outbox._check_channel(p_channel);
  IF p_channel = 'email' THEN
    IF p_kind NOT IN ('email_new', 'email_reply', 'email_reply_all', 'email_forward') THEN
      RETURN QUERY SELECT false, 'kind_not_enabled', 0;
      RETURN;
    END IF;
    v_day := outbox._window_retry('email', ARRAY['email_new', 'email_reply', 'email_reply_all', 'email_forward'],
                                  interval '24 hours', outbox._limit('email_per_day'));
    v_hour := outbox._window_retry('email', ARRAY['email_new', 'email_reply', 'email_reply_all', 'email_forward'],
                                   interval '1 hour', outbox._limit('email_per_hour'));
  ELSIF p_kind = 'reaction' THEN
    v_day := outbox._window_retry('whatsapp', ARRAY['reaction'], interval '24 hours', outbox._limit('reaction_per_day'));
  ELSIF p_kind IN ('message', 'reply') THEN
    v_day := outbox._window_retry('whatsapp', ARRAY['message', 'reply'], interval '24 hours', outbox._limit('whatsapp_per_day'));
    v_hour := outbox._window_retry('whatsapp', ARRAY['message', 'reply'], interval '1 hour', outbox._limit('whatsapp_per_hour'));
    v_10 := outbox._window_retry('whatsapp', ARRAY['message', 'reply'], interval '10 minutes', outbox._limit('whatsapp_per_10min'));
  ELSE
    RETURN QUERY SELECT false, 'kind_not_enabled', 0;
    RETURN;
  END IF;
  IF v_day = 0 AND v_hour = 0 AND v_10 = 0 THEN
    RETURN QUERY SELECT true, 'none'::text, 0;
  ELSIF v_day >= v_hour AND v_day >= v_10 THEN
    RETURN QUERY SELECT false, 'day', v_day;
  ELSIF v_hour >= v_10 THEN
    RETURN QUERY SELECT false, 'hour', v_hour;
  ELSE
    RETURN QUERY SELECT false, 'burst_10min', v_10;
  END IF;
END
$$;

-- 7. Draft lifecycle ------------------------------------------------------------
-- Creates a draft, or replays the same idempotency key. The global pending cap
-- (5) and the per-client hourly cap (20) are checked under one advisory lock, so
-- they hold across any number of MCP instances.
CREATE FUNCTION outbox.outbox_create_draft(
  p_client text, p_idempotency_key text, p_channel text, p_kind text, p_risk_class text,
  p_target jsonb, p_payload jsonb, p_ref_document_id uuid DEFAULT NULL)
RETURNS TABLE (id uuid, replay boolean, state text, content_sha256 text, expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_hash text;
  v_existing outbox.items%ROWTYPE;
  v_pending integer;
  v_recent integer;
  v_oldest timestamptz;
  v_id uuid;
  v_exp timestamptz;
BEGIN
  PERFORM outbox._check_actor(p_client);
  PERFORM outbox._check_channel(p_channel);
  IF p_idempotency_key IS NULL OR p_idempotency_key !~ '^[A-Za-z0-9_.:-]{1,128}$' THEN
    RAISE EXCEPTION 'invalid_idempotency_key';
  END IF;
  IF p_target IS NULL OR p_payload IS NULL OR pg_catalog.jsonb_typeof(p_target) <> 'object'
     OR pg_catalog.jsonb_typeof(p_payload) <> 'object' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF pg_catalog.octet_length(p_payload::text) > 65536 OR pg_catalog.octet_length(p_target::text) > 16384 THEN
    RAISE EXCEPTION 'payload_too_large';
  END IF;
  -- Class C is not approved. F, H and I have no owner path in this filing set.
  -- Fail closed (v2 section 9.1): the server refuses to draft them.
  IF p_risk_class IS NULL OR p_risk_class NOT IN ('A', 'B', 'E', 'G') THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;
  IF p_kind IS NULL OR p_kind NOT IN ('message', 'reply', 'reaction', 'email_new', 'email_reply', 'email_reply_all', 'email_forward') THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;
  IF (p_channel = 'email' AND p_kind NOT LIKE 'email\_%') OR (p_channel = 'whatsapp' AND p_kind LIKE 'email\_%')
     OR (p_kind = 'reaction' AND p_channel <> 'whatsapp') THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;

  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.create', 0));
  v_hash := outbox.content_digest(p_target, p_payload, p_ref_document_id);

  SELECT i.* INTO v_existing FROM outbox.items i WHERE i.created_by = p_client AND i.idempotency_key = p_idempotency_key;
  IF FOUND THEN
    IF v_existing.content_sha256 <> v_hash OR v_existing.channel <> p_channel OR v_existing.kind <> p_kind
       OR v_existing.risk_class <> p_risk_class THEN
      RAISE EXCEPTION 'idempotency_conflict';
    END IF;
    RETURN QUERY SELECT v_existing.id, true, v_existing.state, v_existing.content_sha256, v_existing.expires_at;
    RETURN;
  END IF;

  SELECT pg_catalog.count(*), pg_catalog.min(i.created_at) INTO v_recent, v_oldest FROM outbox.items i
  WHERE i.created_by = p_client AND i.created_at > pg_catalog.now() - interval '1 hour' AND i.kind <> 'approval_preview';
  IF v_recent >= outbox._limit('drafts_per_client_hour') THEN
    RAISE EXCEPTION 'rate_limited' USING DETAIL = 'cap=client_hourly retry_after_seconds='
      || GREATEST(1, pg_catalog.ceil(extract(epoch FROM (v_oldest + interval '1 hour' - pg_catalog.now()))))::integer;
  END IF;

  SELECT pg_catalog.count(*), pg_catalog.min(i.expires_at) INTO v_pending, v_oldest FROM outbox.items i
  WHERE i.state = 'draft' AND i.expires_at > pg_catalog.now() AND i.kind <> 'approval_preview';
  IF v_pending >= outbox._limit('pending_cap') THEN
    RAISE EXCEPTION 'rate_limited' USING DETAIL = 'cap=pending_global retry_after_seconds='
      || GREATEST(1, pg_catalog.ceil(extract(epoch FROM (v_oldest - pg_catalog.now()))))::integer;
  END IF;

  v_exp := pg_catalog.now() + pg_catalog.make_interval(hours => outbox._limit('draft_ttl_hours'));
  INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, ref_document_id,
                            payload, content_sha256, expires_at)
  VALUES (p_channel, p_kind, p_client, p_idempotency_key, p_risk_class, p_target, p_ref_document_id,
          p_payload, v_hash, v_exp)
  RETURNING outbox.items.id INTO v_id;
  PERFORM send_audit.audit_append(v_id, p_client, 'client', 'created', NULL, 'draft', p_channel, p_risk_class, v_hash,
                                  pg_catalog.jsonb_build_object('kind', p_kind));
  RETURN QUERY SELECT v_id, false, 'draft'::text, v_hash, v_exp;
END
$$;

-- Shared approval core. Refusals are returned as codes and audited as
-- policy_denied (the transaction commits), so a denial leaves evidence.
CREATE FUNCTION outbox._approve(p_id uuid, p_hash text, p_actor text, p_actor_class text, p_path text, p_token_path boolean,
                                p_extra jsonb DEFAULT '{}')
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz)
LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_code text;
  v_exp timestamptz;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'not_found', NULL::text, NULL::timestamptz;
    RETURN;
  END IF;
  IF p_token_path AND NOT EXISTS (SELECT 1 FROM outbox.approver_names a WHERE a.name = p_actor) THEN
    v_code := 'not_permitted';
  ELSIF p_token_path AND v.created_by = p_actor THEN
    v_code := 'not_permitted';
  ELSIF p_token_path AND v.risk_class <> 'A' THEN
    v_code := 'owner_approval_required';
  ELSIF v.state IN ('sent', 'failed', 'cancelled', 'expired') THEN
    v_code := 'already_terminal';
  ELSIF v.state <> 'draft' THEN
    v_code := 'not_draft';
  ELSIF v.expires_at <= pg_catalog.now() THEN
    v_code := 'draft_expired';
  ELSIF p_hash IS NULL OR v.content_sha256 <> p_hash
        OR outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    v_code := 'hash_mismatch';
  ELSIF NOT outbox.outbox_control_enabled(v.channel) THEN
    v_code := 'channel_disabled';
  END IF;
  IF v_code IS NOT NULL THEN
    PERFORM send_audit.audit_append(v.id, p_actor, p_actor_class, 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256, p_extra || pg_catalog.jsonb_build_object('code', v_code));
    RETURN QUERY SELECT false, v_code, v.state, NULL::timestamptz;
    RETURN;
  END IF;
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  UPDATE outbox.items i
  SET state = 'approved', approved_by = p_actor, approval_path = p_path, approved_at = pg_catalog.now(),
      approved_expires_at = v_exp
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, p_actor, p_actor_class, 'approved', 'draft', 'approved', v.channel,
                                  v.risk_class, v.content_sha256, p_extra || pg_catalog.jsonb_build_object('path', p_path));
  RETURN QUERY SELECT true, 'ok', 'approved'::text, v_exp;
END
$$;

-- TODO(MS-02) (SA-RPT-27 R51-F2, Architect 51-r1 check 5): context_mcp is one role for
-- every MCP token, so p_actor and the draft's p_risk_class are caller-supplied and
-- the database cannot verify them. MS-02 must (a) pass only the authenticated
-- token's own client name as p_actor, never a tool argument, (b) compute the risk
-- class server-side and never take it from the client, (c) let only the
-- owner-approver token reach the approve tool (registry test like
-- TestMS01McpHasNoEnablePathAndNoBotApprover), and (d) keep list_send_audit
-- owner-audit only: content_sha256 covers target+payload, so a low-entropy
-- message to a known recipient is guessable offline by anyone who can read it.
-- MCP path: owner-approver token, class A only. A creator cannot approve its
-- own draft, and a client that is not in outbox.approver_names (a DraftTools
-- client, or one named grokbot-approver) gets not_permitted.
CREATE FUNCTION outbox.outbox_approve_token(p_draft_id uuid, p_content_sha256 text, p_actor text)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_actor);
  RETURN QUERY SELECT a.ok, a.code, a.state, a.approved_expires_at
  FROM outbox._approve(p_draft_id, p_content_sha256, p_actor, 'client', 'owner_token', true) a;
END
$$;

-- Self-chat evidence (SA-RPT-27 R51-F1). The dispatcher is the only caller and
-- is also the process that reads WhatsApp, so the database cannot see the
-- phone. What it CAN do is refuse to move without the whole C-10 evidence set,
-- bind it to this draft and this hash, and make it one-time. MS-05 cannot skip
-- a check by omitting an argument: every argument is mandatory and a NULL or a
-- wrong value is refused (fail closed, audited as policy_denied). The audit
-- records the real caller class (dispatcher) with via=selfchat; it never records
-- the dispatcher as an owner.
--   from_me, in_self_chat       the message was sent by the owner in the self chat
--   sender_device <> bridge_device   not the bridge's own linked device
--   decision                    exactly 'YES' (approve) or 'NO' (reject)
--   hash_prefix                 the first 4 hex characters of content_sha256
--   quoted_preview_id           provider id of the approval_preview row bound to THIS draft
--   evidence_raw_item_id        the landed self-chat message (one-time)
--   message_at                  not before the draft existed, not in the future
-- TODO(MS-05): cross-check evidence_raw_item_id against the landed raw item
-- (from-me, self chat, after the draft) in the daily job; the dispatcher also
-- holds the writer role, so this is detection, not prevention (accepted limit).
CREATE TABLE outbox.selfchat_evidence (
  evidence_raw_item_id uuid PRIMARY KEY,
  quoted_preview_id    text NOT NULL UNIQUE,
  draft_id             uuid NOT NULL REFERENCES outbox.items (id),
  decision             text NOT NULL CHECK (decision IN ('YES', 'NO')),
  content_sha256       text NOT NULL CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
  used_at              timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER selfchat_evidence_no_delete BEFORE DELETE ON outbox.selfchat_evidence
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER selfchat_evidence_no_update BEFORE UPDATE ON outbox.selfchat_evidence
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER selfchat_evidence_no_truncate BEFORE TRUNCATE ON outbox.selfchat_evidence
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

-- NULL when the evidence is acceptable, else the refusal code.
CREATE FUNCTION outbox._selfchat_check(
  p_draft_id uuid, p_content_sha256 text, p_decision_want text, p_decision text, p_hash_prefix text,
  p_from_me boolean, p_in_self_chat boolean, p_sender_device integer, p_bridge_device integer,
  p_quoted_preview_id text, p_evidence_raw_item_id uuid, p_message_at timestamptz)
RETURNS text LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  IF p_content_sha256 IS NULL OR p_decision IS NULL OR p_hash_prefix IS NULL OR p_from_me IS NULL
     OR p_in_self_chat IS NULL OR p_sender_device IS NULL OR p_bridge_device IS NULL
     OR p_quoted_preview_id IS NULL OR p_evidence_raw_item_id IS NULL OR p_message_at IS NULL THEN
    RETURN 'evidence_required';
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id;
  IF NOT FOUND THEN
    RETURN 'not_found';
  END IF;
  IF NOT p_from_me THEN
    RETURN 'not_from_me';
  ELSIF NOT p_in_self_chat THEN
    RETURN 'not_self_chat';
  ELSIF p_sender_device = p_bridge_device THEN
    RETURN 'device_not_owner';
  ELSIF p_decision IS DISTINCT FROM p_decision_want THEN
    RETURN 'decision_invalid';
  ELSIF v.content_sha256 IS DISTINCT FROM p_content_sha256 THEN
    RETURN 'hash_mismatch';
  ELSIF p_hash_prefix IS DISTINCT FROM pg_catalog.left(v.content_sha256, 4) THEN
    RETURN 'hash_prefix_mismatch';
  ELSIF NOT EXISTS (SELECT 1 FROM outbox.items pv
                    WHERE pv.kind = 'approval_preview' AND pv.provider_id = p_quoted_preview_id AND pv.preview_for = v.id) THEN
    RETURN 'preview_not_found';
  ELSIF p_message_at < v.created_at OR p_message_at > pg_catalog.now() + interval '1 minute' THEN
    RETURN 'evidence_stale';
  ELSIF EXISTS (SELECT 1 FROM outbox.selfchat_evidence e
                WHERE e.evidence_raw_item_id = p_evidence_raw_item_id OR e.quoted_preview_id = p_quoted_preview_id) THEN
    RETURN 'evidence_reused';
  END IF;
  RETURN NULL;
END
$$;

-- Records the one-time use. Called only after the state change succeeded, in the
-- same transaction; a concurrent reuse raises a unique violation and rolls it all back.
CREATE FUNCTION outbox._selfchat_burn(p_draft_id uuid, p_content_sha256 text, p_decision text, p_quoted_preview_id text,
                                      p_evidence_raw_item_id uuid)
RETURNS void LANGUAGE sql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  INSERT INTO outbox.selfchat_evidence (evidence_raw_item_id, quoted_preview_id, draft_id, decision, content_sha256)
  VALUES (p_evidence_raw_item_id, p_quoted_preview_id, p_draft_id, p_decision, p_content_sha256)
$$;

-- Worker path, executable by context_dispatcher only.
CREATE FUNCTION outbox.outbox_approve_selfchat(
  p_draft_id uuid, p_content_sha256 text, p_decision text, p_hash_prefix text,
  p_from_me boolean, p_in_self_chat boolean, p_sender_device integer, p_bridge_device integer,
  p_quoted_preview_id text, p_evidence_raw_item_id uuid, p_message_at timestamptz)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_code text;
  v_extra jsonb := '{"via": "selfchat"}'::jsonb;
  v_res record;
BEGIN
  v_code := outbox._selfchat_check(p_draft_id, p_content_sha256, 'YES', p_decision, p_hash_prefix, p_from_me, p_in_self_chat,
                                   p_sender_device, p_bridge_device, p_quoted_preview_id, p_evidence_raw_item_id, p_message_at);
  IF v_code IS NOT NULL THEN
    IF v_code = 'not_found' THEN
      RETURN QUERY SELECT false, v_code, NULL::text, NULL::timestamptz;
      RETURN;
    END IF;
    PERFORM send_audit.audit_append(p_draft_id, 'dispatcher', outbox._caller_class(), 'policy_denied',
                                    (SELECT i.state FROM outbox.items i WHERE i.id = p_draft_id), NULL,
                                    (SELECT i.channel FROM outbox.items i WHERE i.id = p_draft_id),
                                    (SELECT i.risk_class FROM outbox.items i WHERE i.id = p_draft_id),
                                    (SELECT i.content_sha256 FROM outbox.items i WHERE i.id = p_draft_id),
                                    v_extra || pg_catalog.jsonb_build_object('code', v_code));
    RETURN QUERY SELECT false, v_code, (SELECT i.state FROM outbox.items i WHERE i.id = p_draft_id), NULL::timestamptz;
    RETURN;
  END IF;
  SELECT a.ok, a.code, a.state, a.approved_expires_at INTO v_res
  FROM outbox._approve(p_draft_id, p_content_sha256, 'dispatcher', outbox._caller_class(), 'owner_selfchat', false,
                       v_extra || pg_catalog.jsonb_build_object('evidence', p_evidence_raw_item_id::text)) a;
  IF v_res.ok THEN
    PERFORM outbox._selfchat_burn(p_draft_id, p_content_sha256, p_decision, p_quoted_preview_id, p_evidence_raw_item_id);
  END IF;
  RETURN QUERY SELECT v_res.ok, v_res.code, v_res.state, v_res.approved_expires_at;
END
$$;

CREATE FUNCTION outbox._cancel(p_id uuid, p_actor text, p_actor_class text, p_event text, p_require_approver boolean, p_code text,
                               p_extra jsonb DEFAULT '{}')
RETURNS TABLE (ok boolean, code text, state text)
LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_code text;
  v_is_approver boolean;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'not_found', NULL::text;
    RETURN;
  END IF;
  SELECT EXISTS (SELECT 1 FROM outbox.approver_names a WHERE a.name = p_actor) INTO v_is_approver;
  IF p_actor_class = 'client' AND NOT (v_is_approver OR (NOT p_require_approver AND v.created_by = p_actor)) THEN
    v_code := 'not_permitted';
  ELSIF v.state IN ('sent', 'failed', 'cancelled', 'expired') THEN
    v_code := 'already_terminal';
  ELSIF v.state NOT IN ('draft', 'approved') THEN
    v_code := 'not_cancellable';
  END IF;
  IF v_code IS NOT NULL THEN
    PERFORM send_audit.audit_append(v.id, p_actor, p_actor_class, 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256, p_extra || pg_catalog.jsonb_build_object('code', v_code));
    RETURN QUERY SELECT false, v_code, v.state;
    RETURN;
  END IF;
  PERFORM outbox._move(v.id, 'cancelled', p_event, p_actor, p_actor_class, p_code, p_extra);
  RETURN QUERY SELECT true, 'ok', 'cancelled'::text;
END
$$;

-- cancel_draft: the creator or the owner approver.
CREATE FUNCTION outbox.outbox_cancel(p_draft_id uuid, p_actor text)
RETURNS TABLE (ok boolean, code text, state text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_actor);
  RETURN QUERY SELECT c.ok, c.code, c.state FROM outbox._cancel(p_draft_id, p_actor, 'client', 'cancelled', false, 'cancelled_by_client') c;
END
$$;

-- reject_draft: the owner approver only.
CREATE FUNCTION outbox.outbox_reject(p_draft_id uuid, p_actor text, p_reason text DEFAULT 'rejected')
RETURNS TABLE (ok boolean, code text, state text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_actor);
  PERFORM outbox._check_code(p_reason);
  RETURN QUERY SELECT c.ok, c.code, c.state FROM outbox._cancel(p_draft_id, p_actor, 'client', 'rejected', true, p_reason) c;
END
$$;

-- Self-chat NO. Dispatcher only, same mandatory evidence set (decision 'NO').
CREATE FUNCTION outbox.outbox_reject_selfchat(
  p_draft_id uuid, p_content_sha256 text, p_decision text, p_hash_prefix text,
  p_from_me boolean, p_in_self_chat boolean, p_sender_device integer, p_bridge_device integer,
  p_quoted_preview_id text, p_evidence_raw_item_id uuid, p_message_at timestamptz)
RETURNS TABLE (ok boolean, code text, state text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_code text;
  v_extra jsonb := '{"via": "selfchat"}'::jsonb;
  v_res record;
BEGIN
  v_code := outbox._selfchat_check(p_draft_id, p_content_sha256, 'NO', p_decision, p_hash_prefix, p_from_me, p_in_self_chat,
                                   p_sender_device, p_bridge_device, p_quoted_preview_id, p_evidence_raw_item_id, p_message_at);
  IF v_code IS NOT NULL THEN
    IF v_code = 'not_found' THEN
      RETURN QUERY SELECT false, v_code, NULL::text;
      RETURN;
    END IF;
    PERFORM send_audit.audit_append(p_draft_id, 'dispatcher', outbox._caller_class(), 'policy_denied',
                                    (SELECT i.state FROM outbox.items i WHERE i.id = p_draft_id), NULL,
                                    (SELECT i.channel FROM outbox.items i WHERE i.id = p_draft_id),
                                    (SELECT i.risk_class FROM outbox.items i WHERE i.id = p_draft_id),
                                    (SELECT i.content_sha256 FROM outbox.items i WHERE i.id = p_draft_id),
                                    v_extra || pg_catalog.jsonb_build_object('code', v_code));
    RETURN QUERY SELECT false, v_code, (SELECT i.state FROM outbox.items i WHERE i.id = p_draft_id);
    RETURN;
  END IF;
  SELECT c.ok, c.code, c.state INTO v_res
  FROM outbox._cancel(p_draft_id, 'dispatcher', outbox._caller_class(), 'rejected', false, 'rejected',
                      v_extra || pg_catalog.jsonb_build_object('evidence', p_evidence_raw_item_id::text)) c;
  IF v_res.ok THEN
    PERFORM outbox._selfchat_burn(p_draft_id, p_content_sha256, p_decision, p_quoted_preview_id, p_evidence_raw_item_id);
  END IF;
  RETURN QUERY SELECT v_res.ok, v_res.code, v_res.state;
END
$$;

CREATE FUNCTION outbox.outbox_get(p_draft_id uuid, p_client text)
RETURNS TABLE (id uuid, channel text, kind text, state text, risk_class text, created_by text, approved_by text,
               approval_path text, content_sha256 text, target jsonb, payload jsonb, result_code text,
               created_at timestamptz, expires_at timestamptz, approved_at timestamptz, approved_expires_at timestamptz,
               sent_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT i.id, i.channel, i.kind, i.state, i.risk_class, i.created_by, i.approved_by, i.approval_path, i.content_sha256,
         i.target, i.payload, i.result_code, i.created_at, i.expires_at, i.approved_at, i.approved_expires_at, i.sent_at
  FROM outbox.items i WHERE i.id = p_draft_id AND i.created_by = p_client
$$;

CREATE FUNCTION outbox.outbox_list(p_client text, p_state text DEFAULT NULL, p_limit integer DEFAULT 50)
RETURNS TABLE (id uuid, channel text, kind text, state text, risk_class text, content_sha256 text, result_code text,
               created_at timestamptz, expires_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT i.id, i.channel, i.kind, i.state, i.risk_class, i.content_sha256, i.result_code, i.created_at, i.expires_at
  FROM outbox.items i
  WHERE i.created_by = p_client AND (p_state IS NULL OR i.state = p_state)
  ORDER BY i.created_at DESC
  LIMIT LEAST(GREATEST(COALESCE(p_limit, 50), 1), 200)
$$;

CREATE FUNCTION outbox.outbox_get_for_approval(p_draft_id uuid, p_actor text)
RETURNS TABLE (id uuid, channel text, kind text, state text, risk_class text, content_sha256 text,
               expires_at timestamptz, target jsonb, payload jsonb)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT i.id, i.channel, i.kind, i.state, i.risk_class, i.content_sha256, i.expires_at, i.target, i.payload
  FROM outbox.items i
  WHERE i.id = p_draft_id AND EXISTS (SELECT 1 FROM outbox.approver_names a WHERE a.name = p_actor)
$$;

-- Backs list_send_audit (MS-02). Codes, ids and hashes only; never a body.
CREATE FUNCTION outbox.outbox_audit_list(p_after_id bigint DEFAULT 0, p_limit integer DEFAULT 100)
RETURNS TABLE (id bigint, at timestamptz, draft_id uuid, actor text, actor_class text, event text, from_state text,
               to_state text, channel text, risk_class text, content_sha256 text, detail jsonb)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT e.id, e.at, e.draft_id, e.actor, e.actor_class, e.event, e.from_state, e.to_state, e.channel, e.risk_class,
         e.content_sha256, e.detail
  FROM send_audit.events e
  WHERE e.id > COALESCE(p_after_id, 0)
  ORDER BY e.id
  LIMIT LEAST(GREATEST(COALESCE(p_limit, 100), 1), 500)
$$;

CREATE FUNCTION outbox.outbox_audit_verify(p_expected_id bigint DEFAULT NULL, p_expected_hash text DEFAULT NULL)
RETURNS TABLE (ok boolean, reason text, bad_id bigint, row_count bigint, tip_id bigint, tip_hash text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT v.ok, v.reason, v.bad_id, v.row_count, v.tip_id, v.tip_hash FROM send_audit.audit_verify(p_expected_id, p_expected_hash) v $$;

CREATE FUNCTION outbox.outbox_audit_purge() RETURNS bigint
LANGUAGE sql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT send_audit.audit_purge(400) $$;

-- AC8: the previously recorded tip, read back by the daily job (C-07 / D7).
-- One row, seeded here with the genesis tip (0, 64 zeros, 0) so a missing row
-- is never "the first run": a missing anchor makes verification fail and trips
-- the channels (SA-RPT-27 R51-F3). The daily job verifies against this tip and
-- only then records the new one. The tip only moves forward, only through
-- outbox_tip_record, and is never deleted: the guard below refuses INSERT,
-- DELETE and TRUNCATE for everyone and UPDATE unless the owner's own function set
-- send_audit.tip_record. (Anyone who can SET ROLE to the owner can still set it;
-- that is the accepted migrator/superuser limit, backed by the off-DB log line.)
-- Blind window: rows appended after the last recorded tip and deleted before the
-- next daily run are not detected by this anchor (up to 24 hours).
CREATE TABLE send_audit.tip_anchor (
  singleton  boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  tip_id     bigint NOT NULL CHECK (tip_id >= 0),
  tip_hash   text NOT NULL CHECK (tip_hash ~ '^[0-9a-f]{64}$'),
  row_count  bigint NOT NULL CHECK (row_count >= 0),
  recorded_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO send_audit.tip_anchor (tip_id, tip_hash, row_count) VALUES (0, repeat('0', 64), 0);

CREATE FUNCTION send_audit.tip_anchor_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, send_audit, pg_temp
AS $$
BEGIN
  IF TG_OP = 'UPDATE'
     AND current_user = 'context_outbox_owner'
     AND pg_catalog.current_setting('send_audit.tip_record', true) = 'on'
     AND NEW.singleton
     AND (NEW.tip_id > OLD.tip_id OR (NEW.tip_id = OLD.tip_id AND NEW.tip_hash = OLD.tip_hash)) THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'send_audit.tip_anchor moves forward only through outbox_tip_record';
END
$$;
CREATE TRIGGER tip_anchor_guard BEFORE INSERT OR UPDATE OR DELETE ON send_audit.tip_anchor
  FOR EACH ROW EXECUTE FUNCTION send_audit.tip_anchor_guard();
CREATE TRIGGER tip_anchor_no_truncate BEFORE TRUNCATE ON send_audit.tip_anchor
  FOR EACH STATEMENT EXECUTE FUNCTION send_audit.tip_anchor_guard();

-- A missing row is an error (anchor_missing), never an empty result.
CREATE FUNCTION outbox.outbox_tip_get()
RETURNS TABLE (tip_id bigint, tip_hash text, row_count bigint)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
BEGIN
  RETURN QUERY SELECT a.tip_id, a.tip_hash, a.row_count FROM send_audit.tip_anchor a WHERE a.singleton;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
END
$$;

-- Argument-less (Architect 51-r1 S3): it verifies the chain against the stored
-- anchor itself and records only the tip it just verified. A caller cannot
-- supply an id, a hash or a row count.
CREATE FUNCTION outbox.outbox_tip_record()
RETURNS TABLE (tip_id bigint, tip_hash text, row_count bigint)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v send_audit.tip_anchor%ROWTYPE;
  r record;
BEGIN
  SELECT a.* INTO v FROM send_audit.tip_anchor a WHERE a.singleton FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
  SELECT x.ok, x.tip_id, x.tip_hash, x.row_count INTO r FROM send_audit.audit_verify(v.tip_id, v.tip_hash) x;
  IF NOT r.ok THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;
  PERFORM pg_catalog.set_config('send_audit.tip_record', 'on', true);
  UPDATE send_audit.tip_anchor a SET tip_id = r.tip_id, tip_hash = r.tip_hash, row_count = r.row_count,
                                     recorded_at = pg_catalog.now()
  WHERE a.singleton;
  PERFORM pg_catalog.set_config('send_audit.tip_record', 'off', true);
  RETURN QUERY SELECT r.tip_id, r.tip_hash, r.row_count;
END
$$;

-- 9. Dispatcher: claim, write-ahead and marks -----------------------------------
-- One approved row per call, only while the channel is enabled, only under the
-- caps, and only if the stored hash still matches the content. provider_id is
-- written in the same transaction as state = 'sending', before any provider
-- call (v2 section 10.1). Returns a code row even when nothing is claimed.
CREATE FUNCTION outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer DEFAULT 300)
RETURNS TABLE (code text, retry_after_seconds integer, id uuid, kind text, risk_class text, target jsonb,
               payload jsonb, ref_document_id uuid, raw_mime bytea, content_sha256 text, provider_id text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_allowed boolean;
  v_cap text;
  v_retry integer;
BEGIN
  PERFORM outbox._check_channel(p_channel);
  IF p_provider_id IS NULL OR p_provider_id !~ '^[!-~]{8,250}$' THEN
    RAISE EXCEPTION 'invalid_provider_id';
  END IF;
  IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 30 AND 3600 THEN
    RAISE EXCEPTION 'invalid_lease';
  END IF;
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.claim.' || p_channel, 0));
  IF NOT outbox.outbox_control_enabled(p_channel) THEN
    RETURN QUERY SELECT 'channel_disabled', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
    AND i.kind <> 'approval_preview'
  ORDER BY i.approved_at, i.created_at
  LIMIT 1 FOR UPDATE SKIP LOCKED;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'none', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  IF outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'hash_mismatch');
    RETURN QUERY SELECT 'hash_mismatch', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  SELECT c.allowed, c.cap, c.retry_after_seconds INTO v_allowed, v_cap, v_retry
  FROM outbox.outbox_send_caps_check(v.channel, v.kind) c;
  IF NOT v_allowed THEN
    RETURN QUERY SELECT CASE WHEN v_cap = 'kind_not_enabled' THEN 'kind_not_enabled' ELSE 'rate_limited' END,
                        v_retry, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  UPDATE outbox.items i
  SET state = 'sending', provider_id = p_provider_id, claimed_at = pg_catalog.clock_timestamp(),
      lease_until = pg_catalog.clock_timestamp() + pg_catalog.make_interval(secs => p_lease_seconds),
      attempts = i.attempts + 1
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'dispatcher', 'dispatcher', 'claimed', 'approved', 'sending', v.channel,
                                  v.risk_class, v.content_sha256, '{}'::jsonb);
  RETURN QUERY SELECT 'ok', 0, v.id, v.kind, v.risk_class, v.target, v.payload, v.ref_document_id, v.raw_mime,
                      v.content_sha256, p_provider_id;
END
$$;

-- Email only: the rendered MIME is stored once, after claim and before DATA.
CREATE FUNCTION outbox.outbox_store_raw_mime(p_id uuid, p_raw_mime bytea) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_raw_mime IS NULL OR pg_catalog.octet_length(p_raw_mime) > 10485760 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  UPDATE outbox.items i SET raw_mime = p_raw_mime
  WHERE i.id = p_id AND i.state = 'sending' AND i.raw_mime IS NULL AND i.channel = 'email';
  RETURN FOUND;
END
$$;

-- Immediately-before-the-provider-call re-check is outbox_control_enabled().

CREATE FUNCTION outbox.outbox_mark_sent(p_id uuid, p_provider_chat_jid text DEFAULT NULL) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'not_found';
  END IF;
  IF v.state = 'sent' THEN
    RETURN 'sent';
  END IF;
  PERFORM outbox._move(p_id, 'sent', 'provider_ack', 'dispatcher', 'dispatcher', 'sent');
  UPDATE outbox.items i SET provider_chat_jid = COALESCE(i.provider_chat_jid, p_provider_chat_jid) WHERE i.id = p_id;
  UPDATE outbox.control c SET consecutive_errors = 0 WHERE c.channel = v.channel;
  RETURN 'sent';
END
$$;

CREATE FUNCTION outbox.outbox_mark_unknown(p_id uuid, p_code text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  PERFORM outbox._check_result_code(p_code, 'unknown');
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'not_found';
  END IF;
  IF v.state = 'unknown' THEN
    RETURN 'unknown';
  END IF;
  PERFORM outbox._move(p_id, 'unknown', 'unknown', 'dispatcher', 'dispatcher', p_code);
  PERFORM outbox._count_error(v.channel);
  RETURN 'unknown';
END
$$;

CREATE FUNCTION outbox.outbox_mark_failed(p_id uuid, p_code text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  PERFORM outbox._check_result_code(p_code, 'failed');
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'not_found';
  END IF;
  -- Only a row that is being sent can fail here. unknown -> failed belongs to the
  -- owner alone (outbox_resolve_unknown); every other state raises (Architect 51-r1 M1).
  IF v.state <> 'sending' THEN
    RAISE EXCEPTION 'illegal_transition';
  END IF;
  PERFORM outbox._move(p_id, 'failed', 'failed', 'dispatcher', 'dispatcher', p_code);
  PERFORM outbox._count_error(v.channel);
  RETURN 'failed';
END
$$;

-- unknown -> sent (evidence: echo or Sent-folder copy) or unknown -> failed
-- (the owner says it was not sent). Only context_owner may mark failed.
CREATE FUNCTION outbox.outbox_resolve_unknown(p_id uuid, p_outcome text, p_method text, p_actor text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_outcome NOT IN ('sent', 'failed') OR p_method NOT IN ('echo', 'sent_folder', 'owner') THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF (p_outcome = 'failed' OR p_method = 'owner') AND session_user <> 'context_owner' THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'not_found';
  END IF;
  IF v.state = p_outcome THEN
    RETURN p_outcome;
  END IF;
  IF v.state <> 'unknown' THEN
    RAISE EXCEPTION 'illegal_transition';
  END IF;
  IF p_outcome = 'sent' THEN
    PERFORM outbox._move(p_id, 'sent', 'linked', p_actor, outbox._caller_class(), p_method);
    UPDATE outbox.items i SET link_method = COALESCE(i.link_method, p_method), linked_at = COALESCE(i.linked_at, pg_catalog.now())
    WHERE i.id = p_id AND p_method IN ('echo', 'sent_folder');
    UPDATE outbox.control c SET consecutive_errors = 0 WHERE c.channel = v.channel;
  ELSE
    PERFORM outbox._move(p_id, 'failed', 'failed', p_actor, outbox._caller_class(), 'owner_marked_not_sent');
  END IF;
  RETURN p_outcome;
END
$$;

-- Housekeeping transitions for the dispatcher's own loop.
CREATE FUNCTION outbox.outbox_expire_due() RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  r record;
  v_n integer := 0;
BEGIN
  FOR r IN
    SELECT i.id FROM outbox.items i
    WHERE (i.state = 'draft' AND i.expires_at <= pg_catalog.now())
       OR (i.state = 'approved' AND i.approved_expires_at <= pg_catalog.now())
    ORDER BY i.created_at FOR UPDATE SKIP LOCKED
  LOOP
    PERFORM outbox._move(r.id, 'expired', 'expired', 'system', 'system', 'ttl');
    v_n := v_n + 1;
  END LOOP;
  RETURN v_n;
END
$$;

-- A row still 'sending' after its lease crashed mid-send: never auto-retried.
CREATE FUNCTION outbox.outbox_reap_stale() RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  r record;
  v_n integer := 0;
BEGIN
  FOR r IN
    SELECT i.id FROM outbox.items i
    WHERE i.state = 'sending' AND i.lease_until < pg_catalog.now()
    ORDER BY i.claimed_at FOR UPDATE SKIP LOCKED
  LOOP
    PERFORM outbox._move(r.id, 'unknown', 'unknown', 'system', 'system', 'lease_expired');
    v_n := v_n + 1;
  END LOOP;
  RETURN v_n;
END
$$;

-- 10. De-duplication join (v2 section 10.1): idempotent keyed updates --------------
CREATE FUNCTION outbox.outbox_provider_lookup(p_provider_id text)
RETURNS TABLE (id uuid, state text, provider_chat_jid text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT i.id, i.state, i.provider_chat_jid FROM outbox.items i WHERE i.provider_id = p_provider_id $$;

-- Landing side: the raw row for the echo (or the dispatcher's own copy). One
-- `linked` audit row, the first time only; later calls change nothing.
CREATE FUNCTION outbox.outbox_link_raw(p_provider_id text, p_raw_item_id uuid, p_chat_jid text DEFAULT NULL,
                                       p_method text DEFAULT 'echo')
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  IF p_method NOT IN ('write_ahead', 'echo', 'sent_folder') THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.provider_id = p_provider_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  IF v.raw_item_id IS NOT NULL THEN
    RETURN true;
  END IF;
  UPDATE outbox.items i
  SET raw_item_id = p_raw_item_id, provider_chat_jid = COALESCE(i.provider_chat_jid, p_chat_jid),
      linked_at = COALESCE(i.linked_at, pg_catalog.now()), link_method = COALESCE(i.link_method, p_method)
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'ingest', outbox._caller_class(), 'linked', v.state, v.state, v.channel,
                                  v.risk_class, v.content_sha256, pg_catalog.jsonb_build_object('side', 'raw', 'method', p_method));
  RETURN true;
END
$$;

-- Processor side: the finished document. Same rules.
CREATE FUNCTION outbox.outbox_link_document(p_provider_id text, p_document_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.provider_id = p_provider_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  IF v.document_id IS NOT NULL THEN
    RETURN true;
  END IF;
  UPDATE outbox.items i
  SET document_id = p_document_id, linked_at = COALESCE(i.linked_at, pg_catalog.now()),
      link_method = COALESCE(i.link_method, 'echo')
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'ingest', outbox._caller_class(), 'linked', v.state, v.state, v.channel,
                                  v.risk_class, v.content_sha256, '{"side": "document"}'::jsonb);
  RETURN true;
END
$$;

-- 11. Retention hook: 30 days after terminal (90 days after claim for an unresolved
--     `unknown`), bodies and raw_mime are gone ------
CREATE FUNCTION outbox.outbox_purge_bodies(p_days integer DEFAULT 30) RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_n integer;
BEGIN
  IF p_days IS NULL OR p_days < 30 THEN
    RAISE EXCEPTION 'retention_floor';
  END IF;
  UPDATE outbox.items i
  SET payload = '{}'::jsonb, target = '{}'::jsonb, raw_mime = NULL, bodies_purged_at = pg_catalog.now()
  WHERE i.bodies_purged_at IS NULL
    AND ((i.terminal_at IS NOT NULL AND i.terminal_at < pg_catalog.now() - pg_catalog.make_interval(days => p_days))
         -- Backstop (Architect 51-r1 S6): an `unknown` row the owner never resolved has no
         -- terminal_at; its target and payload do not live forever.
         OR (i.state = 'unknown' AND i.claimed_at < pg_catalog.now() - interval '90 days'));
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n;
END
$$;

-- 12. Grants --------------------------------------------------------------------
-- Safety net over the default-privilege revoke: nothing in either schema is
-- executable by PUBLIC. (Static SQL, run once, never from a function.)
DO $$
DECLARE
  f record;
BEGIN
  FOR f IN
    SELECT p.oid::regprocedure AS sig
    FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
    WHERE n.nspname IN ('outbox', 'send_audit')
  LOOP
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', f.sig);
  END LOOP;
END $$;

GRANT USAGE ON SCHEMA outbox TO context_dispatcher, context_mcp, context_retention, context_owner, context_writer, context_processor;

GRANT EXECUTE ON FUNCTION
  outbox.outbox_claim(text, text, integer),
  outbox.outbox_store_raw_mime(uuid, bytea),
  outbox.outbox_mark_sent(uuid, text),
  outbox.outbox_mark_unknown(uuid, text),
  outbox.outbox_mark_failed(uuid, text),
  outbox.outbox_approve_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz),
  outbox.outbox_reject_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz),
  outbox.outbox_send_caps_check(text, text),
  outbox.outbox_expire_due(),
  outbox.outbox_reap_stale(),
  outbox.outbox_resolve_unknown(uuid, text, text, text),
  outbox.outbox_link_raw(text, uuid, text, text),
  outbox.outbox_provider_lookup(text),
  outbox.outbox_control_enabled(text),
  outbox.outbox_control_get(text),
  outbox.outbox_control_trip(text, text)
  TO context_dispatcher;

GRANT EXECUTE ON FUNCTION
  outbox.outbox_create_draft(text, text, text, text, text, jsonb, jsonb, uuid),
  outbox.outbox_approve_token(uuid, text, text),
  outbox.outbox_cancel(uuid, text),
  outbox.outbox_reject(uuid, text, text),
  outbox.outbox_get(uuid, text),
  outbox.outbox_list(text, text, integer),
  outbox.outbox_get_for_approval(uuid, text),
  outbox.outbox_audit_list(bigint, integer),
  outbox.outbox_control_get(text),
  outbox.outbox_control_disable(text, text, text),
  outbox.outbox_control_trip(text, text)
  TO context_mcp;

GRANT EXECUTE ON FUNCTION
  outbox.outbox_control_disable(text, text, text),
  outbox.outbox_control_get(text),
  outbox.outbox_control_trip(text, text),
  outbox.outbox_audit_verify(bigint, text),
  outbox.outbox_audit_purge(),
  outbox.outbox_purge_bodies(integer),
  outbox.outbox_tip_get(),
  outbox.outbox_tip_record()
  TO context_retention;

GRANT EXECUTE ON FUNCTION
  outbox.outbox_control_enable(text, text, text),
  outbox.outbox_control_disable(text, text, text),
  outbox.outbox_control_get(text),
  outbox.outbox_resolve_unknown(uuid, text, text, text),
  -- read-only: the enable challenge shows the current chain tip (SA-RPT-27 R51-F4)
  outbox.outbox_audit_verify(bigint, text)
  TO context_owner;

GRANT EXECUTE ON FUNCTION outbox.outbox_link_raw(text, uuid, text, text), outbox.outbox_provider_lookup(text)
  TO context_writer;
GRANT EXECUTE ON FUNCTION outbox.outbox_link_document(text, uuid), outbox.outbox_provider_lookup(text)
  TO context_processor;

RESET ROLE;
