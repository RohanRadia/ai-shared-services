-- Round 106 follow-up: single-use cloud live-test hook after the 055 hook
-- ended render_failed (worker GCS fetch denied by egress allow-list). Forward-only;
-- 055 and earlier are not edited.
--
-- Authority: the owner t331u/t332u/t330u (2 Dec 2026): deploy the attachments path to
-- the cloud and prove it with exactly ONE live send; subject
-- 'Cloud test: inline photo and PDF, please ignore'. The function does not pin
-- verified_by; the reviewed plan passes the owner's words.
--
-- Live shape this is built for (055 hook outcome, 2 Dec 2026 13:35 Europe/London):
--   slot 1: consumed (WhatsApp). Read only; never locked for update or written.
--   slot 2: consumed and sent. Read only; never locked or written.
--   slot 3: consumed, 055's class F email_new item failed (result_code render_failed,
--     sent_at null). This function retires that row and inserts a fresh slot 3.
--   email control: enabled (t422u_email_test3; consecutive_errors may be 1).
--   WhatsApp: disabled. No queued post-send notice.
--   055 has a run row; 055 cannot be re-armed (retry_exhausted / retry_not_eligible).
--
-- Eligibility also accepts a consumed+sent slot 3 item, so a clean retry after a
-- successful send is possible in tests. already_done / retry_exhausted are keyed
-- off outbox.ms08c_cloud_test_runs (not the 055 run table).
--
-- Early exits, in order (ok=false writes nothing; a RAISE writes nothing):
--   window_not_enforced, allowlist_empty, slots_missing          ok=false
--   already_done (a run row exists and its draft is still unconsumed, approved
--     owner_card with >= 60 minutes of TTL, and email is on)       ok=true
--   retry_exhausted (a run row exists otherwise)                   RAISE
--   notice_queued, cap_reached                                     ok=false
--   retry_not_eligible, verified_by_required, not_permitted, ...   RAISE
--
-- Advisory locks: 048, 049, 052, 053, 054, 055, then 056 (outbox.ms08c_cloud_test).
-- Never touches slot 1, slot 2, or the WhatsApp control row. Enables EMAIL only
-- if it is off. Does not change limits.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- Widen approvals_auth_method_check / evidence_combo_check with ms08c_cloud_test
-- (055 already added ms08c_test; those values stay).
ALTER TABLE outbox.approvals DROP CONSTRAINT approvals_auth_method_check;
ALTER TABLE outbox.approvals DROP CONSTRAINT approvals_evidence_combo_check;
ALTER TABLE outbox.approvals
  ADD CONSTRAINT approvals_auth_method_check
    CHECK (auth_method IN ('webauthn', 'card_tap', 't422u_preapprove', 'ms08c_test', 'ms08c_cloud_test')),
  ADD CONSTRAINT approvals_evidence_combo_check
    CHECK (
      (evidence_type = 'P' AND auth_method = 'webauthn' AND approval_channel = 'grok_app_link'
       AND credential_ref IS NOT NULL AND hold_until IS NULL)
      OR (evidence_type = 'R' AND auth_method = 'card_tap' AND approval_channel = 'grok_app_link'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 't422u_preapprove' AND approval_channel = 'migrate_hook'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 'ms08c_test' AND approval_channel = 'migrate_hook'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 'ms08c_cloud_test' AND approval_channel = 'migrate_hook'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
    );

CREATE TABLE outbox.ms08c_cloud_test_runs (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  run_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER ms08c_cloud_test_runs_no_update BEFORE UPDATE OR DELETE ON outbox.ms08c_cloud_test_runs
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER ms08c_cloud_test_runs_no_truncate BEFORE TRUNCATE ON outbox.ms08c_cloud_test_runs
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- ok=true reasons: preapproved (slot 3 retired + fresh class F draft pre-approved now),
-- already_done (nothing changes).
-- ok=false reasons (nothing written): window_not_enforced, allowlist_empty, slots_missing,
-- notice_queued, cap_reached.
-- Raises (nothing written): not_permitted, verified_by_required, invalid_actor,
-- invalid_request, policy_blocked, retry_exhausted, retry_not_eligible, anchor_missing,
-- chain_verify_failure, test_slot_missing, hash_mismatch.
CREATE FUNCTION outbox.outbox_ms08c_cloud_test(p_actor text, p_verified_by text, p_parts jsonb)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_from    constant text := 'owner@example.com';
  v_to      constant text := 'owner-alerts@example.com';
  v_subject constant text := 'Cloud test: inline photo and PDF, please ignore';
  v_creator constant text := 'ms08c_cloud_test';
  v_reason  constant text := 'ms08c_cloud_test';
  v_ttl     constant interval := interval '120 minutes';
  v_fresh   constant interval := interval '60 minutes';
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
  v_n integer;
  v_appr bigint;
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
  v_body text;
  v_old3 outbox.test_window_slots%ROWTYPE;
  v_item outbox.items%ROWTYPE;
  v_slotrow outbox.test_window_slots%ROWTYPE;
  v_enabled boolean;
  v_el jsonb;
  v_inline jsonb;
  v_pdf jsonb;
  v_parts jsonb;
  v_cid text;
  v_att_count integer;
  v_att_bytes bigint;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF session_user NOT IN ('context_migrator', 'context_owner') THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;

  -- Validate p_parts: JSON array of exactly 2 parts — one inline image/jpeg and one attachment
  -- application/pdf — with no client-supplied CID.
  IF p_parts IS NULL OR pg_catalog.jsonb_typeof(p_parts) <> 'array' OR pg_catalog.jsonb_array_length(p_parts) <> 2 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  FOR v_el IN SELECT e FROM pg_catalog.jsonb_array_elements(p_parts) AS t(e) LOOP
    IF pg_catalog.jsonb_typeof(v_el) <> 'object' OR COALESCE(v_el ->> 'cid', '') <> '' THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    IF v_el ->> 'disposition' = 'inline' AND v_el ->> 'mime' = 'image/jpeg' AND v_inline IS NULL THEN
      v_inline := v_el;
    ELSIF v_el ->> 'disposition' = 'attachment' AND v_el ->> 'mime' = 'application/pdf' AND v_pdf IS NULL THEN
      v_pdf := v_el;
    ELSE
      RAISE EXCEPTION 'policy_blocked';
    END IF;
  END LOOP;
  IF v_inline IS NULL OR v_pdf IS NULL THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;

  -- Server-generated random CID for the inline JPEG bound to the sender domain.
  v_cid := pg_catalog.left(pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(
    pg_catalog.gen_random_uuid()::text || pg_catalog.clock_timestamp()::text, 'UTF8')), 'hex'), 32) || '@example.com';
  v_inline := (v_inline - 'cid') || pg_catalog.jsonb_build_object('cid', v_cid);
  v_pdf := v_pdf - 'cid';
  v_parts := pg_catalog.jsonb_build_array(v_inline, v_pdf);
  SELECT a.part_count, a.total_bytes INTO v_att_count, v_att_bytes
  FROM outbox._validate_attachments(v_parts) a;

  -- Serialize with 048, 049, 052, 053, 054 (in order), then with a concurrent 055 run.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_preapprove', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_rearm', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_retry', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_retry2', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_test3', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.ms08c_test', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.ms08c_cloud_test', 0));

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

  -- Lock slot 3 only. Slots 1 and 2 are never locked or touched.
  SELECT t.* INTO v_old3 FROM outbox.test_window_slots t WHERE t.slot = 3 FOR UPDATE;

  IF EXISTS (SELECT 1 FROM outbox.ms08c_cloud_test_runs) THEN
    SELECT pg_catalog.count(*) INTO v_n
    FROM outbox.test_window_slots t
    JOIN outbox.items i ON i.id = t.draft_id
    WHERE t.slot = 3
      AND t.consumed_at IS NULL
      AND t.content_sha256 = i.content_sha256
      AND i.created_by = v_creator
      AND i.channel = 'email'
      AND i.risk_class = 'F'
      AND i.state = 'approved'
      AND i.approval_path = 'owner_card'
      AND i.approved_expires_at > pg_catalog.now() + v_fresh;
    IF v_n = 1 AND EXISTS (SELECT 1 FROM outbox.control c WHERE c.channel = 'email' AND c.enabled) THEN
      RETURN QUERY SELECT true, 'already_done'::text;
      RETURN;
    END IF;
    RAISE EXCEPTION 'retry_exhausted';
  END IF;

  IF EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued') THEN
    RETURN QUERY SELECT false, 'notice_queued'::text;
    RETURN;
  END IF;

  SELECT (SELECT pg_catalog.count(*) FROM outbox.approvals a
          WHERE a.evidence_type = 'R' AND a.consumed_at >= outbox._london_day_start())
       + (SELECT pg_catalog.count(*) FROM outbox.approvals a JOIN outbox.items i ON i.id = a.draft_id
          WHERE a.evidence_type = 'R' AND a.consumed_at IS NULL
            AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now())
    INTO v_n;
  IF v_n + 1 > outbox._limit('r_daily_cap')
     OR (SELECT pg_catalog.count(*) FROM outbox.items i2
         WHERE i2.channel = 'email' AND i2.risk_class = 'F'
           AND i2.claimed_at >= outbox._london_day_start()) >= 3 THEN
    RETURN QUERY SELECT false, 'cap_reached'::text;
    RETURN;
  END IF;

  IF NOT outbox._test_allowlisted('email', v_to) THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  -- Eligibility: slot 3 consumed, and its item either sent (sent_at set) or failed
  -- (the 055 live hook ended render_failed). Hash must still match the slot row.
  IF v_old3.consumed_at IS NULL OR v_old3.draft_id IS NULL OR v_old3.channel <> 'email' THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old3.draft_id FOR UPDATE;
  IF NOT FOUND OR v_item.channel <> 'email'
     OR v_item.content_sha256 IS DISTINCT FROM v_old3.content_sha256 THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  IF NOT (
       (v_item.state = 'sent' AND v_item.sent_at IS NOT NULL)
    OR (v_item.state = 'failed')
  ) THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;

  SELECT a.tip_id, a.tip_hash INTO v_tip_id, v_tip_hash FROM send_audit.tip_anchor a WHERE a.singleton;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
  SELECT v.ok INTO v_ok FROM send_audit.audit_verify(v_tip_id, v_tip_hash) v;
  IF NOT v_ok THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;

  -- Retire consumed slot 3 (sent or failed) and replace it with a fresh slot 3 (never a 4th slot).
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

  INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
  VALUES ('slots', pg_catalog.btrim(p_verified_by), p_actor, 'function') RETURNING id INTO v_appr;
  INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value,
                                        email_mode, body, thread_of)
  VALUES (3, v_appr, 'email', 'email_new', 'email', v_to, 'new', NULL, NULL);

  v_body := 'First test paragraph from the owner''s assistant.' || E'\n\n'
            || '{{inline:' || (v_inline ->> 'filename') || '}}' || E'\n\n'
            || 'Second test paragraph: please ignore this test email.';
  v_target := pg_catalog.jsonb_build_object(
    'mode', 'new', 'from', v_from, 'to', pg_catalog.jsonb_build_array(v_to), 'cc', '[]'::jsonb);
  v_payload := pg_catalog.jsonb_build_object(
    'subject', v_subject, 'body_text', v_body, 'attachments', v_parts);
  v_hash := outbox.content_digest(v_target, v_payload, NULL);

  v_exp := pg_catalog.now() + pg_catalog.make_interval(hours => outbox._limit('draft_ttl_hours'));
  v_aexp := pg_catalog.now() + v_ttl;
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));

  INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target,
                            ref_document_id, payload, content_sha256, expires_at)
  VALUES ('email', 'email_new', v_creator,
          'ms08c-cloud-test-slot-3-' || pg_catalog.gen_random_uuid()::text,
          'F', v_target, NULL, v_payload, v_hash, v_exp)
  RETURNING outbox.items.id INTO v_id;

  SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = 3;
  IF v_slotrow.draft_id IS DISTINCT FROM v_id OR v_slotrow.content_sha256 IS DISTINCT FROM v_hash THEN
    RAISE EXCEPTION 'test_slot_missing';
  END IF;

  PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'created', NULL, 'draft',
                                  'email', 'F', v_hash,
                                  pg_catalog.jsonb_build_object('kind', 'email_new', 'via', 'migrate_hook',
                                                                'reason', v_reason, 'slot', 3,
                                                                'attachments', v_att_count,
                                                                'attachment_bytes', v_att_bytes));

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
  VALUES (v_req, v_id, v_hash, v_hash, v_nonce, NULL, 'R', 'ms08c_cloud_test', 'migrate_hook', 0, v_hold);
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 'ms08c_cloud_test', approval_path = 'owner_card',
      approved_at = pg_catalog.clock_timestamp(), approved_expires_at = v_aexp
  WHERE i.id = v_id AND i.state = 'draft';
  IF NOT FOUND THEN
    RAISE EXCEPTION 'hash_mismatch';
  END IF;
  PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'approved', 'draft', 'approved',
                                  'email', 'F', v_hash,
                                  pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R',
                                                                'method', 'ms08c_cloud_test',
                                                                'approval_channel', 'migrate_hook',
                                                                'via', 'migrate_hook',
                                                                'reason', v_reason,
                                                                'req', v_req::text,
                                                                'hold', outbox._limit('r_hold_seconds'),
                                                                'ttl_minutes', 120,
                                                                'slot', 3));

  -- Enable EMAIL only (never read or touch the whatsapp control row).
  SELECT c.enabled INTO v_enabled FROM outbox.control c WHERE c.channel = 'email' FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no_row';
  END IF;
  IF NOT v_enabled THEN
    UPDATE outbox.control c
    SET enabled = true, reason = v_reason, changed_by = p_actor, changed_at = pg_catalog.now(),
        consecutive_errors = 0, tripped_code = NULL
    WHERE c.channel = 'email' AND NOT c.enabled;
    INSERT INTO outbox.channel_enable_opens (channel, actor, verified_by, reason)
    VALUES ('email', p_actor, pg_catalog.btrim(p_verified_by), v_reason);
    PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'kill_switch', NULL, NULL, 'email', NULL, NULL,
                                    pg_catalog.jsonb_build_object('enabled', true, 'reason', v_reason,
                                                                  'via', 'migrate_hook'));
  END IF;

  INSERT INTO outbox.ms08c_cloud_test_runs (actor, verified_by, reason)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), v_reason);

  RETURN QUERY SELECT true, 'preapproved'::text;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_ms08c_cloud_test(text, text, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_ms08c_cloud_test(text, text, jsonb) TO context_migrator, context_owner;

RESET ROLE;
