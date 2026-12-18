-- MS-10: owner approval in the Grok Bot app, Option P (messaging-send v2.4,
-- ADR-0015, Security Reviewer SA-RPT-45 including r2). NOTHING in this file sends a message,
-- enables a channel, opens the class A gate, creates a secret or grants a table
-- privilege to a login role. Both channels stay disabled (outbox.control is not
-- touched); the gate stays closed (outbox.policy_gates is not touched).
--
-- What this adds
--   1. Role context_approval (LOGIN, no DSN secret, no Terraform user yet): the
--      approval service's database identity. It is the ONLY role that can create
--      an evidence-P approval row (outbox.approvals) or register a passkey.
--   2. Tables (schema outbox, owner context_outbox_owner, no login role has any
--      table privilege, like every other table in the schema):
--        passkey_credentials  credentials the owner enrolled himself (id, public key, sign count, revoked_at)
--        enrolment_tokens     one-time enrolment tokens minted by context_owner (hash only, TTL <= 15 minutes, 1 or 2 uses)
--        approval_requests    one request = one draft = one canonical hash = one nonce (hash only), expiry <= 15 minutes
--        approvals            the evidence row. Foreign keys tie it to exactly one request, one draft and one hash,
--                             so an approval with no matching request cannot be inserted (and the
--                             outbox_approval_orphans() check finds one written around the FKs).
--   3. Functions (all SECURITY DEFINER, pinned search_path, no dynamic SQL, no PUBLIC execute).
--   4. outbox_claim (replaced, same signature, owner and grant): a passkey- or
--      card-tap-approved row is claimed only with an unconsumed approval whose draft
--      digest still matches (P: from a credential that is still active; R: after the
--      hold, with the R gate still open and the daily cap not reached); the approval is
--      consumed (consumed_at, audit approval_consumed) in the same transaction that
--      moves the row to sending. Rows approved by any other path are unchanged.
--   4b. Option R (inert, AC12): evidence 'R' / auth 'card_tap' on the SAME seam. Selectable
--      only while outbox.approval_method_gates 'R' is open, which only context_owner can
--      do and only with a non-empty verified_by (r_risk_acceptance_verified_by); seeded
--      CLOSED and no CLI opens it in this PR (AC13 is not built). R is class A only, at
--      most 5 per Europe/London day, held 120 s in SQL (no parameter can shorten it;
--      cancel voids it), and every R claim queues a send_notices row in the same
--      transaction (the claim fails if the notice cannot be queued).
--   5. outbox.items.approval_path accepts 'owner_passkey'; a trigger refuses that
--      value unless an approvals row for this draft and digest exists.
--   6. send_audit.events: actor_class 'approval_service'; events approval_requested,
--      approval_consumed, passkey_enrol_token, passkey_enrolled, passkey_revoked.
--      outbox._caller_class maps context_approval to approval_service.
--
-- Who can write approvals after this file
--   evidence P (passkey)     : context_approval via outbox_approve_passkey ONLY.
--   owner token (class A)    : context_mcp via outbox_approve_token (unchanged; the owner-approver
--                              token, class A, human-run ctx-approve).
--   evidence R (card tap)    : context_approval via outbox_approve_card_tap ONLY, and only while the R gate is open.
--   self-chat (MS-05)        : context_dispatcher via outbox_approve_selfchat (unchanged in SQL; the
--                              worker no longer wires it unless SELFCHAT_APPROVAL_ENABLED=true, default off).
--   Worker, bridge, bot (context_mcp for drafts), writer, processor, notes, retention: no
--   write path to outbox.approvals, outbox.approval_requests (except the creation of a
--   request by context_mcp, which is never an approval), outbox.passkey_credentials or
--   outbox.enrolment_tokens. They have no table privilege at all (stricter than SELECT
--   only); their read is outbox_approval_status.
--
-- NEW GRANTS (every one in this file). Functions are in schema outbox.
--   context_approval  : CONNECT; USAGE on schema outbox; EXECUTE outbox_approval_request_get,
--       outbox_approve_passkey, outbox_approval_fail, outbox_passkey_active, outbox_passkey_enrol_begin,
--       outbox_passkey_enrol_session, outbox_passkey_enrol_finish, outbox_passkey_enrol_assert_begin,
--       outbox_passkey_enrol_assert_finish, outbox_approve_card_tap, outbox_sent_to, outbox_approval_status;
--       it holds NO EXECUTE on outbox_create_draft, outbox_claim or any send function (AC19);
--       column SELECT on identities (kind, value, owner_confirmed_at) and documents (source, metadata,
--       occurred_at), which the exact-handle class A eligibility question reads (Store.ClassAEligibleIdentity),
--       so the service can re-check eligibility at approve time without a send credential.
--   context_mcp       : EXECUTE outbox_approval_request_create, outbox_approval_status
--   context_dispatcher: EXECUTE outbox_approval_status, outbox_notice_pending, outbox_notice_mark_sent
--   context_owner     : EXECUTE outbox_passkey_enrol_token_create, outbox_passkey_list, outbox_passkey_revoke,
--                       outbox_r_gate_get, outbox_r_gate_set
--   context_retention : EXECUTE outbox_approval_orphans, outbox_notice_backlog, outbox_r_gate_get
--   Nobody gets a table privilege.

-- 1. Role -------------------------------------------------------------------------
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_approval') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_approval LOGIN PASSWORD 'context_approval';
    ELSE
      CREATE ROLE context_approval LOGIN;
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
    FROM pg_roles WHERE rolname = 'context_approval'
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
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser') THEN
    RETURN;
  END IF;
  IF NOT pg_has_role('context_approval', 'cloudsqlsuperuser', 'MEMBER') THEN
    RETURN;
  END IF;
  BEGIN
    EXECUTE 'REVOKE cloudsqlsuperuser FROM context_approval';
  EXCEPTION
    WHEN insufficient_privilege THEN
      RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_approval: ADMIN OPTION on cloudsqlsuperuser is required';
  END;
  IF pg_has_role('context_approval', 'cloudsqlsuperuser', 'MEMBER') THEN
    RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_approval: the executing role cannot drop a grant it did not make';
  END IF;
END $$;

DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO context_approval', current_database());
END $$;

GRANT SELECT (kind, value, owner_confirmed_at) ON identities TO context_approval;
GRANT SELECT (source, metadata, occurred_at) ON documents TO context_approval;

SET LOCAL ROLE context_outbox_owner;

ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
GRANT USAGE ON SCHEMA outbox TO context_approval;

-- 2. Audit vocabulary -----------------------------------------------------------------
ALTER TABLE send_audit.events DROP CONSTRAINT events_actor_class_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_actor_class_check
  CHECK (actor_class IN ('client', 'dispatcher', 'owner_cli', 'system', 'ingest', 'approval_service'));
ALTER TABLE send_audit.events DROP CONSTRAINT events_event_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_event_check
  CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked', 'unknown', 'failed',
                   'cancelled', 'expired', 'kill_switch', 'policy_denied',
                   'approval_requested', 'approval_consumed', 'approval_gate', 'passkey_enrol_token', 'passkey_enrolled', 'passkey_revoked'));

ALTER TABLE outbox.items DROP CONSTRAINT items_approval_path_check;
ALTER TABLE outbox.items ADD CONSTRAINT items_approval_path_check
  CHECK (approval_path IN ('owner_selfchat', 'owner_token', 'owner_passkey', 'owner_card'));

CREATE OR REPLACE FUNCTION outbox._caller_class() RETURNS text LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT CASE session_user
    WHEN 'context_owner' THEN 'owner_cli'
    WHEN 'context_dispatcher' THEN 'dispatcher'
    WHEN 'context_mcp' THEN 'client'
    WHEN 'context_approval' THEN 'approval_service'
    WHEN 'context_writer' THEN 'ingest'
    WHEN 'context_processor' THEN 'ingest'
    ELSE 'system' END
$$;

