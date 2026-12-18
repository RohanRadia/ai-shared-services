-- Round 80 (t242u/t243u/t244u): exactly ONE more privileged retry of the notice self-test, now
-- that the notice goes to the allowlisted Gmail address. Forward-only; 041 to 044 are not edited.
--
-- Why: the round-75/76 retry (8f98l) was accepted by Apple's submission server (SMTP 250 at the
-- end of DATA) and recorded unconfirmed / smtp_accepted with retry_count = 2, but it never
-- arrived: the iCloud mailbox dropped it silently (no bounce). APPROVAL_NOTICE_TO is now the
-- Gmail address (internal/noticeto; From and the SMTP login stay iCloud). 043 treats
-- retry_count = 2 as always already_retried, so this file lets the same privileged function
-- reopen the live row exactly once more, and never again.
--
-- NOTHING in this file opens the R gate, opens the class A gate, enables a channel, queues a
-- notice, creates a draft or a claim, sends mail, rewrites the existing row, or grants
-- anything. Applying it does not reopen the row: only an explicit call of
-- outbox_notice_selftest_allow_one_retry does, and the migrate job makes that call only when
-- NOTICE_SELFTEST_ALLOW_RETRY is exactly "true" with a valid
-- NOTICE_SELFTEST_ALLOW_RETRY_VERIFIED_BY (cmd/context/selftest_retry.go, off by default).
--
-- What this changes
--   1. outbox.notice_selftest: retry_count IN (0, 1, 2, 3); a retry with retry_count 3 is
--      recorded in full like 1 and 2. States and retry_from_code values are unchanged (043).
--   2. outbox_notice_selftest_allow_one_retry (replaced, same name, same two arguments, same
--      EXECUTE grants: context_migrator and context_owner only). Path 1 (042) and path 2 (043)
--      are unchanged. Path 3 is new: state sent|unconfirmed + retry_count 2 + result_code
--      accepted|smtp_accepted -> retry_pending, retry_count 3. retry_count 3 is always
--      already_retried, so the function can never reopen the row a fourth time.
--   3. outbox_notice_selftest_begin (replaced, same signature, owner and grants): also
--      consumes retry_pending with retry_count 3 (retry_count stays 3).
--
-- NEW GRANTS: none. CREATE OR REPLACE keeps each function's owner and ACL; context_ops keeps
-- EXECUTE on begin and finish only and never gets the allow function.

SET LOCAL ROLE context_outbox_owner;

-- 1. Ledger constraints ------------------------------------------------------------------------
ALTER TABLE outbox.notice_selftest DROP CONSTRAINT notice_selftest_retry_count_check;
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_retry_count_check
  CHECK (retry_count IN (0, 1, 2, 3));

ALTER TABLE outbox.notice_selftest DROP CONSTRAINT notice_selftest_retry_recorded;
ALTER TABLE outbox.notice_selftest ADD CONSTRAINT notice_selftest_retry_recorded
  CHECK ((retry_count = 0 AND retry_actor IS NULL AND retry_verified_by IS NULL AND retry_allowed_at IS NULL
          AND retry_from_code IS NULL AND state <> 'retry_pending')
      OR (retry_count IN (1, 2, 3) AND retry_actor IS NOT NULL AND retry_verified_by IS NOT NULL AND retry_allowed_at IS NOT NULL
          AND retry_from_code IS NOT NULL));

-- 2. The retry function: 042's and 043's paths unchanged, plus exactly one more -----------------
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
  ELSIF v_row.retry_count = 2 THEN
    -- Path 3 (045, Round 80): the second retry was accepted by SMTP (250) and silently dropped
    -- by the iCloud mailbox (8f98l). Same rule as path 2: only a finished accepted row.
    IF v_row.state NOT IN ('sent', 'unconfirmed') OR v_row.result_code IS NULL
       OR v_row.result_code NOT IN ('accepted', 'smtp_accepted') THEN
      RETURN QUERY SELECT false, 'already_retried'::text;
      RETURN;
    END IF;
    v_next := 3;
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

-- 3. begin consumes an allowed retry (retry_count 1, 2 or 3) exactly once -----------------------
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
    WHERE s.singleton AND s.state = 'retry_pending' AND s.retry_count IN (1, 2, 3);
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
