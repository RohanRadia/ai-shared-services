-- ADR-0016 follow-up (round 72): one privileged retry of the notice self-test after a
-- definite pre-DATA network failure. Forward-only; 041 is not edited.
--
-- Why: the first self-test attempt timed out at the SMTP connect because the Direct VPC
-- egress path had no Cloud NAT (fixed in Terraform, network.tf). 041 allows exactly one
-- attempt ever, so the failed row blocks any further test. This file allows exactly ONE
-- more attempt, and only through a privileged function nobody at runtime can call.
--
-- NOTHING in this file opens the R gate, opens the class A gate, enables a channel, queues a
-- notice, creates a draft or a claim, sends mail, or grants a table privilege to a login
-- role. Applying it does not reopen the row: only an explicit call of
-- outbox_notice_selftest_allow_one_retry does, and the migrate job makes that call only when
-- NOTICE_SELFTEST_ALLOW_RETRY is exactly "true" (cmd/context, off by default).
--
-- What this adds
--   1. outbox.notice_selftest: retry_count (0 or 1), and who allowed the retry, why, when and
--      from which failure code (retry_actor, retry_verified_by, retry_allowed_at,
--      retry_from_code). begin/finish never overwrite those columns. State 'retry_pending'
--      means "a retry was allowed and has not started yet".
--   2. outbox_notice_selftest_allow_one_retry(p_actor, p_verified_by): reopens the row only
--      when state = 'failed', retry_count = 0 and result_code is a definite pre-DATA network
--      code (smtp_timeout, connection_lost: internal/smtpsend KindTimeout and KindConn).
--      Never auth_failed, tls_failure, send_failed, or an unknown/sent row. Returns
--      (ok, reason); a refusal changes nothing. It never deletes the row. Audited as
--      notice_selftest_retry_allowed (codes only).
--   3. outbox_notice_selftest_begin (replaced, same signature, owner and grants): inserts a
--      new row as before; also consumes a 'retry_pending' row with retry_count = 1 (moves it
--      to 'sending'). Every other row (sending, sent, unknown, failed with retry_count 0, or
--      failed with retry_count 1 after the retry ran) returns ok=false. finish is unchanged
--      and still moves only 'sending'.
--
-- NEW GRANTS (every one in this file)
--   context_migrator : USAGE on schema outbox, EXECUTE outbox_notice_selftest_allow_one_retry
--   context_owner    : EXECUTE outbox_notice_selftest_allow_one_retry (already has USAGE from 025)
--   Nobody else. context_ops keeps EXECUTE on begin and finish only; context_r_gate and
--   context_approval get nothing. Nobody gets a table privilege. USAGE lets context_migrator
--   resolve the function name; it does not grant table access.

SET LOCAL ROLE context_outbox_owner;

-- 1. Ledger columns --------------------------------------------------------------------------
ALTER TABLE outbox.notice_selftest
  ADD COLUMN retry_count       integer NOT NULL DEFAULT 0 CHECK (retry_count IN (0, 1)),
  ADD COLUMN retry_actor       text CHECK (retry_actor ~ '^[a-z0-9_.:-]{1,64}$'),
  ADD COLUMN retry_verified_by text CHECK (char_length(retry_verified_by) BETWEEN 3 AND 200 AND retry_verified_by !~ '[\r\n]'),
  ADD COLUMN retry_allowed_at  timestamptz,
  ADD COLUMN retry_from_code   text CHECK (retry_from_code IN ('smtp_timeout', 'connection_lost'));

ALTER TABLE outbox.notice_selftest DROP CONSTRAINT notice_selftest_state_check;
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_state_check
  CHECK (state IN ('sending', 'sent', 'failed', 'unknown', 'retry_pending'));
-- A retry is recorded in full or not at all, and retry_pending only exists with it.
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_retry_recorded
  CHECK ((retry_count = 0 AND retry_actor IS NULL AND retry_verified_by IS NULL AND retry_allowed_at IS NULL
          AND retry_from_code IS NULL AND state <> 'retry_pending')
      OR (retry_count = 1 AND retry_actor IS NOT NULL AND retry_verified_by IS NOT NULL AND retry_allowed_at IS NOT NULL
          AND retry_from_code IS NOT NULL));