-- 3. Tables -----------------------------------------------------------------------------
-- A credential the owner enrolled himself. credential is the relying-party library's own
-- record (public key, flags, authenticator data); sign_count is authoritative here.
CREATE TABLE outbox.passkey_credentials (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  credential_id bytea NOT NULL UNIQUE CHECK (octet_length(credential_id) BETWEEN 16 AND 1023),
  credential    jsonb NOT NULL CHECK (jsonb_typeof(credential) = 'object'),
  sign_count    bigint NOT NULL DEFAULT 0 CHECK (sign_count >= 0),
  label         text NOT NULL CHECK (label ~ '^[a-z0-9_.:-]{1,40}$'),
  enrolled_at   timestamptz NOT NULL DEFAULT now(),
  enrolled_via  uuid NOT NULL,
  revoked_at    timestamptz,
  revoked_by    text CHECK (revoked_by ~ '^[a-z0-9_.:-]{1,64}$'),
  revoke_reason text CHECK (revoke_reason ~ '^[a-z0-9_]{1,40}$'),
  CHECK ((revoked_at IS NULL) = (revoked_by IS NULL))
);

CREATE TABLE outbox.enrolment_tokens (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  token_hash     text NOT NULL UNIQUE CHECK (token_hash ~ '^[0-9a-f]{64}$'),
  created_by     text NOT NULL CHECK (created_by ~ '^[a-z0-9_.:-]{1,64}$'),
  created_at     timestamptz NOT NULL DEFAULT now(),
  expires_at     timestamptz NOT NULL,
  max_uses       integer NOT NULL CHECK (max_uses BETWEEN 1 AND 2),
  uses           integer NOT NULL DEFAULT 0,
  begins         integer NOT NULL DEFAULT 0,
  reg_session    jsonb,
  reg_started_at timestamptz,
  -- AC18 (M5): the short code shown only on the owner's TTY (hash only, 5 tries), and for
  -- a token minted while a passkey already exists, an assertion of an enrolled passkey.
  code_hash      text NOT NULL CHECK (code_hash ~ '^[0-9a-f]{64}$'),
  code_fails     integer NOT NULL DEFAULT 0,
  needs_assertion boolean NOT NULL DEFAULT false,
  assert_nonce   bytea,
  assert_started_at timestamptz,
  assert_ok_at   timestamptz,
  CHECK (expires_at > created_at AND expires_at <= created_at + interval '15 minutes'),
  CHECK (uses >= 0 AND uses <= max_uses),
  CHECK (reg_session IS NULL OR jsonb_typeof(reg_session) = 'object')
);

CREATE TABLE outbox.approval_requests (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  draft_id     uuid NOT NULL REFERENCES outbox.items (id),
  -- items.content_sha256 when the request was made (target, payload, ref). SQL can
  -- recompute it, so approve and claim re-check it themselves.
  draft_digest text NOT NULL CHECK (draft_digest ~ '^[0-9a-f]{64}$'),
  -- The Go canonical hash (ms10-canon-v1) of exactly what the page shows. The service
  -- recomputes it from the stored draft at render and at approve; the WebAuthn
  -- challenge is SHA-256("ms10-approve-v1" || content_hash || nonce).
  content_hash text NOT NULL CHECK (content_hash ~ '^[0-9a-f]{64}$'),
  -- SHA-256 of the 32-byte nonce. The nonce itself is never stored.
  nonce_hash   text NOT NULL UNIQUE CHECK (nonce_hash ~ '^[0-9a-f]{64}$'),
  -- SHA-256 of the unguessable URL token (32 random bytes) the page is fetched by (AC21).
  link_hash    text NOT NULL UNIQUE CHECK (link_hash ~ '^[0-9a-f]{64}$'),
  method       text NOT NULL DEFAULT 'P' CHECK (method IN ('P', 'R')),
  requested_by text NOT NULL CHECK (requested_by ~ '^[a-z0-9_.:-]{1,64}$'),
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,
  state        text NOT NULL DEFAULT 'pending'
               CHECK (state IN ('pending', 'approved', 'consumed', 'expired', 'refused', 'superseded')),
  fail_count   integer NOT NULL DEFAULT 0 CHECK (fail_count >= 0),
  decided_at   timestamptz,
  CHECK (expires_at > created_at AND expires_at <= created_at + interval '15 minutes'),
  UNIQUE (id, draft_id, content_hash, nonce_hash)
);
CREATE INDEX approval_requests_draft_idx ON outbox.approval_requests (draft_id, created_at);
CREATE UNIQUE INDEX approval_requests_one_pending ON outbox.approval_requests (draft_id) WHERE state = 'pending';

CREATE TABLE outbox.approvals (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  request_id      uuid NOT NULL UNIQUE,
  draft_id        uuid NOT NULL UNIQUE REFERENCES outbox.items (id),
  draft_digest    text NOT NULL CHECK (draft_digest ~ '^[0-9a-f]{64}$'),
  content_hash    text NOT NULL CHECK (content_hash ~ '^[0-9a-f]{64}$'),
  nonce_hash      text NOT NULL CHECK (nonce_hash ~ '^[0-9a-f]{64}$'),
  credential_ref  uuid REFERENCES outbox.passkey_credentials (id),
  evidence_type   text NOT NULL CHECK (evidence_type IN ('P', 'R')),
  auth_method     text NOT NULL CHECK (auth_method IN ('webauthn', 'card_tap')),
  approval_channel text NOT NULL CHECK (approval_channel = 'grok_app_link'),
  sign_count      bigint NOT NULL DEFAULT 0 CHECK (sign_count >= 0),
  approved_at     timestamptz NOT NULL DEFAULT now(),
  -- R only: dispatch waits until here. Set by SQL from outbox.limits, never by a caller.
  hold_until      timestamptz,
  consumed_at     timestamptz,
  CHECK ((evidence_type = 'P' AND auth_method = 'webauthn' AND credential_ref IS NOT NULL AND hold_until IS NULL)
      OR (evidence_type = 'R' AND auth_method = 'card_tap' AND credential_ref IS NULL AND hold_until IS NOT NULL)),
  FOREIGN KEY (request_id, draft_id, content_hash, nonce_hash)
    REFERENCES outbox.approval_requests (id, draft_id, content_hash, nonce_hash)
);

INSERT INTO outbox.limits (name, value) VALUES ('r_daily_cap', 5), ('r_hold_seconds', 120);

-- Option R (inert): the gate that makes R selectable at all. Seeded CLOSED. It opens only
-- through outbox_r_gate_set by context_owner with a non-empty verified_by (the owner's own
-- recorded risk acceptance, r_risk_acceptance_verified_by). No CLI opens it in this PR.
CREATE TABLE outbox.approval_method_gates (
  method      text PRIMARY KEY CHECK (method = 'R'),
  enabled     boolean NOT NULL DEFAULT false,
  verified_by text,
  changed_by  text,
  changed_at  timestamptz NOT NULL DEFAULT now(),
  CHECK (NOT enabled OR (verified_by IS NOT NULL AND char_length(btrim(verified_by)) BETWEEN 3 AND 200))
);
INSERT INTO outbox.approval_method_gates (method, enabled, changed_by) VALUES ('R', false, 'migration');
CREATE TRIGGER approval_method_gates_no_delete BEFORE DELETE ON outbox.approval_method_gates
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER approval_method_gates_no_truncate BEFORE TRUNCATE ON outbox.approval_method_gates
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

