-- ADR-0016 (ATL-4, option D): a one-shot R-gate job and a one-shot notice self-test, each
-- with its own narrow database role. Forward-only; 036 to 040 are not edited.
--
-- NOTHING in this file opens the R gate, opens the class A gate, enables a channel, queues a
-- notice, creates a draft or a claim, or grants a table privilege to a login role. The gate
-- row stays as it is (seeded closed in 036).
--
-- What this adds
--   1. Role context_r_gate (group role; NOLOGIN in Cloud SQL, LOGIN with a local password in
--      compose and CI). EXECUTE on outbox_r_gate_set and outbox_r_gate_get only.
--   2. Role context_ops (same shape). EXECUTE on outbox_notice_selftest_begin and
--      outbox_notice_selftest_finish only. It is NOT context_owner, NOT context_approval and
--      cannot reach the R gate, drafts, claims, approvals, notices or the class A gate.
--   3. In Cloud SQL each job logs in as its own Cloud SQL IAM service-account user (no
--      password anywhere: the job presents its own short-lived OAuth token). The IAM user
--      name is the service-account email without ".gserviceaccount.com":
--        context-ops-r-gate@<project>.iam           member of context_r_gate
--        context-ops-notice-selftest@<project>.iam  member of context_ops
--      Membership is granted here for an IAM user that already exists and again after every
--      migrate (migrations.GrantOpsIAMMembers), because Terraform may create the IAM user
--      after this file ran. Only those two exact name shapes are ever granted.
--   4. outbox_r_gate_set (replaced, same signature, owner and grants): open is allowed when
--      session_user is context_owner, context_r_gate, or the r-gate IAM user (exact name
--      shape AND a member of context_r_gate). verified_by (3-200 characters, no CR/LF) stays
--      mandatory. Close is unchanged (any role with EXECUTE: owner, retention, and now
--      context_r_gate). The approval_gate audit append is unchanged.
--   5. outbox.notice_selftest: one row at most (singleton key), so the self-test can make at
--      most one SMTP attempt ever. begin inserts it (state 'sending') and audits
--      notice_selftest_claimed; a second begin returns ok=false and the job sends nothing.
--      finish moves 'sending' to 'sent' / 'failed' / 'unknown' and audits
--      notice_selftest_sent or notice_selftest_failed. The audit detail is codes only: no
--      recipient, subject or body exists anywhere in this table or its events. The table
--      is not outbox.send_notices and nothing here reads or writes send_notices, items,
--      approvals, policy_gates or approval_method_gates, so notice_unsent is untouched.
--
-- NEW GRANTS (every one in this file)
--   context_r_gate : CONNECT; USAGE on schema outbox; EXECUTE outbox_r_gate_set, outbox_r_gate_get
--   context_ops    : CONNECT; USAGE on schema outbox; EXECUTE outbox_notice_selftest_begin,
--                    outbox_notice_selftest_finish
--   Nobody gets a table privilege. No grant to context_owner or context_approval changes.

-- 1. Roles ------------------------------------------------------------------------------
DO $$
DECLARE
  r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['context_r_gate', 'context_ops'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      IF current_user = 'context' THEN
        EXECUTE format('CREATE ROLE %I LOGIN PASSWORD %L', r, r);
      ELSE
        EXECUTE format('CREATE ROLE %I NOLOGIN', r);
      END IF;
    END IF;
  END LOOP;
END $$;

DO $$
DECLARE
  r record;
  attrs text;
BEGIN
  FOR r IN
    SELECT rolname, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls
    FROM pg_roles WHERE rolname IN ('context_r_gate', 'context_ops')
  LOOP
    attrs := '';
    IF r.rolcreaterole THEN attrs := attrs || ' NOCREATEROLE'; END IF;
    IF r.rolcreatedb THEN attrs := attrs || ' NOCREATEDB'; END IF;
    IF r.rolreplication THEN attrs := attrs || ' NOREPLICATION'; END IF;
    IF r.rolbypassrls THEN attrs := attrs || ' NOBYPASSRLS'; END IF;
    IF attrs <> '' THEN
      EXECUTE format('ALTER ROLE %I%s', r.rolname, attrs);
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
  FOREACH r IN ARRAY ARRAY['context_r_gate', 'context_ops'] LOOP
    IF pg_has_role(r, 'cloudsqlsuperuser', 'MEMBER') THEN
      EXECUTE format('REVOKE cloudsqlsuperuser FROM %I', r);
      IF pg_has_role(r, 'cloudsqlsuperuser', 'MEMBER') THEN
        RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from %', r;
      END IF;
    END IF;
  END LOOP;
END $$;

DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO context_r_gate, context_ops', current_database());
END $$;

-- IAM users that already exist (Terraform may also create them later; see the header).
DO $$
DECLARE
  r record;
BEGIN
  FOR r IN SELECT rolname FROM pg_roles WHERE rolname ~ '^context-ops-r-gate@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam$' LOOP
    EXECUTE format('GRANT context_r_gate TO %I', r.rolname);
  END LOOP;
  FOR r IN SELECT rolname FROM pg_roles WHERE rolname ~ '^context-ops-notice-selftest@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam$' LOOP
    EXECUTE format('GRANT context_ops TO %I', r.rolname);
  END LOOP;
END $$;

SET LOCAL ROLE context_outbox_owner;

ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
GRANT USAGE ON SCHEMA outbox TO context_r_gate, context_ops;

-- 2. Audit vocabulary ---------------------------------------------------------------------
ALTER TABLE send_audit.events DROP CONSTRAINT events_event_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_event_check
  CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked', 'unknown', 'failed',
                   'cancelled', 'expired', 'kill_switch', 'policy_denied',
                   'approval_requested', 'approval_consumed', 'approval_gate', 'passkey_enrol_token', 'passkey_enrolled', 'passkey_revoked',
                   'notice_sent', 'notice_selftest_claimed', 'notice_selftest_sent', 'notice_selftest_failed'));

