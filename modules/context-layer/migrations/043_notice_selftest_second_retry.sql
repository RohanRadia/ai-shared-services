-- Round 75 (CS101 bounce): an SMTP 250 is "unconfirmed", and exactly ONE more privileged
-- retry of the notice self-test. Forward-only; 041 and 042 are not edited.
--
-- Why: the round-74 retry (context-ops-notice-selftest-z8kv9) was accepted by Apple's
-- submission server (250 at the end of DATA) and recorded as sent / accepted. A later Mail
-- Delivery System bounce reported 550 5.7.1 [CS101]. A 250 is acceptance for submission, not
-- inbox delivery, so the self-test now records it as state 'unconfirmed', code smtp_accepted
-- (cmd/ops). The live row is sent / accepted with retry_count = 1, which 042 cannot reopen.
-- This file lets the same privileged function reopen it exactly once more, after the
-- header / EHLO fix, and never again.
--
-- NOTHING in this file opens the R gate, opens the class A gate, enables a channel, queues a
-- notice, creates a draft or a claim, sends mail, rewrites the existing row, or grants
-- anything. Applying it does not reopen the row: only an explicit call of
-- outbox_notice_selftest_allow_one_retry does, and the migrate job makes that call only when
-- NOTICE_SELFTEST_ALLOW_RETRY is exactly "true" (cmd/context, off by default).
--
-- What this changes
--   1. outbox.notice_selftest: state may also be 'unconfirmed'; retry_count IN (0, 1, 2); a
--      retry with retry_count 2 is recorded in full like 1; retry_from_code may also be the
--      first attempt's success code ('accepted', 'smtp_accepted').
--   2. send_audit.events: event 'notice_selftest_unconfirmed' (codes only, like _sent).
--   3. outbox_notice_selftest_finish (replaced, same signature, owner and grants): p_result
--      may also be 'unconfirmed' (audited as notice_selftest_unconfirmed). Still moves only a
--      'sending' row.
--   4. outbox_notice_selftest_allow_one_retry (replaced, same name, same two arguments, same
--      EXECUTE grants: context_migrator and context_owner only). Path 1 is 042's, unchanged:
--      failed + retry_count 0 + smtp_timeout|connection_lost -> retry_pending, retry_count 1.
--      Path 2 is new: state sent|unconfirmed + retry_count 1 + result_code
--      accepted|smtp_accepted -> retry_pending, retry_count 2. retry_count 2 is always
--      already_retried, so the function can never reopen the row a third time.
--   5. outbox_notice_selftest_begin (replaced, same signature, owner and grants): also
--      consumes retry_pending with retry_count 2 (retry_count stays 2).
--
-- NEW GRANTS: none. CREATE OR REPLACE keeps each function's owner and ACL; context_ops keeps
-- EXECUTE on begin and finish only and never gets the allow function.

SET LOCAL ROLE context_outbox_owner;

-- 1. Ledger constraints ------------------------------------------------------------------------
ALTER TABLE outbox.notice_selftest DROP CONSTRAINT notice_selftest_state_check;
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_state_check
  CHECK (state IN ('sending', 'sent', 'unconfirmed', 'failed', 'unknown', 'retry_pending'));

ALTER TABLE outbox.notice_selftest DROP CONSTRAINT notice_selftest_retry_count_check;
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_retry_count_check
  CHECK (retry_count IN (0, 1, 2));

ALTER TABLE outbox.notice_selftest DROP CONSTRAINT notice_selftest_retry_from_code_check;
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_retry_from_code_check
  CHECK (retry_from_code IN ('smtp_timeout', 'connection_lost', 'accepted', 'smtp_accepted'));

ALTER TABLE outbox.notice_selftest DROP CONSTRAINT notice_selftest_retry_recorded;
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_retry_recorded
  CHECK ((retry_count = 0 AND retry_actor IS NULL AND retry_verified_by IS NULL AND retry_allowed_at IS NULL
          AND retry_from_code IS NULL AND state <> 'retry_pending')
      OR (retry_count IN (1, 2) AND retry_actor IS NOT NULL AND retry_verified_by IS NOT NULL AND retry_allowed_at IS NOT NULL
          AND retry_from_code IS NOT NULL));