-- The post-send notice to the owner (R). One row per R send, written in the claim transaction,
-- so a claim that cannot queue its notice does not send. No address and no body: the mailer
-- (not built) reads the draft's target through outbox_notice_pending and uses its own
-- configured destination.
CREATE TABLE outbox.send_notices (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  draft_id    uuid NOT NULL UNIQUE REFERENCES outbox.items (id),
  channel     text NOT NULL CHECK (channel IN ('whatsapp', 'email')),
  hash_prefix text NOT NULL CHECK (hash_prefix ~ '^[0-9a-f]{8}$'),
  state       text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'sent')),
  queued_at   timestamptz NOT NULL DEFAULT now(),
  sent_at     timestamptz
);
CREATE FUNCTION outbox.send_notices_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF OLD.state <> 'queued' OR NEW.state <> 'sent' OR NEW.id <> OLD.id OR NEW.draft_id <> OLD.draft_id
     OR NEW.channel <> OLD.channel OR NEW.hash_prefix <> OLD.hash_prefix OR NEW.queued_at <> OLD.queued_at THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER send_notices_guard BEFORE UPDATE ON outbox.send_notices
  FOR EACH ROW EXECUTE FUNCTION outbox.send_notices_guard();
CREATE TRIGGER send_notices_no_delete BEFORE DELETE ON outbox.send_notices
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER send_notices_no_truncate BEFORE TRUNCATE ON outbox.send_notices
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

-- Midnight Europe/London today.
CREATE FUNCTION outbox._london_day_start() RETURNS timestamptz LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT pg_catalog.date_trunc('day', pg_catalog.now() AT TIME ZONE 'Europe/London') AT TIME ZONE 'Europe/London' $$;

CREATE FUNCTION outbox.passkey_credentials_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.id <> OLD.id OR NEW.credential_id <> OLD.credential_id OR NEW.credential IS DISTINCT FROM OLD.credential
     OR NEW.label <> OLD.label OR NEW.enrolled_at <> OLD.enrolled_at OR NEW.enrolled_via <> OLD.enrolled_via THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF NEW.sign_count < OLD.sign_count THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF OLD.revoked_at IS NOT NULL AND (NEW.revoked_at IS DISTINCT FROM OLD.revoked_at OR NEW.revoked_by IS DISTINCT FROM OLD.revoked_by) THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER passkey_credentials_guard BEFORE UPDATE ON outbox.passkey_credentials
  FOR EACH ROW EXECUTE FUNCTION outbox.passkey_credentials_guard();

CREATE FUNCTION outbox.approval_requests_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.id <> OLD.id OR NEW.draft_id <> OLD.draft_id OR NEW.draft_digest <> OLD.draft_digest
     OR NEW.content_hash <> OLD.content_hash OR NEW.nonce_hash <> OLD.nonce_hash
     OR NEW.requested_by <> OLD.requested_by OR NEW.created_at <> OLD.created_at OR NEW.expires_at <> OLD.expires_at THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  -- One way only: pending -> approved -> consumed, or pending -> expired/refused/superseded.
  IF NEW.state <> OLD.state AND NOT (
       (OLD.state = 'pending' AND NEW.state IN ('approved', 'expired', 'refused', 'superseded'))
    OR (OLD.state = 'approved' AND NEW.state = 'consumed')) THEN
    RAISE EXCEPTION 'illegal_transition';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER approval_requests_guard BEFORE UPDATE ON outbox.approval_requests
  FOR EACH ROW EXECUTE FUNCTION outbox.approval_requests_guard();

CREATE FUNCTION outbox.approvals_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  -- Only consumed_at moves, once, from NULL.
  IF OLD.consumed_at IS NOT NULL OR NEW.consumed_at IS NULL
     OR (to_jsonb(NEW) - 'consumed_at') IS DISTINCT FROM (to_jsonb(OLD) - 'consumed_at') THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER approvals_guard BEFORE UPDATE ON outbox.approvals
  FOR EACH ROW EXECUTE FUNCTION outbox.approvals_guard();

CREATE TRIGGER passkey_credentials_no_delete BEFORE DELETE ON outbox.passkey_credentials
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER passkey_credentials_no_truncate BEFORE TRUNCATE ON outbox.passkey_credentials
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER enrolment_tokens_no_delete BEFORE DELETE ON outbox.enrolment_tokens
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER enrolment_tokens_no_truncate BEFORE TRUNCATE ON outbox.enrolment_tokens
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER approval_requests_no_delete BEFORE DELETE ON outbox.approval_requests
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER approval_requests_no_truncate BEFORE TRUNCATE ON outbox.approval_requests
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER approvals_no_delete BEFORE DELETE ON outbox.approvals
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER approvals_no_truncate BEFORE TRUNCATE ON outbox.approvals
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

-- A row can carry approval_path = owner_passkey only if the evidence row exists for
-- this draft and its current digest (defence in depth under the function that sets it).
CREATE FUNCTION outbox.items_passkey_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.approval_path IN ('owner_passkey', 'owner_card') AND OLD.approval_path IS DISTINCT FROM NEW.approval_path THEN
    IF NOT EXISTS (SELECT 1 FROM outbox.approvals a
                   WHERE a.draft_id = NEW.id AND a.draft_digest = NEW.content_sha256
                     AND a.evidence_type = CASE NEW.approval_path WHEN 'owner_passkey' THEN 'P' ELSE 'R' END) THEN
      RAISE EXCEPTION 'approval_missing';
    END IF;
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER items_passkey_guard BEFORE UPDATE ON outbox.items
  FOR EACH ROW EXECUTE FUNCTION outbox.items_passkey_guard();

-- 4. Enrolment (owner mints the token; the approval service completes the ceremony) ------
-- M5 / AC18. The token is minted on the owner's TTY together with a short code that is shown
-- only there and typed on the phone page (code_hash only; five wrong tries kill the token).
-- A token minted while an active passkey already exists (needs_assertion) allows ONE key and
-- needs an assertion of an enrolled passkey first; only a token minted with no active passkey
-- is a first-key token, which allows the first key and one same-sitting backup.
CREATE FUNCTION outbox.outbox_passkey_enrol_token_create(p_token_hash text, p_code_hash text, p_actor text,
                                                         p_max_uses integer DEFAULT 2, p_ttl_seconds integer DEFAULT 900)
RETURNS TABLE (token_id uuid, expires_at timestamptz, needs_assertion boolean)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_id uuid;
  v_exp timestamptz;
  v_need boolean;
BEGIN
  IF session_user <> 'context_owner' THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  PERFORM outbox._check_actor(p_actor);
  IF p_token_hash IS NULL OR p_token_hash !~ '^[0-9a-f]{64}$' OR p_code_hash IS NULL OR p_code_hash !~ '^[0-9a-f]{64}$'
     OR p_max_uses IS NULL OR p_max_uses NOT BETWEEN 1 AND 2
     OR p_ttl_seconds IS NULL OR p_ttl_seconds NOT BETWEEN 60 AND 900 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  v_need := EXISTS (SELECT 1 FROM outbox.passkey_credentials c WHERE c.revoked_at IS NULL);
  IF v_need THEN
    p_max_uses := 1;
  END IF;
  v_exp := pg_catalog.now() + pg_catalog.make_interval(secs => p_ttl_seconds);
  INSERT INTO outbox.enrolment_tokens (token_hash, code_hash, created_by, expires_at, max_uses, needs_assertion)
  VALUES (p_token_hash, p_code_hash, p_actor, v_exp, p_max_uses, v_need) RETURNING id INTO v_id;
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'passkey_enrol_token', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('tok', pg_catalog.left(p_token_hash, 16), 'uses', p_max_uses,
                                                                'assert', v_need));
  RETURN QUERY SELECT v_id, v_exp, v_need;
END
$$;

-- NULL when the token may be used now, else a code. Does not look at the code.
CREATE FUNCTION outbox._enrol_token_state(v outbox.enrolment_tokens) RETURNS text
LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT CASE WHEN v.expires_at <= pg_catalog.now() THEN 'token_expired'
              WHEN v.uses >= v.max_uses THEN 'token_used'
              WHEN v.code_fails >= 5 THEN 'code_locked'
              ELSE NULL END
$$;

-- Checks the code and counts a miss. Returns NULL for a match. The caller commits the
-- miss (it returns a code, it does not raise).
CREATE FUNCTION outbox._enrol_code_check(p_token_id uuid, p_stored text, p_given text) RETURNS text
LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_given IS NOT NULL AND p_given ~ '^[0-9a-f]{64}$' AND p_given = p_stored THEN
    RETURN NULL;
  END IF;
  UPDATE outbox.enrolment_tokens t SET code_fails = t.code_fails + 1 WHERE t.id = p_token_id;
  RETURN 'code_invalid';