-- 3. Who may open the R gate --------------------------------------------------------------
-- Not SECURITY DEFINER: it reads only session_user and role membership.
CREATE FUNCTION outbox._r_gate_opener() RETURNS boolean LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT session_user = 'context_owner'
      OR session_user = 'context_r_gate'
      OR (session_user ~ '^context-ops-r-gate@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam$'
          AND pg_catalog.pg_has_role(session_user, 'context_r_gate', 'MEMBER'))
$$;
REVOKE ALL ON FUNCTION outbox._r_gate_opener() FROM PUBLIC;

CREATE OR REPLACE FUNCTION outbox.outbox_r_gate_set(p_open boolean, p_verified_by text, p_actor text) RETURNS boolean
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
  IF p_open AND NOT outbox._r_gate_opener() THEN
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

-- 4. Notice self-test ledger -----------------------------------------------------------------
CREATE TABLE outbox.notice_selftest (
  singleton   boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  state       text NOT NULL CHECK (state IN ('sending', 'sent', 'failed', 'unknown')),
  claimed_by  text NOT NULL CHECK (claimed_by ~ '^[a-z0-9_.:-]{1,64}$'),
  claimed_at  timestamptz NOT NULL DEFAULT now(),
  finished_at timestamptz,
  result_code text CHECK (result_code ~ '^[a-z_]{1,40}$')
);
CREATE TRIGGER notice_selftest_no_delete BEFORE DELETE ON outbox.notice_selftest
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER notice_selftest_no_truncate BEFORE TRUNCATE ON outbox.notice_selftest
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

-- At most one attempt, ever. ok=false means a previous run already claimed it (whatever its
-- outcome): the caller must not send.
CREATE FUNCTION outbox.outbox_notice_selftest_begin(p_actor text)
RETURNS TABLE (ok boolean, state text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_state text;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  INSERT INTO outbox.notice_selftest (singleton, state, claimed_by) VALUES (true, 'sending', p_actor)
  ON CONFLICT (singleton) DO NOTHING;
  IF FOUND THEN
    PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'notice_selftest_claimed', NULL, NULL, NULL, NULL, NULL,
                                    '{}'::jsonb);
    RETURN QUERY SELECT true, 'sending'::text;
    RETURN;
  END IF;
  SELECT s.state INTO v_state FROM outbox.notice_selftest s WHERE s.singleton;
  RETURN QUERY SELECT false, v_state;
END
$$;

-- p_result: sent (the server accepted the message), failed (a definite refusal before DATA),
-- unknown (it may have been accepted). Only a 'sending' row moves; nothing ever moves back.
CREATE FUNCTION outbox.outbox_notice_selftest_finish(p_actor text, p_result text, p_code text)
RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_result IS NULL OR p_result NOT IN ('sent', 'failed', 'unknown') OR p_code IS NULL OR p_code !~ '^[a-z_]{1,40}$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  UPDATE outbox.notice_selftest s SET state = p_result, finished_at = pg_catalog.now(), result_code = p_code
  WHERE s.singleton AND s.state = 'sending';
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(),
                                  CASE WHEN p_result = 'sent' THEN 'notice_selftest_sent' ELSE 'notice_selftest_failed' END,
                                  NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('result', p_result, 'code', p_code));
  RETURN true;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_notice_selftest_begin(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_notice_selftest_finish(text, text, text) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION outbox.outbox_r_gate_set(boolean, text, text), outbox.outbox_r_gate_get() TO context_r_gate;
GRANT EXECUTE ON FUNCTION outbox.outbox_notice_selftest_begin(text),
                          outbox.outbox_notice_selftest_finish(text, text, text) TO context_ops;

RESET ROLE;