-- 2. Audit vocabulary ---------------------------------------------------------------------
ALTER TABLE send_audit.events DROP CONSTRAINT events_event_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_event_check
  CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked', 'unknown', 'failed',
                   'cancelled', 'expired', 'kill_switch', 'policy_denied',
                   'approval_requested', 'approval_consumed', 'approval_gate', 'passkey_enrol_token', 'passkey_enrolled', 'passkey_revoked',
                   'notice_sent', 'notice_selftest_claimed', 'notice_selftest_sent', 'notice_selftest_failed',
                   'notice_selftest_retry_allowed', 'notice_selftest_unconfirmed'));

-- 3. finish accepts 'unconfirmed' (an SMTP 250: accepted for submission, delivery unknown) ----
CREATE OR REPLACE FUNCTION outbox.outbox_notice_selftest_finish(p_actor text, p_result text, p_code text)
RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_result IS NULL OR p_result NOT IN ('sent', 'unconfirmed', 'failed', 'unknown') OR p_code IS NULL OR p_code !~ '^[a-z_]{1,40}$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  UPDATE outbox.notice_selftest s SET state = p_result, finished_at = pg_catalog.now(), result_code = p_code
  WHERE s.singleton AND s.state = 'sending';
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(),
                                  CASE p_result WHEN 'sent' THEN 'notice_selftest_sent'
                                                WHEN 'unconfirmed' THEN 'notice_selftest_unconfirmed'
                                                ELSE 'notice_selftest_failed' END,
                                  NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('result', p_result, 'code', p_code));
  RETURN true;
END
$$;

-- 4. The retry function: 042's path unchanged, plus exactly one more -----------------------------
-- ok=false reasons: no_row, already_retried, not_failed, code_not_retryable.
CREATE OR REPLACE FUNCTION outbox.outbox_notice_selftest_allow_one_retry(p_actor text, p_verified_by text)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_row outbox.notice_selftest%ROWTYPE;
  v_next integer;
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
  IF v_row.retry_count = 0 THEN
    -- Path 1 (042): a definite pre-DATA network failure of the first attempt.
    IF v_row.state <> 'failed' THEN
      RETURN QUERY SELECT false, 'not_failed'::text;
      RETURN;
    END IF;
    IF v_row.result_code IS NULL OR v_row.result_code NOT IN ('smtp_timeout', 'connection_lost') THEN
      RETURN QUERY SELECT false, 'code_not_retryable'::text;
      RETURN;
    END IF;
    v_next := 1;
  ELSIF v_row.retry_count = 1 THEN
    -- Path 2 (043): the first retry was accepted by SMTP (250) and later bounced. Only a
    -- finished accepted row; never a failed, unknown, sending or pending one.
    IF v_row.state NOT IN ('sent', 'unconfirmed') OR v_row.result_code IS NULL
       OR v_row.result_code NOT IN ('accepted', 'smtp_accepted') THEN
      RETURN QUERY SELECT false, 'already_retried'::text;
      RETURN;
    END IF;
    v_next := 2;
  ELSE
    RETURN QUERY SELECT false, 'already_retried'::text;
    RETURN;
  END IF;
  UPDATE outbox.notice_selftest s
  SET state = 'retry_pending', retry_count = v_next, retry_actor = p_actor,
      retry_verified_by = pg_catalog.btrim(p_verified_by), retry_allowed_at = pg_catalog.now(),
      retry_from_code = v_row.result_code
  WHERE s.singleton AND s.state = v_row.state AND s.retry_count = v_row.retry_count;
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'notice_selftest_retry_allowed', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('from_code', v_row.result_code));
  RETURN QUERY SELECT true, 'retry_allowed'::text;
END
$$;

-- 5. begin consumes an allowed retry (retry_count 1 or 2) exactly once ------------------------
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
    -- An allowed retry: retry_pending moves to sending once; retry_count is left as it is, so
    -- after finish the row is never retry_pending again unless the allow function reopens it.
    UPDATE outbox.notice_selftest s
    SET state = 'sending', claimed_by = p_actor, claimed_at = pg_catalog.now(), finished_at = NULL, result_code = NULL
    WHERE s.singleton AND s.state = 'retry_pending' AND s.retry_count IN (1, 2);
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