END
$$;

-- Step 1 for a token that needs an assertion: the code, then a server nonce to challenge.
CREATE FUNCTION outbox.outbox_passkey_enrol_assert_begin(p_token_hash text, p_code_hash text, p_nonce bytea)
RETURNS TABLE (code text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.enrolment_tokens%ROWTYPE;
  v_code text;
BEGIN
  IF p_token_hash IS NULL OR p_token_hash !~ '^[0-9a-f]{64}$' OR p_nonce IS NULL OR pg_catalog.octet_length(p_nonce) <> 32 THEN
    RETURN QUERY SELECT 'token_invalid'::text;
    RETURN;
  END IF;
  SELECT t.* INTO v FROM outbox.enrolment_tokens t WHERE t.token_hash = p_token_hash FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'token_invalid'::text;
    RETURN;
  END IF;
  v_code := outbox._enrol_token_state(v);
  IF v_code IS NULL AND NOT v.needs_assertion THEN
    v_code := 'not_required';
  END IF;
  IF v_code IS NULL THEN
    v_code := outbox._enrol_code_check(v.id, v.code_hash, p_code_hash);
  END IF;
  IF v_code IS NULL THEN
    UPDATE outbox.enrolment_tokens t SET assert_nonce = p_nonce, assert_started_at = pg_catalog.now() WHERE t.id = v.id;
    v_code := 'ok';
  END IF;
  RETURN QUERY SELECT v_code;
END
$$;

CREATE FUNCTION outbox.outbox_passkey_enrol_assert_session(p_token_hash text)
RETURNS TABLE (code text, nonce bytea)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.enrolment_tokens%ROWTYPE;
  v_code text;
BEGIN
  IF p_token_hash IS NULL OR p_token_hash !~ '^[0-9a-f]{64}$' THEN
    RETURN QUERY SELECT 'token_invalid'::text, NULL::bytea;
    RETURN;
  END IF;
  SELECT t.* INTO v FROM outbox.enrolment_tokens t WHERE t.token_hash = p_token_hash;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'token_invalid'::text, NULL::bytea;
    RETURN;
  END IF;
  v_code := outbox._enrol_token_state(v);
  IF v_code IS NULL AND (v.assert_nonce IS NULL OR v.assert_started_at < pg_catalog.now() - interval '5 minutes') THEN
    v_code := 'no_session';
  END IF;
  IF v_code IS NOT NULL THEN
    RETURN QUERY SELECT v_code, NULL::bytea;
    RETURN;
  END IF;
  RETURN QUERY SELECT 'ok'::text, v.assert_nonce;
END
$$;

-- The service verified an assertion by an enrolled, active passkey over the token's nonce.
CREATE FUNCTION outbox.outbox_passkey_enrol_assert_finish(p_token_hash text, p_credential_id bytea, p_sign_count bigint)
RETURNS TABLE (code text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.enrolment_tokens%ROWTYPE;
  c outbox.passkey_credentials%ROWTYPE;
  v_code text;
BEGIN
  IF p_token_hash IS NULL OR p_token_hash !~ '^[0-9a-f]{64}$' OR p_credential_id IS NULL OR p_sign_count IS NULL OR p_sign_count < 0 THEN
    RETURN QUERY SELECT 'token_invalid'::text;
    RETURN;
  END IF;
  SELECT t.* INTO v FROM outbox.enrolment_tokens t WHERE t.token_hash = p_token_hash FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'token_invalid'::text;
    RETURN;
  END IF;
  SELECT k.* INTO c FROM outbox.passkey_credentials k WHERE k.credential_id = p_credential_id;
  v_code := outbox._enrol_token_state(v);
  IF v_code IS NULL AND (NOT v.needs_assertion OR v.assert_nonce IS NULL
                         OR v.assert_started_at < pg_catalog.now() - interval '5 minutes') THEN
    v_code := 'no_session';
  ELSIF v_code IS NULL AND (c.id IS NULL OR c.revoked_at IS NOT NULL) THEN
    v_code := 'credential_unknown';
  ELSIF v_code IS NULL AND NOT ((c.sign_count = 0 AND p_sign_count = 0) OR p_sign_count > c.sign_count) THEN
    v_code := 'sign_count_regressed';
  END IF;
  IF v_code IS NOT NULL THEN
    RETURN QUERY SELECT v_code;
    RETURN;
  END IF;
  UPDATE outbox.passkey_credentials k SET sign_count = p_sign_count WHERE k.id = c.id;
  UPDATE outbox.enrolment_tokens t SET assert_ok_at = pg_catalog.now(), assert_nonce = NULL WHERE t.id = v.id;
  RETURN QUERY SELECT 'ok'::text;
END
$$;

CREATE FUNCTION outbox.outbox_passkey_enrol_begin(p_token_hash text, p_code_hash text, p_session jsonb)
RETURNS TABLE (code text, remaining integer)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.enrolment_tokens%ROWTYPE;
  v_code text;
BEGIN
  IF p_token_hash IS NULL OR p_token_hash !~ '^[0-9a-f]{64}$' OR p_session IS NULL OR pg_catalog.jsonb_typeof(p_session) <> 'object' THEN
    RETURN QUERY SELECT 'token_invalid'::text, 0;
    RETURN;
  END IF;
  SELECT t.* INTO v FROM outbox.enrolment_tokens t WHERE t.token_hash = p_token_hash FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'token_invalid'::text, 0;
    RETURN;
  END IF;
  v_code := outbox._enrol_token_state(v);
  IF v_code IS NULL AND v.begins >= 10 THEN
    v_code := 'token_used';
  END IF;
  IF v_code IS NULL THEN
    v_code := outbox._enrol_code_check(v.id, v.code_hash, p_code_hash);
  END IF;
  IF v_code IS NULL AND v.needs_assertion
     AND (v.assert_ok_at IS NULL OR v.assert_ok_at < pg_catalog.now() - interval '10 minutes') THEN
    v_code := 'assertion_required';
  END IF;
  IF v_code IS NOT NULL THEN
    RETURN QUERY SELECT v_code, 0;
    RETURN;
  END IF;
  UPDATE outbox.enrolment_tokens t
  SET reg_session = p_session, reg_started_at = pg_catalog.now(), begins = t.begins + 1
  WHERE t.id = v.id;
  RETURN QUERY SELECT 'ok'::text, v.max_uses - v.uses;
END
$$;

CREATE FUNCTION outbox.outbox_passkey_enrol_session(p_token_hash text)
RETURNS TABLE (code text, session jsonb)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.enrolment_tokens%ROWTYPE;
  v_code text;
BEGIN
  IF p_token_hash IS NULL OR p_token_hash !~ '^[0-9a-f]{64}$' THEN
    RETURN QUERY SELECT 'token_invalid'::text, NULL::jsonb;
    RETURN;
  END IF;
  SELECT t.* INTO v FROM outbox.enrolment_tokens t WHERE t.token_hash = p_token_hash;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'token_invalid'::text, NULL::jsonb;
    RETURN;
  END IF;
  v_code := outbox._enrol_token_state(v);
  IF v_code IS NULL AND (v.reg_session IS NULL OR v.reg_started_at < pg_catalog.now() - interval '5 minutes') THEN
    v_code := 'no_session';
  END IF;
  IF v_code IS NOT NULL THEN
    RETURN QUERY SELECT v_code, NULL::jsonb;
    RETURN;
  END IF;
  RETURN QUERY SELECT 'ok'::text, v.reg_session;
END
$$;

CREATE FUNCTION outbox.outbox_passkey_enrol_finish(p_token_hash text, p_credential_id bytea, p_credential jsonb,
                                                   p_sign_count bigint, p_label text)
RETURNS TABLE (code text, remaining integer)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.enrolment_tokens%ROWTYPE;
  v_code text;
  v_label text;
BEGIN
  IF p_token_hash IS NULL OR p_token_hash !~ '^[0-9a-f]{64}$' OR p_credential_id IS NULL OR p_credential IS NULL
     OR pg_catalog.jsonb_typeof(p_credential) <> 'object' OR p_sign_count IS NULL OR p_sign_count < 0 THEN
    RETURN QUERY SELECT 'token_invalid'::text, 0;
    RETURN;
  END IF;
  SELECT t.* INTO v FROM outbox.enrolment_tokens t WHERE t.token_hash = p_token_hash FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT 'token_invalid'::text, 0;
    RETURN;
  END IF;
  v_code := outbox._enrol_token_state(v);
  IF v_code IS NULL AND (v.reg_session IS NULL OR v.reg_started_at < pg_catalog.now() - interval '5 minutes') THEN
    v_code := 'no_session';
  END IF;
  IF v_code IS NULL AND v.needs_assertion
     AND (v.assert_ok_at IS NULL OR v.assert_ok_at < pg_catalog.now() - interval '10 minutes') THEN
    v_code := 'assertion_required';
  END IF;
  IF v_code IS NULL AND EXISTS (SELECT 1 FROM outbox.passkey_credentials c WHERE c.credential_id = p_credential_id) THEN
    v_code := 'credential_exists';
  END IF;
  IF v_code IS NOT NULL THEN
    RETURN QUERY SELECT v_code, 0;
    RETURN;
  END IF;
  v_label := CASE WHEN p_label IS NOT NULL AND p_label ~ '^[a-z0-9_.:-]{1,40}$' THEN p_label ELSE 'passkey' || (v.uses + 1)::text END;
  INSERT INTO outbox.passkey_credentials (credential_id, credential, sign_count, label, enrolled_via)
  VALUES (p_credential_id, p_credential, p_sign_count, v_label, v.id);
  UPDATE outbox.enrolment_tokens t SET uses = t.uses + 1, reg_session = NULL WHERE t.id = v.id;
  PERFORM send_audit.audit_append(NULL, 'approval_service', outbox._caller_class(), 'passkey_enrolled', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object(
                                    'cred', pg_catalog.left(pg_catalog.encode(pg_catalog.sha256(p_credential_id), 'hex'), 16),
                                    'tok', pg_catalog.left(p_token_hash, 16)));
  RETURN QUERY SELECT 'ok'::text, v.max_uses - v.uses - 1;
END
$$;

CREATE FUNCTION outbox.outbox_passkey_active()
RETURNS TABLE (id uuid, credential_id bytea, credential jsonb, sign_count bigint)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT c.id, c.credential_id, c.credential, c.sign_count
  FROM outbox.passkey_credentials c WHERE c.revoked_at IS NULL ORDER BY c.enrolled_at
$$;

CREATE FUNCTION outbox.outbox_passkey_list()
RETURNS TABLE (id uuid, label text, enrolled_at timestamptz, revoked_at timestamptz, sign_count bigint, cred_hash text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT c.id, c.label, c.enrolled_at, c.revoked_at, c.sign_count,
         pg_catalog.left(pg_catalog.encode(pg_catalog.sha256(c.credential_id), 'hex'), 16)
  FROM outbox.passkey_credentials c ORDER BY c.enrolled_at
$$;

CREATE FUNCTION outbox.outbox_passkey_revoke(p_id uuid, p_actor text, p_reason text DEFAULT 'revoked')
RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.passkey_credentials%ROWTYPE;
BEGIN
  IF session_user <> 'context_owner' THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  PERFORM outbox._check_actor(p_actor);
  PERFORM outbox._check_code(p_reason);
  SELECT c.* INTO v FROM outbox.passkey_credentials c WHERE c.id = p_id FOR UPDATE;
  IF NOT FOUND OR v.revoked_at IS NOT NULL THEN
    RETURN false;
  END IF;
  UPDATE outbox.passkey_credentials c
  SET revoked_at = pg_catalog.now(), revoked_by = p_actor, revoke_reason = p_reason WHERE c.id = v.id;
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'passkey_revoked', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object(
                                    'cred', pg_catalog.left(pg_catalog.encode(pg_catalog.sha256(v.credential_id), 'hex'), 16),
                                    'code', p_reason));
  RETURN true;
END
$$;

-- 5. Option R gate (inert) -----------------------------------------------------------------
CREATE FUNCTION outbox.outbox_r_gate_get()
RETURNS TABLE (enabled boolean, verified_by text, changed_by text, changed_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT g.enabled, g.verified_by, g.changed_by, g.changed_at FROM outbox.approval_method_gates g WHERE g.method = 'R' $$;

-- Open: context_owner only, with the recorded risk acceptance (verified_by) non-empty.
-- Close: owner or retention. Nothing in this PR calls it.
CREATE FUNCTION outbox.outbox_r_gate_set(p_open boolean, p_verified_by text, p_actor text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_was boolean;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_open IS NULL THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF p_open AND session_user <> 'context_owner' THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_open AND (p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
                 OR p_verified_by ~ '[\r\n]') THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;
  SELECT g.enabled INTO v_was FROM outbox.approval_method_gates g WHERE g.method = 'R' FOR UPDATE;
  UPDATE outbox.approval_method_gates g
  SET enabled = p_open, verified_by = CASE WHEN p_open THEN pg_catalog.btrim(p_verified_by) ELSE g.verified_by END,
      changed_by = p_actor, changed_at = pg_catalog.now()
  WHERE g.method = 'R';
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'approval_gate', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('method', 'R', 'open', p_open));
  RETURN v_was IS DISTINCT FROM p_open;
END
$$;

-- 6. Requests and approval ----------------------------------------------------------------
-- A request is never an approval. context_mcp (the bot that made the draft) may ask, and only
-- for its own draft, and only while every precondition holds now: the kill switch for the
-- channel is enabled, the class A gate is open for a class A draft, the draft is live and
-- unchanged, and, for P, an active passkey exists (a lost passkey means no request, so class B
-- and above wait for re-enrolment); for R the R gate is open, the draft is class A and the
-- Europe/London daily cap is not reached. A refusal is audited and commits. A new request
-- supersedes the draft's older pending one.
CREATE FUNCTION outbox.outbox_approval_request_create(p_draft_id uuid, p_actor text, p_content_hash text, p_nonce_hash text,
                                                      p_link_hash text, p_method text DEFAULT 'P', p_ttl_seconds integer DEFAULT 900)
RETURNS TABLE (ok boolean, code text, request_id uuid, expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_code text;
  v_id uuid;
  v_exp timestamptz;
  v_recent integer;
  v_pending integer;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_content_hash IS NULL OR p_content_hash !~ '^[0-9a-f]{64}$' OR p_nonce_hash IS NULL OR p_nonce_hash !~ '^[0-9a-f]{64}$'
     OR p_link_hash IS NULL OR p_link_hash !~ '^[0-9a-f]{64}$' OR p_method IS NULL OR p_method NOT IN ('P', 'R')
     OR p_ttl_seconds IS NULL OR p_ttl_seconds NOT BETWEEN 60 AND 900 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.approval_request', 0));
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id FOR UPDATE;
  IF NOT FOUND OR v.created_by <> p_actor THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::uuid, NULL::timestamptz;
    RETURN;
  END IF;
  IF v.kind = 'approval_preview' THEN
    v_code := 'not_permitted';
  ELSIF v.state <> 'draft' THEN
    v_code := 'not_draft';
  ELSIF v.expires_at <= pg_catalog.now() THEN
    v_code := 'draft_expired';
  ELSIF outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    v_code := 'hash_mismatch';
  ELSIF NOT outbox.outbox_control_enabled(v.channel) THEN
    v_code := 'channel_disabled';
  ELSIF v.risk_class = 'A' AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    v_code := 'class_a_gate_closed';
  ELSIF p_method = 'P' AND NOT EXISTS (SELECT 1 FROM outbox.passkey_credentials c WHERE c.revoked_at IS NULL) THEN
    v_code := 'no_passkey';
  ELSIF p_method = 'R' AND NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
    v_code := 'r_not_enabled';
  ELSIF p_method = 'R' AND v.risk_class <> 'A' THEN
    v_code := 'class_a_only';
  ELSIF p_method = 'R' AND (SELECT pg_catalog.count(*) FROM outbox.approval_requests r
                            WHERE r.method = 'R' AND r.created_at >= outbox._london_day_start()
                              AND r.state IN ('pending', 'approved', 'consumed')) >= outbox._limit('r_daily_cap') THEN
    v_code := 'r_daily_cap';
  END IF;
  IF v_code IS NULL THEN
    SELECT pg_catalog.count(*) INTO v_recent FROM outbox.approval_requests r
    WHERE r.draft_id = v.id AND r.created_at > pg_catalog.now() - interval '1 hour';
    SELECT pg_catalog.count(*) INTO v_pending FROM outbox.approval_requests r
    WHERE r.state = 'pending' AND r.expires_at > pg_catalog.now() AND r.draft_id <> v.id;
    IF v_recent >= 5 OR v_pending >= 5 THEN
      v_code := 'rate_limited';
    END IF;
  END IF;
  IF v_code IS NOT NULL THEN
    PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', v_code, 'evidence', p_method, 'step', 'request'));
    RETURN QUERY SELECT false, v_code, NULL::uuid, NULL::timestamptz;
    RETURN;
  END IF;
  UPDATE outbox.approval_requests r SET state = 'superseded', decided_at = pg_catalog.now()
  WHERE r.draft_id = v.id AND r.state = 'pending';
  v_exp := pg_catalog.now() + pg_catalog.make_interval(secs => p_ttl_seconds);
  INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
  VALUES (v.id, v.content_sha256, p_content_hash, p_nonce_hash, p_link_hash, p_method, p_actor, v_exp) RETURNING id INTO v_id;
  PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'approval_requested', v.state, v.state, v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('evidence', p_method,
                                                                'method', CASE p_method WHEN 'P' THEN 'webauthn' ELSE 'card_tap' END,
                                                                'approval_channel', 'grok_app_link',
                                                                'req', v_id::text,
                                                                'jti', pg_catalog.left(p_nonce_hash, 16),
                                                                'chash', pg_catalog.left(p_content_hash, 16)));
  RETURN QUERY SELECT true, 'ok'::text, v_id, v_exp;
END
$$;

-- What the page renders and verifies against, found by the hash of the unguessable URL token.
CREATE FUNCTION outbox.outbox_approval_request_get(p_link_hash text)
RETURNS TABLE (request_id uuid, draft_id uuid, req_state text, expires_at timestamptz, content_hash text, nonce_hash text,
               draft_digest text, channel text, kind text, risk_class text, draft_state text, target jsonb, payload jsonb,
               ref_document_id uuid, draft_expires_at timestamptz, method text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT r.id, r.draft_id, r.state, r.expires_at, r.content_hash, r.nonce_hash, r.draft_digest,
         i.channel, i.kind, i.risk_class, i.state, i.target, i.payload, i.ref_document_id, i.expires_at, r.method
  FROM outbox.approval_requests r JOIN outbox.items i ON i.id = r.draft_id
  WHERE r.link_hash = p_link_hash
$$;

-- The service reports a failed assertion or tap. Five failures kill the request.
CREATE FUNCTION outbox.outbox_approval_fail(p_request_id uuid, p_code text) RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.approval_requests%ROWTYPE;
  i outbox.items%ROWTYPE;
  v_n integer;
BEGIN
  PERFORM outbox._check_code(p_code);
  SELECT r.* INTO v FROM outbox.approval_requests r WHERE r.id = p_request_id FOR UPDATE;
  IF NOT FOUND OR v.state <> 'pending' THEN
    RETURN -1;
  END IF;
  v_n := v.fail_count + 1;
  UPDATE outbox.approval_requests r
  SET fail_count = v_n,
      state = CASE WHEN v_n >= 5 THEN 'refused' ELSE r.state END,
      decided_at = CASE WHEN v_n >= 5 THEN pg_catalog.now() ELSE r.decided_at END
  WHERE r.id = v.id;
  SELECT it.* INTO i FROM outbox.items it WHERE it.id = v.draft_id;
  PERFORM send_audit.audit_append(v.draft_id, 'approval_service', outbox._caller_class(), 'policy_denied', i.state, NULL,
                                  i.channel, i.risk_class, i.content_sha256,
                                  pg_catalog.jsonb_build_object('code', p_code, 'evidence', v.method, 'step', 'assertion',
                                                                'req', v.id::text, 'fails', v_n));
  RETURN v_n;
END
$$;

-- The checks both approve functions share, in order. Returns a refusal code or NULL.
CREATE FUNCTION outbox._approve_common_check(r outbox.approval_requests, v outbox.items, p_nonce_hash text, p_content_hash text)
RETURNS text
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF r.state IN ('approved', 'consumed') THEN
    RETURN 'request_used';
  ELSIF r.state <> 'pending' THEN
    RETURN 'request_' || r.state;
  ELSIF r.expires_at <= pg_catalog.now() THEN
    RETURN 'request_expired';
  ELSIF r.nonce_hash <> p_nonce_hash THEN
    RETURN 'nonce_mismatch';
  ELSIF r.content_hash <> p_content_hash THEN
    RETURN 'hash_mismatch';
  ELSIF v.state <> 'draft' THEN
    RETURN 'not_draft';
  ELSIF v.expires_at <= pg_catalog.now() THEN
    RETURN 'draft_expired';
  ELSIF r.draft_digest <> v.content_sha256
        OR outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    RETURN 'hash_mismatch';
  ELSIF NOT outbox.outbox_control_enabled(v.channel) THEN
    RETURN 'channel_disabled';
  ELSIF v.risk_class = 'A' AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    RETURN 'class_a_gate_closed';
  END IF;
  RETURN NULL;
END
$$;

CREATE FUNCTION outbox.outbox_approve_passkey(p_request_id uuid, p_nonce_hash text, p_content_hash text,
                                              p_credential_id bytea, p_sign_count bigint)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  r outbox.approval_requests%ROWTYPE;
  v outbox.items%ROWTYPE;
  c outbox.passkey_credentials%ROWTYPE;
  v_code text;
  v_exp timestamptz;
  v_cred text;
BEGIN
  IF p_request_id IS NULL OR p_nonce_hash IS NULL OR p_content_hash IS NULL OR p_credential_id IS NULL OR p_sign_count IS NULL
     OR p_sign_count < 0 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT q.* INTO r FROM outbox.approval_requests q WHERE q.id = p_request_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::text, NULL::timestamptz;
    RETURN;
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = r.draft_id FOR UPDATE;
  SELECT k.* INTO c FROM outbox.passkey_credentials k WHERE k.credential_id = p_credential_id;
  v_code := outbox._approve_common_check(r, v, p_nonce_hash, p_content_hash);
  IF v_code IS NULL THEN
    IF r.method <> 'P' THEN
      v_code := 'wrong_method';
    ELSIF c.id IS NULL THEN
      v_code := 'credential_unknown';
    ELSIF c.revoked_at IS NOT NULL THEN
      v_code := 'credential_revoked';
    ELSIF NOT ((c.sign_count = 0 AND p_sign_count = 0) OR p_sign_count > c.sign_count) THEN
      v_code := 'sign_count_regressed';
    END IF;
  END IF;
  IF v_code IS NOT NULL THEN
    IF v_code = 'request_expired' THEN
      UPDATE outbox.approval_requests q SET state = 'expired', decided_at = pg_catalog.now() WHERE q.id = r.id;
    END IF;
    PERFORM send_audit.audit_append(v.id, 'approval_service', outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', v_code, 'evidence', 'P', 'step', 'approve',
                                                                  'req', r.id::text));
    RETURN QUERY SELECT false, v_code, v.state, NULL::timestamptz;
    RETURN;
  END IF;
  v_cred := pg_catalog.left(pg_catalog.encode(pg_catalog.sha256(p_credential_id), 'hex'), 16);
  INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
                                evidence_type, auth_method, approval_channel, sign_count)
  VALUES (r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, c.id, 'P', 'webauthn', 'grok_app_link', p_sign_count);
  UPDATE outbox.approval_requests q SET state = 'approved', decided_at = pg_catalog.now() WHERE q.id = r.id;
  UPDATE outbox.passkey_credentials k SET sign_count = p_sign_count WHERE k.id = c.id;
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 'owner_passkey', approval_path = 'owner_passkey',
      approved_at = pg_catalog.now(), approved_expires_at = v_exp
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'owner_passkey', outbox._caller_class(), 'approved', 'draft', 'approved', v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('path', 'owner_passkey', 'evidence', 'P', 'method', 'webauthn',
                                                                'approval_channel', 'grok_app_link',
                                                                'cred', v_cred, 'req', r.id::text,
                                                                'jti', pg_catalog.left(r.nonce_hash, 16),
                                                                'chash', pg_catalog.left(r.content_hash, 16)));
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp;
END
$$;

-- Option R (inert, AC12): a tap against a live request. Class A only; the R gate must be open;
-- at most outbox.limits r_daily_cap approvals per Europe/London day; the hold
-- (r_hold_seconds) is written here from the limits row, never from an argument.
CREATE FUNCTION outbox.outbox_approve_card_tap(p_request_id uuid, p_nonce_hash text, p_content_hash text)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz, hold_until timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  r outbox.approval_requests%ROWTYPE;
  v outbox.items%ROWTYPE;
  v_code text;
  v_exp timestamptz;
  v_hold timestamptz;
BEGIN
  IF p_request_id IS NULL OR p_nonce_hash IS NULL OR p_content_hash IS NULL THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT q.* INTO r FROM outbox.approval_requests q WHERE q.id = p_request_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::text, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = r.draft_id FOR UPDATE;
  v_code := outbox._approve_common_check(r, v, p_nonce_hash, p_content_hash);
  IF v_code IS NULL THEN
    IF r.method <> 'R' THEN
      v_code := 'wrong_method';
    ELSIF NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
      v_code := 'r_not_enabled';
    ELSIF v.risk_class <> 'A' THEN
      v_code := 'class_a_only';
    ELSIF (SELECT pg_catalog.count(*) FROM outbox.approvals a
           WHERE a.evidence_type = 'R' AND a.approved_at >= outbox._london_day_start()) >= outbox._limit('r_daily_cap') THEN
      v_code := 'r_daily_cap';
    END IF;
  END IF;
  IF v_code IS NOT NULL THEN
    IF v_code = 'request_expired' THEN
      UPDATE outbox.approval_requests q SET state = 'expired', decided_at = pg_catalog.now() WHERE q.id = r.id;
    END IF;
    PERFORM send_audit.audit_append(v.id, 'approval_service', outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', v_code, 'evidence', 'R', 'step', 'approve',
                                                                  'req', r.id::text));
    RETURN QUERY SELECT false, v_code, v.state, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));
  INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
                                evidence_type, auth_method, approval_channel, sign_count, hold_until)
  VALUES (r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'card_tap', 'grok_app_link', 0, v_hold);
  UPDATE outbox.approval_requests q SET state = 'approved', decided_at = pg_catalog.now() WHERE q.id = r.id;
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 'card_tap', approval_path = 'owner_card',
      approved_at = pg_catalog.now(), approved_expires_at = v_exp
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'card_tap', outbox._caller_class(), 'approved', 'draft', 'approved', v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R', 'method', 'card_tap',
                                                                'approval_channel', 'grok_app_link', 'req', r.id::text,
                                                                'jti', pg_catalog.left(r.nonce_hash, 16),
                                                                'chash', pg_catalog.left(r.content_hash, 16),
                                                                'hold', outbox._limit('r_hold_seconds')));
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp, v_hold;
END
$$;