-- 2. Audit vocabulary ---------------------------------------------------------------------
ALTER TABLE send_audit.events DROP CONSTRAINT events_event_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_event_check
  CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked', 'unknown', 'failed',
                   'cancelled', 'expired', 'kill_switch', 'policy_denied',
                   'approval_requested', 'approval_consumed', 'approval_gate', 'passkey_enrol_token', 'passkey_enrolled', 'passkey_revoked',
                   'notice_sent', 'notice_selftest_claimed', 'notice_selftest_sent', 'notice_selftest_failed',
                   'notice_selftest_retry_allowed'));

-- 3. The one retry ---------------------------------------------------------------------------
-- ok=false reasons: no_row, not_failed, already_retried, code_not_retryable.
CREATE FUNCTION outbox.outbox_notice_selftest_allow_one_retry(p_actor text, p_verified_by text)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_row outbox.notice_selftest%ROWTYPE;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;
  SELECT * INTO v_row FROM outbox.notice_selftest s WHERE s.singleton FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'no_row'::text;
    RETURN;
  END IF;
  IF v_row.retry_count <> 0 THEN
    RETURN QUERY SELECT false, 'already_retried'::text;
    RETURN;
  END IF;
  IF v_row.state <> 'failed' THEN
    RETURN QUERY SELECT false, 'not_failed'::text;
    RETURN;
  END IF;
  IF v_row.result_code IS NULL OR v_row.result_code NOT IN ('smtp_timeout', 'connection_lost') THEN
    RETURN QUERY SELECT false, 'code_not_retryable'::text;
    RETURN;
  END IF;
  UPDATE outbox.notice_selftest s
  SET state = 'retry_pending', retry_count = 1, retry_actor = p_actor,
      retry_verified_by = pg_catalog.btrim(p_verified_by), retry_allowed_at = pg_catalog.now(),
      retry_from_code = v_row.result_code
  WHERE s.singleton AND s.state = 'failed' AND s.retry_count = 0;
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'notice_selftest_retry_allowed', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('from_code', v_row.result_code));
  RETURN QUERY SELECT true, 'retry_allowed'::text;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_notice_selftest_allow_one_retry(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_notice_selftest_allow_one_retry(text, text) TO context_migrator, context_owner;
-- context_owner already has USAGE (025). context_migrator needs it to resolve the function;
-- SECURITY DEFINER still runs as context_outbox_owner, and no table privilege is granted.
GRANT USAGE ON SCHEMA outbox TO context_migrator;

-- 4. begin consumes an allowed retry exactly once --------------------------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_notice_selftest_begin(p_actor text)
RETURNS TABLE (ok boolean, state text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_state text;
  v_retry boolean := false;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  INSERT INTO outbox.notice_selftest (singleton, state, claimed_by) VALUES (true, 'sending', p_actor)
  ON CONFLICT (singleton) DO NOTHING;
  IF NOT FOUND THEN
    -- The allowed retry: retry_pending moves to sending once; retry_count stays 1, so after
    -- finish the row is never retry_pending again.
    UPDATE outbox.notice_selftest s
    SET state = 'sending', claimed_by = p_actor, claimed_at = pg_catalog.now(), finished_at = NULL, result_code = NULL
    WHERE s.singleton AND s.state = 'retry_pending' AND s.retry_count = 1;
    v_retry := FOUND;
  END IF;
  IF FOUND THEN
    PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'notice_selftest_claimed', NULL, NULL, NULL, NULL, NULL,
                                    CASE WHEN v_retry THEN '{"retry": true}'::jsonb ELSE '{}'::jsonb END);
    RETURN QUERY SELECT true, 'sending'::text;
    RETURN;
  END IF;
  SELECT s.state INTO v_state FROM outbox.notice_selftest s WHERE s.singleton;
  RETURN QUERY SELECT false, v_state;
END
$$;

RESET ROLE;
