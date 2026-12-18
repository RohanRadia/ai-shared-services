-- Round 105 (t422u): a migrator-only, flag-gated, SINGLE-USE hook that arms ONE more test email
-- (live proof of the Round 104 send-time Sent copy). Forward-only; 053 and earlier are not
-- edited. No guard, trigger, CHECK, limit or grant of an earlier migration is changed.
--
-- Authority: the owner t303u (2 Dec 2026 09:31 Europe/London): "Test it" = ONE new live test email,
-- plain text, From owner@example.com, To owner-alerts@example.com only, subject and body
-- "Test from the owner's assistant, please ignore". The function does not pin verified_by; the
-- reviewed plan passes the owner's words.
--
-- Live shape this is built for (R103 outcome, 2 Dec 2026):
--   slot 1: consumed, item sent (WhatsApp). Read only; never locked for update or written.
--   slot 2: consumed, 053's email_new item sent (sent_at set, raw_mime stored).
--   slot 3: consumed, 053's email_reply item sent (threaded on slot 2).
--   email control: disabled (t422u_email_retry_done). No queued post-send notice.
--   053 has a run row.
--
-- Slots are consume-once and there are at most three rows (CHECK slot BETWEEN 1 AND 3, never a
-- fourth). All three are spent. Slot 3 is the only row nothing references (slot 3 threads on
-- slot 2, not the reverse), so in one transaction the function:
--   - archives the consumed slot 3 row into outbox.test_window_slot_retired (052's archive and
--     its guard as widened by 053: a consumed slot 2/3 row copied exactly), and deletes it
--     (053's slot guard already allows the DELETE of a consumed slot 2/3 row with a retired copy
--     written in the same transaction; nothing is widened here);
--   - inserts a fresh, unbound slot 3 as email_new (mode new, thread_of NULL, the same
--     allowlisted recipient) under a new test_window_approvals row (purpose slots, verified_by
--     from the caller, origin function); slot 3 keeps its number, the CHECK is unchanged;
--   - inserts and pre-approves ONE hash-bound email_new draft exactly as 053 does for its slot 2
--     (same From, To, subject and body; a new write-ahead Message-ID; R evidence,
--     t422u_preapprove / migrate_hook, 120 s hold, 120-minute approved TTL, approved_at from the
--     wall clock). The 046 AFTER INSERT bind trigger takes the first unbound email_new slot:
--     slot 2 is bound and consumed, so only the fresh slot 3 can be taken; the function checks
--     it;
--   - enables the EMAIL control row only. The whatsapp row is never read or written.
--   - records one immutable outbox.t422u_email_test3_runs row.
--
-- Early exits, in order (ok=false writes nothing; a RAISE writes nothing):
--   window_not_enforced, allowlist_empty, slots_missing          ok=false
--   already_done (a run row exists and its draft is still unconsumed, approved owner_card with
--     >= 60 minutes of TTL, and email is on)                       ok=true, no writes
--   retry_exhausted (a run row exists otherwise)                   RAISE
--   notice_queued (any outbox.send_notices row is queued)          ok=false, no writes
--   cap_reached (the R approvals consumed this Europe/London day, plus every unconsumed R
--     approval of a still-claimable approved item, plus this one, would exceed r_daily_cap:
--     the same count outbox_claim uses, so email is never enabled for a send the cap would
--     refuse)                                                      ok=false, no writes
--   retry_not_eligible (not exactly the live shape above)          RAISE
--   anchor_missing / chain_verify_failure                          RAISE
--
-- r_daily_cap (5) and outbox.limits are read, never changed. The hook does not send, does not
-- wait, never touches slot 1 or slot 2, a notice, WhatsApp or a reaction, never inserts a fourth
-- slot, and does not replay 048, 049, 052 or 053 (049 raises slot_claimed, 052 and 053 raise
-- retry_exhausted on this shape).
--
-- NEW GRANTS (every one in this file; a function in schema outbox, no table privilege).
-- No EXECUTE is added on outbox_cancel, outbox_create_draft, outbox_approve_card_tap or
-- outbox_control_enable. outbox.t422u_email_test3_runs is granted to nobody.
--   context_migrator : EXECUTE outbox_t422u_email_test3
--   context_owner    : EXECUTE outbox_t422u_email_test3

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Record of the one successful run (immutable) ----------------------------------------------------
CREATE TABLE outbox.t422u_email_test3_runs (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  draft_id    uuid NOT NULL UNIQUE,
  run_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER t422u_email_test3_runs_no_update BEFORE UPDATE OR DELETE ON outbox.t422u_email_test3_runs
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER t422u_email_test3_runs_no_truncate BEFORE TRUNCATE ON outbox.t422u_email_test3_runs
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- 2. The hook ------------------------------------------------------------------------------------------
-- ok=true reasons: armed3 (rows were written now), already_done (nothing changes).
-- ok=false reasons (nothing is written): window_not_enforced, allowlist_empty, slots_missing,
-- notice_queued, cap_reached.
-- Raises (nothing is written): not_permitted, verified_by_required, invalid_actor,
-- retry_exhausted, retry_not_eligible, anchor_missing, chain_verify_failure, test_slot_missing,
-- hash_mismatch, no_row.
CREATE FUNCTION outbox.outbox_t422u_email_test3(p_actor text, p_verified_by text)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  -- Same text, From and To as 049 slots 2 and 3 (internal/outboxfit compares them).
  v_body    constant text := 'Test from the owner''s assistant, please ignore';
  v_from    constant text := 'owner@example.com';
  v_to      constant text := 'owner-alerts@example.com';
  v_creator constant text := 't422u_email_test3';
  v_reason  constant text := 't422u_email_test3';
  v_prev    constant text := 't422u_email_retry2';
  v_ttl     constant interval := interval '120 minutes';
  v_fresh   constant interval := interval '60 minutes';
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
  v_n integer;
  v_appr bigint;
  v_mid text;
  v_id uuid;
  v_hash text;
  v_exp timestamptz;
  v_aexp timestamptz;
  v_hold timestamptz;
  v_req uuid;
  v_nonce text;
  v_link text;
  v_target jsonb;
  v_payload jsonb;
  v_kind text;
  v_slot smallint;
  v_s1 outbox.test_window_slots%ROWTYPE;
  v_old2 outbox.test_window_slots%ROWTYPE;
  v_old3 outbox.test_window_slots%ROWTYPE;
  v_old outbox.test_window_slots%ROWTYPE;
  v_item outbox.items%ROWTYPE;
  v_slotrow outbox.test_window_slots%ROWTYPE;
  v_enabled boolean;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF session_user NOT IN ('context_migrator', 'context_owner') THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;

  -- Serialize with 048, 049, 052 and 053 (their locks first, same order), then with a concurrent run.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_preapprove', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_rearm', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_retry', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_retry2', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_test3', 0));

  IF NOT outbox._test_window_enforced() THEN
    RETURN QUERY SELECT false, 'window_not_enforced'::text;
    RETURN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM outbox.test_allowlist) THEN
    RETURN QUERY SELECT false, 'allowlist_empty'::text;
    RETURN;
  END IF;
  SELECT pg_catalog.count(*) INTO v_n FROM outbox.test_window_slots t WHERE t.slot IN (1, 2, 3);
  IF v_n <> 3 THEN
    RETURN QUERY SELECT false, 'slots_missing'::text;
    RETURN;
  END IF;

  -- Lock slot 3 only (the one row this may replace). Slots 1 and 2 are read, never locked for
  -- update or written.
  PERFORM 1 FROM outbox.test_window_slots t WHERE t.slot = 3 FOR UPDATE;
  SELECT t.* INTO v_s1 FROM outbox.test_window_slots t WHERE t.slot = 1;
  SELECT t.* INTO v_old2 FROM outbox.test_window_slots t WHERE t.slot = 2;
  SELECT t.* INTO v_old3 FROM outbox.test_window_slots t WHERE t.slot = 3;

  IF EXISTS (SELECT 1 FROM outbox.t422u_email_test3_runs) THEN
    -- already_done: this function's draft is still bound to slot 3, unconsumed, approved, with
    -- enough TTL, and email is on. Nothing changes.
    SELECT pg_catalog.count(*) INTO v_n
    FROM outbox.t422u_email_test3_runs r
    JOIN outbox.test_window_slots t ON t.slot = 3 AND t.draft_id = r.draft_id
    JOIN outbox.items i ON i.id = t.draft_id
    WHERE t.consumed_at IS NULL
      AND t.content_sha256 = i.content_sha256
      AND i.created_by = v_creator
      AND i.channel = 'email'
      AND i.state = 'approved'
      AND i.approval_path = 'owner_card'
      AND i.approved_expires_at > pg_catalog.now() + v_fresh;
    IF v_n = 1 AND EXISTS (SELECT 1 FROM outbox.control c WHERE c.channel = 'email' AND c.enabled) THEN
      RETURN QUERY SELECT true, 'already_done'::text;
      RETURN;
    END IF;
    -- Single use. Another test email needs a new migration.
    RAISE EXCEPTION 'retry_exhausted';
  END IF;

  -- Never open the window while a post-send notice is queued (outbox_claim would refuse every
  -- R row with notice_unsent). Nothing is written and no run is recorded.
  IF EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued') THEN
    RETURN QUERY SELECT false, 'notice_queued'::text;
    RETURN;
  END IF;

  -- The R daily cap, counted as outbox_claim counts it (R approvals consumed since the start of
  -- this Europe/London day), plus every unconsumed R approval whose item could still be claimed,
  -- plus this one. Over the cap: nothing is written, email stays off. The cap is not changed.
  SELECT (SELECT pg_catalog.count(*) FROM outbox.approvals a
          WHERE a.evidence_type = 'R' AND a.consumed_at >= outbox._london_day_start())
       + (SELECT pg_catalog.count(*) FROM outbox.approvals a JOIN outbox.items i ON i.id = a.draft_id
          WHERE a.evidence_type = 'R' AND a.consumed_at IS NULL
            AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now())
    INTO v_n;
  IF v_n + 1 > outbox._limit('r_daily_cap') THEN
    RETURN QUERY SELECT false, 'cap_reached'::text;
    RETURN;
  END IF;

  -- Eligibility: exactly the live R103 shape, else nothing is written.
  IF NOT EXISTS (SELECT 1 FROM outbox.t422u_email_retry2_runs) THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  -- Slot 1: consumed, its item sent, the binding hash unchanged.
  IF v_s1.consumed_at IS NULL OR v_s1.draft_id IS NULL
     OR NOT EXISTS (SELECT 1 FROM outbox.items i
                    WHERE i.id = v_s1.draft_id AND i.state = 'sent' AND i.content_sha256 = v_s1.content_sha256) THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  IF NOT outbox._test_allowlisted('email', v_to) THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  -- Email must be off: the hook never enables on top of an enabled channel.
  SELECT c.enabled INTO v_enabled FROM outbox.control c WHERE c.channel = 'email' FOR UPDATE;
  IF NOT FOUND OR v_enabled THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  -- Nothing else is waiting or in flight on email.
  IF EXISTS (SELECT 1 FROM outbox.items i
             WHERE i.channel = 'email' AND i.kind <> 'approval_preview' AND i.state IN ('approved', 'sending')) THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  -- Slots 2 and 3: 053's two drafts, both consumed by a claim and sent, hash unchanged, to
  -- exactly the allowlisted address, no Cc or Bcc.
  FOREACH v_slot IN ARRAY ARRAY[2, 3]::smallint[] LOOP
    v_old := CASE WHEN v_slot = 2 THEN v_old2 ELSE v_old3 END;
    v_kind := CASE WHEN v_slot = 2 THEN 'email_new' ELSE 'email_reply' END;
    IF v_old.draft_id IS NULL OR v_old.consumed_at IS NULL
       OR v_old.channel <> 'email' OR v_old.kind <> v_kind
       OR v_old.recipient_kind <> 'email' OR v_old.recipient_value <> v_to
       OR v_old.email_mode IS DISTINCT FROM (CASE WHEN v_slot = 2 THEN 'new' ELSE 'reply' END)
       OR v_old.thread_of IS DISTINCT FROM (CASE WHEN v_slot = 2 THEN NULL ELSE 2 END)::smallint THEN
      RAISE EXCEPTION 'retry_not_eligible';
    END IF;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old.draft_id;
    IF NOT FOUND
       OR v_item.channel <> 'email' OR v_item.kind <> v_kind OR v_item.created_by <> v_prev
       OR v_item.state <> 'sent' OR v_item.sent_at IS NULL
       OR v_item.content_sha256 IS DISTINCT FROM v_old.content_sha256
       OR v_item.target -> 'to' IS DISTINCT FROM pg_catalog.jsonb_build_array(v_to)
       OR COALESCE(v_item.target -> 'cc', '[]'::jsonb) <> '[]'::jsonb
       OR v_item.target ? 'bcc'
       OR NOT EXISTS (SELECT 1 FROM send_audit.events ev
                      WHERE ev.draft_id = v_item.id AND ev.event = 'claimed'
                        AND ev.from_state = 'approved' AND ev.to_state = 'sending') THEN
      RAISE EXCEPTION 'retry_not_eligible';
    END IF;
  END LOOP;

  SELECT a.tip_id, a.tip_hash INTO v_tip_id, v_tip_hash FROM send_audit.tip_anchor a WHERE a.singleton;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
  SELECT v.ok INTO v_ok FROM send_audit.audit_verify(v_tip_id, v_tip_hash) v;
  IF NOT v_ok THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;

  -- Archive the consumed slot 3 row (its item state as it is now: sent), then remove it.
  SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old3.draft_id;
  INSERT INTO outbox.test_window_slot_retired (slot, approval_id, channel, kind, recipient_kind, recipient_value,
                                               email_mode, body, thread_of, draft_id, content_sha256, bound_at,
                                               consumed_at, old_item_state, old_result_code, actor, reason)
  VALUES (v_old3.slot, v_old3.approval_id, v_old3.channel, v_old3.kind, v_old3.recipient_kind, v_old3.recipient_value,
          v_old3.email_mode, v_old3.body, v_old3.thread_of, v_old3.draft_id, v_old3.content_sha256, v_old3.bound_at,
          v_old3.consumed_at, v_item.state, v_item.result_code, p_actor, v_reason);
  DELETE FROM outbox.test_window_slots t WHERE t.slot = 3 AND t.draft_id = v_old3.draft_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'test_slot_missing';
  END IF;

  -- A fresh slot 3: email_new, mode new, no thread, the same allowlisted recipient, under a new
  -- approval row (verified_by).
  INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
  VALUES ('slots', pg_catalog.btrim(p_verified_by), p_actor, 'function') RETURNING id INTO v_appr;
  INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value,
                                        email_mode, body, thread_of)
  VALUES (3, v_appr, 'email', 'email_new', 'email', v_to, 'new', NULL, NULL);

  -- One fresh hash-bound email_new draft, pre-approved exactly as 053 does for its slot 2.
  v_mid := '<' || pg_catalog.gen_random_uuid()::text || '@example.com>';
  v_exp := pg_catalog.now() + pg_catalog.make_interval(hours => outbox._limit('draft_ttl_hours'));
  v_aexp := pg_catalog.now() + v_ttl;
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));
  v_kind := 'email_new';
  v_target := pg_catalog.jsonb_build_object(
    'mode', 'new', 'from', v_from, 'to', pg_catalog.jsonb_build_array(v_to), 'cc', '[]'::jsonb);
  v_payload := pg_catalog.jsonb_build_object('subject', v_body, 'body_text', v_body);
  v_hash := outbox.content_digest(v_target, v_payload, NULL);

  INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target,
                            ref_document_id, payload, content_sha256, expires_at, provider_id)
  VALUES ('email', v_kind, v_creator,
          't422u-email-test3-slot-3-' || pg_catalog.gen_random_uuid()::text,
          'A', v_target, NULL, v_payload, v_hash, v_exp, v_mid)
  RETURNING outbox.items.id INTO v_id;
  -- The AFTER INSERT bind trigger must have taken the fresh slot 3 (slot 2 is consumed and bound,
  -- so it can never be chosen), and slot 2 must be exactly as it was.
  SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = 3;
  IF v_slotrow.draft_id IS DISTINCT FROM v_id OR v_slotrow.content_sha256 IS DISTINCT FROM v_hash
     OR v_slotrow.consumed_at IS NOT NULL
     OR NOT EXISTS (SELECT 1 FROM outbox.test_window_slots t
                    WHERE t.slot = 2 AND t.draft_id = v_old2.draft_id AND t.consumed_at = v_old2.consumed_at
                      AND t.content_sha256 = v_old2.content_sha256 AND t.bound_at = v_old2.bound_at) THEN
    RAISE EXCEPTION 'test_slot_missing';
  END IF;
  PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'created', NULL, 'draft',
                                  'email', 'A', v_hash,
                                  pg_catalog.jsonb_build_object('kind', v_kind, 'via', 'migrate_hook',
                                                                'reason', v_reason, 'slot', 3));

  v_nonce := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.gen_random_uuid()::text || pg_catalog.clock_timestamp()::text, 'UTF8')), 'hex');
  v_link := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.gen_random_uuid()::text || pg_catalog.clock_timestamp()::text, 'UTF8')), 'hex');
  INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash,
                                        method, requested_by, expires_at, state, decided_at)
  VALUES (v_id, v_hash, v_hash, v_nonce, v_link, 'R', v_creator,
          pg_catalog.now() + interval '15 minutes', 'approved', pg_catalog.now())
  RETURNING outbox.approval_requests.id INTO v_req;
  INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash,
                                credential_ref, evidence_type, auth_method, approval_channel,
                                sign_count, hold_until)
  VALUES (v_req, v_id, v_hash, v_hash, v_nonce, NULL, 'R', 't422u_preapprove', 'migrate_hook', 0, v_hold);
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 't422u_preapprove', approval_path = 'owner_card',
      approved_at = pg_catalog.clock_timestamp(), approved_expires_at = v_aexp
  WHERE i.id = v_id AND i.state = 'draft';
  IF NOT FOUND THEN
    RAISE EXCEPTION 'hash_mismatch';
  END IF;
  PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'approved', 'draft', 'approved',
                                  'email', 'A', v_hash,
                                  pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R',
                                                                'method', 't422u_preapprove',
                                                                'approval_channel', 'migrate_hook',
                                                                'via', 'migrate_hook',
                                                                'reason', v_reason,
                                                                'req', v_req::text,
                                                                'hold', outbox._limit('r_hold_seconds'),
                                                                'ttl_minutes', 120,
                                                                'slot', 3));

  -- Enable EMAIL only (it was checked disabled and locked above). The whatsapp row is not read.
  UPDATE outbox.control c
  SET enabled = true, reason = v_reason, changed_by = p_actor, changed_at = pg_catalog.now(),
      consecutive_errors = 0, tripped_code = NULL
  WHERE c.channel = 'email' AND NOT c.enabled;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no_row';
  END IF;
  INSERT INTO outbox.channel_enable_opens (channel, actor, verified_by, reason)
  VALUES ('email', p_actor, pg_catalog.btrim(p_verified_by), v_reason);
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'kill_switch', NULL, NULL, 'email', NULL, NULL,
                                  pg_catalog.jsonb_build_object('enabled', true, 'reason', v_reason,
                                                                'via', 'migrate_hook'));

  INSERT INTO outbox.t422u_email_test3_runs (actor, verified_by, reason, draft_id)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), v_reason, v_id);

  RETURN QUERY SELECT true, 'armed3'::text;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_t422u_email_test3(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_email_test3(text, text) TO context_migrator, context_owner;

RESET ROLE;