-- The bots' and the worker's read: where the request for a draft stands. No credential, no hash of a nonce.
CREATE FUNCTION outbox.outbox_approval_status(p_draft_id uuid)
RETURNS TABLE (request_id uuid, req_state text, expires_at timestamptz, approved boolean, consumed boolean)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT r.id, r.state, r.expires_at, a.id IS NOT NULL, a.consumed_at IS NOT NULL
  FROM outbox.approval_requests r LEFT JOIN outbox.approvals a ON a.request_id = r.id
  WHERE r.draft_id = p_draft_id ORDER BY r.created_at DESC LIMIT 5
$$;

-- AC7: an approval row with no matching request, a passkey- or card-approved row with no
-- approval, an approval with no audit event, a consumption with no audit event, an R
-- consumption with no notice. Counts only; the retention job logs them and fails.
CREATE FUNCTION outbox.outbox_approval_orphans()
RETURNS TABLE (kind text, n bigint)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT 'approval_without_request'::text, pg_catalog.count(*) FROM outbox.approvals a
   WHERE NOT EXISTS (SELECT 1 FROM outbox.approval_requests r
                     WHERE r.id = a.request_id AND r.draft_id = a.draft_id AND r.content_hash = a.content_hash
                       AND r.nonce_hash = a.nonce_hash AND r.draft_digest = a.draft_digest
                       AND r.method = a.evidence_type AND r.state IN ('approved', 'consumed'))
  UNION ALL
  SELECT 'approved_row_without_approval', pg_catalog.count(*) FROM outbox.items i
   WHERE i.approval_path IN ('owner_passkey', 'owner_card')
     AND NOT EXISTS (SELECT 1 FROM outbox.approvals a WHERE a.draft_id = i.id AND a.draft_digest = i.content_sha256
                       AND a.evidence_type = CASE i.approval_path WHEN 'owner_passkey' THEN 'P' ELSE 'R' END)
  UNION ALL
  SELECT 'approval_without_audit', pg_catalog.count(*) FROM outbox.approvals a
   WHERE NOT EXISTS (SELECT 1 FROM send_audit.events e
                     WHERE e.draft_id = a.draft_id AND e.event = 'approved' AND e.detail ->> 'req' = a.request_id::text)
  UNION ALL
  SELECT 'consumed_without_audit', pg_catalog.count(*) FROM outbox.approvals a
   WHERE a.consumed_at IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM send_audit.events e
                     WHERE e.draft_id = a.draft_id AND e.event = 'approval_consumed' AND e.detail ->> 'req' = a.request_id::text)
  UNION ALL
  SELECT 'r_consumed_without_notice', pg_catalog.count(*) FROM outbox.approvals a
   WHERE a.evidence_type = 'R' AND a.consumed_at IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM outbox.send_notices n WHERE n.draft_id = a.draft_id)
$$;

-- Notices (R). The mailer is not built; these are its surface and the retention job's alert.
CREATE FUNCTION outbox.outbox_notice_pending(p_limit integer DEFAULT 10)
RETURNS TABLE (id uuid, draft_id uuid, channel text, hash_prefix text, target jsonb, queued_at timestamptz, item_state text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  -- item_state lets the mailer say "sent" only for a row that is sent, and "not sent" for one that
  -- was refused after the notice was queued (the class A claim-time eligibility half is in Go).
  SELECT n.id, n.draft_id, n.channel, n.hash_prefix, i.target, n.queued_at, i.state
  FROM outbox.send_notices n JOIN outbox.items i ON i.id = n.draft_id
  WHERE n.state = 'queued' ORDER BY n.queued_at LIMIT GREATEST(1, LEAST(COALESCE(p_limit, 10), 50))
$$;

CREATE FUNCTION outbox.outbox_notice_mark_sent(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  UPDATE outbox.send_notices n SET state = 'sent', sent_at = pg_catalog.now() WHERE n.id = p_id AND n.state = 'queued';
  RETURN FOUND;
END
$$;

-- Queued for more than 15 minutes: the daily job logs approval.notice.stale and fails.
CREATE FUNCTION outbox.outbox_notice_backlog() RETURNS bigint
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT pg_catalog.count(*) FROM outbox.send_notices n WHERE n.state = 'queued' AND n.queued_at < pg_catalog.now() - interval '15 minutes' $$;

-- 7. Claim (same signature as 030; the P and R blocks are new) -------------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer DEFAULT 300)
RETURNS TABLE (code text, retry_after_seconds integer, id uuid, kind text, risk_class text, target jsonb,
               payload jsonb, ref_document_id uuid, raw_mime bytea, content_sha256 text, provider_id text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  ap outbox.approvals%ROWTYPE;
  v_allowed boolean;
  v_cap text;
  v_retry integer;
  v_pcode text;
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
  -- An R row is not claimable until its hold has elapsed (AC12): the hold is in SQL.
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
    AND i.kind <> 'approval_preview'
    AND NOT (i.approval_path = 'owner_card' AND EXISTS (SELECT 1 FROM outbox.approvals h
                                                         WHERE h.draft_id = i.id AND h.hold_until > pg_catalog.now()))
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
  -- AC13: class A is available only while the owner-opened gate is open, now,
  -- not only when the draft was approved. A missing row counts as closed.
  IF v.risk_class = 'A' AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'class_a_gate_closed');
    RETURN QUERY SELECT 'class_a_gate_closed', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  -- MS-10 (AC3, AC4, AC5): a passkey- or card-approved row needs its unconsumed approval, for
  -- this exact draft digest. P: from a credential that is still active. R: class A, the R gate
  -- still open (the hold-expiry re-check) and the daily cap not reached. Anything else cancels
  -- the row; nothing is claimed.
  IF v.approval_path IN ('owner_passkey', 'owner_card') THEN
    SELECT a.* INTO ap FROM outbox.approvals a WHERE a.draft_id = v.id FOR UPDATE;
    v_pcode := CASE
      WHEN NOT FOUND THEN 'approval_missing'
      WHEN ap.consumed_at IS NOT NULL THEN 'approval_consumed'
      WHEN ap.draft_digest <> v.content_sha256 THEN 'hash_mismatch'
      WHEN NOT EXISTS (SELECT 1 FROM outbox.approval_requests r
                       WHERE r.id = ap.request_id AND r.state = 'approved' AND r.content_hash = ap.content_hash
                         AND r.draft_digest = v.content_sha256) THEN 'approval_invalid'
      WHEN ap.evidence_type = 'P' AND NOT EXISTS (SELECT 1 FROM outbox.passkey_credentials k
                                                  WHERE k.id = ap.credential_ref AND k.revoked_at IS NULL)
        THEN 'credential_revoked'
      WHEN ap.evidence_type = 'R' AND v.risk_class <> 'A' THEN 'class_a_only'
      WHEN ap.evidence_type = 'R' AND NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false)
        THEN 'r_not_enabled'
      WHEN ap.evidence_type = 'R' AND (SELECT pg_catalog.count(*) FROM outbox.approvals a2
                                       WHERE a2.evidence_type = 'R' AND a2.consumed_at >= outbox._london_day_start())
                                      >= outbox._limit('r_daily_cap') THEN 'r_daily_cap'
      ELSE NULL END;
    IF v_pcode IS NOT NULL THEN
      PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', v_pcode);
      RETURN QUERY SELECT v_pcode, 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text;
      RETURN;
    END IF;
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
  IF v.approval_path IN ('owner_passkey', 'owner_card') THEN
    -- Consumed in the same transaction as the claim: a second claim, or a second send on the
    -- same approval, cannot happen.
    UPDATE outbox.approvals a SET consumed_at = pg_catalog.now() WHERE a.id = ap.id AND a.consumed_at IS NULL;
    UPDATE outbox.approval_requests r SET state = 'consumed' WHERE r.id = ap.request_id AND r.state = 'approved';
    IF ap.evidence_type = 'R' THEN
      -- The post-send notice is queued here, in the claim transaction. If it cannot be queued
      -- the claim fails and nothing is sent.
      INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix)
      VALUES (v.id, v.channel, pg_catalog.left(v.content_sha256, 8));
    END IF;
    PERFORM send_audit.audit_append(v.id, 'dispatcher', 'dispatcher', 'approval_consumed', 'approved', 'sending', v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('evidence', ap.evidence_type,
                                                                  'method', ap.auth_method,
                                                                  'approval_channel', 'grok_app_link',
                                                                  'req', ap.request_id::text,
                                                                  'jti', pg_catalog.left(ap.nonce_hash, 16),
                                                                  'chash', pg_catalog.left(ap.content_hash, 16)));
  END IF;
  RETURN QUERY SELECT 'ok', 0, v.id, v.kind, v.risk_class, v.target, v.payload, v.ref_document_id, v.raw_mime,
                      v.content_sha256, p_provider_id;
END
$$;

-- 8. Grants ---------------------------------------------------------------------------------
REVOKE ALL ON FUNCTION outbox.outbox_passkey_enrol_token_create(text, text, text, integer, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_enrol_begin(text, text, jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_enrol_session(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_enrol_finish(text, bytea, jsonb, bigint, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_enrol_assert_begin(text, text, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_enrol_assert_session(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_enrol_assert_finish(text, bytea, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_active() FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_list() FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_passkey_revoke(uuid, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_approval_request_create(uuid, text, text, text, text, text, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_approval_request_get(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_approval_fail(uuid, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_approve_passkey(uuid, text, text, bytea, bigint) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_approve_card_tap(uuid, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_approval_status(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_approval_orphans() FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_r_gate_get() FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_r_gate_set(boolean, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_notice_pending(integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_notice_mark_sent(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_notice_backlog() FROM PUBLIC;

GRANT EXECUTE ON FUNCTION outbox.outbox_passkey_enrol_token_create(text, text, text, integer, integer),
                          outbox.outbox_passkey_list(),
                          outbox.outbox_passkey_revoke(uuid, text, text),
                          outbox.outbox_r_gate_get(),
                          outbox.outbox_r_gate_set(boolean, text, text) TO context_owner;
GRANT EXECUTE ON FUNCTION outbox.outbox_passkey_enrol_begin(text, text, jsonb),
                          outbox.outbox_passkey_enrol_session(text),
                          outbox.outbox_passkey_enrol_finish(text, bytea, jsonb, bigint, text),
                          outbox.outbox_passkey_enrol_assert_begin(text, text, bytea),
                          outbox.outbox_passkey_enrol_assert_session(text),
                          outbox.outbox_passkey_enrol_assert_finish(text, bytea, bigint),
                          outbox.outbox_passkey_active(),
                          outbox.outbox_approval_request_get(text),
                          outbox.outbox_approval_fail(uuid, text),
                          outbox.outbox_approve_passkey(uuid, text, text, bytea, bigint),
                          outbox.outbox_approve_card_tap(uuid, text, text),
                          outbox.outbox_approval_status(uuid),
                          outbox.outbox_sent_to(text, text, integer) TO context_approval;
GRANT EXECUTE ON FUNCTION outbox.outbox_approval_request_create(uuid, text, text, text, text, text, integer) TO context_mcp;
GRANT EXECUTE ON FUNCTION outbox.outbox_approval_status(uuid) TO context_mcp, context_dispatcher;
GRANT EXECUTE ON FUNCTION outbox.outbox_notice_pending(integer), outbox.outbox_notice_mark_sent(uuid) TO context_dispatcher;
GRANT EXECUTE ON FUNCTION outbox.outbox_approval_orphans(), outbox.outbox_notice_backlog(), outbox.outbox_r_gate_get() TO context_retention;
GRANT EXECUTE ON FUNCTION outbox.outbox_r_gate_set(boolean, text, text) TO context_retention;

RESET ROLE;
