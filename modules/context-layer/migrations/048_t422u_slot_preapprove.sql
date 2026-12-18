-- Round 88 (t422u): a migrator-only, flag-gated pre-approval of the three hash-bound
-- test-window slots (migration 046) so they enter the normal 120 s hold, claim, post-send
-- notice and Sent APPEND without a card tap or a bot approver, and without context_owner
-- at runtime. Forward-only; 047 and earlier are not edited except where this file
-- CREATE OR REPLACE-s _test_slot_fits and outbox_claim (see §2 and §3).
--
-- Least-privilege design. The hook inserts exactly the three seeded drafts, binds them
-- to slots 1–3, and writes R-shaped approval rows so the existing claim/hold/notice/cap
-- path runs unchanged. It does not grant context_migrator EXECUTE on outbox_approve_card_tap,
-- outbox_create_draft, or outbox_control_enable. A new function
-- outbox_t422u_slot_preapprove is EXECUTE context_migrator and context_owner only.
--
-- Threading: one migrate, with a deterministic write-ahead Message-ID on slot 2 at insert
-- so slot 3 can bind in the same transaction (In-Reply-To / References contain that id).
-- _test_slot_fits no longer requires the parent slot to be consumed, only a non-null
-- provider_id. outbox_claim keeps a pre-assigned provider_id (COALESCE) so the
-- dispatcher's freshly generated id is ignored for that row. Write-ahead still happens
-- before any SMTP byte. The rejected alternative is a two-phase second migrate after
-- slot 2 is sent: that avoids changing claim, but needs a second flag-on job, a wait
-- for the send, and more operational surface, so it is not the automatic path.
--
-- Authority: Security Reviewer r83 (10:22 Europe/London, 1 Dec 2026) ruled these three hash-bound,
-- recipient-fixed, plain-text-shown sends may be pre-approved under t422u; everything
-- after them still needs a normal R card tap. Round 88 is the owner's instruction to send
-- them automatically through this reviewed hook. The hook does not send and does not
-- wait 120 s. Future drafts are unchanged.
--
-- Applying this file only adds the function, the record table, the widened approvals
-- CHECKs, and the two replaced functions. The three drafts are created only by an
-- explicit call of outbox_t422u_slot_preapprove, which the migrate job makes only when
-- T422U_SLOT_PREAPPROVE is exactly "true" with a valid T422U_SLOT_PREAPPROVE_VERIFIED_BY
-- (cmd/context/t422u_preapprove.go, off by default and unset in Terraform).
--
-- outbox_t422u_slot_preapprove(actor, verified_by): context_migrator (and context_owner)
-- only, session user checked. The function does not pin the only accepted verified_by;
-- the reviewed plan passes the t422u fixture "Engineering Lead chat t422u, 1 Dec 2026 10:21
-- Europe/London". verified_by is recorded in outbox.t422u_slot_preapprove_runs and is
-- never logged from the hook. Only while the test window is enforced, the allowlist is
-- not empty, and the three seeded slots exist. already_done (all three already bound to
-- matching approved-or-later drafts) is ok and changes nothing. The audit chain verifies
-- against the recorded tip first (anchor_missing / chain_verify_failure raise).
--
-- Fixed text (hash-bound):
--   WhatsApp (slot 1): body "Test from the owner's assistant, please ignore"
--     to 10000000000000@lid (handle_kind whatsapp_lid, is_group false).
--   Email new (slot 2): From owner@example.com, To owner-alerts@example.com, no Cc/Bcc,
--     subject and body_text the same sentence, mode new. A write-ahead Message-ID
--     <uuid@example.com> is stored on the item at insert.
--   Email reply (slot 3): same To/From, mode reply, subject "Re: Test from the owner's
--     assistant, please ignore", body_text the same sentence, In-Reply-To and References
--     set to slot 2's Message-ID.
--
-- Approval rows: approval_path owner_card (so _test_window_check and the hold apply),
-- evidence_type R (so the daily cap and the post-send notice apply), auth_method
-- t422u_preapprove, approval_channel migrate_hook, approved_by t422u_preapprove, audit
-- via=migrate_hook, reason t422u_test_window. This is not a card tap. hold_until is
-- now() + r_hold_seconds from outbox.limits, never a caller argument. Slots are not
-- consumed here; claim consumes them.
--
-- NEW GRANTS (every one in this file; a function in schema outbox, no table privilege):
--   context_migrator : EXECUTE outbox_t422u_slot_preapprove
--   context_owner    : EXECUTE outbox_t422u_slot_preapprove

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Record of each successful pre-approve (immutable) -------------------------------------------
CREATE TABLE outbox.t422u_slot_preapprove_runs (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  run_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER t422u_slot_preapprove_runs_no_update BEFORE UPDATE OR DELETE ON outbox.t422u_slot_preapprove_runs
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER t422u_slot_preapprove_runs_no_truncate BEFORE TRUNCATE ON outbox.t422u_slot_preapprove_runs
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- 2. Widen outbox.approvals so this path is honest (not a fake card_tap / grok_app_link) ---------
DO $drop$
DECLARE
  r record;
BEGIN
  FOR r IN
    SELECT c.conname
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    JOIN pg_namespace n ON n.oid = t.relnamespace
    WHERE n.nspname = 'outbox' AND t.relname = 'approvals' AND c.contype = 'c'
      AND (
        pg_get_constraintdef(c.oid) LIKE '%auth_method%'
        OR pg_get_constraintdef(c.oid) LIKE '%approval_channel%'
        OR pg_get_constraintdef(c.oid) LIKE '%evidence_type%'
      )
  LOOP
    EXECUTE format('ALTER TABLE outbox.approvals DROP CONSTRAINT %I', r.conname);
  END LOOP;
END
$drop$;

ALTER TABLE outbox.approvals
  ADD CONSTRAINT approvals_auth_method_check
    CHECK (auth_method IN ('webauthn', 'card_tap', 't422u_preapprove')),
  ADD CONSTRAINT approvals_approval_channel_check
    CHECK (approval_channel IN ('grok_app_link', 'migrate_hook')),
  ADD CONSTRAINT approvals_evidence_combo_check
    CHECK (
      (evidence_type = 'P' AND auth_method = 'webauthn' AND approval_channel = 'grok_app_link'
       AND credential_ref IS NOT NULL AND hold_until IS NULL)
      OR (evidence_type = 'R' AND auth_method = 'card_tap' AND approval_channel = 'grok_app_link'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 't422u_preapprove' AND approval_channel = 'migrate_hook'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
    );

-- 3. Threading: bind on a pre-assigned parent Message-ID; claim keeps it -------------------------
CREATE OR REPLACE FUNCTION outbox._test_slot_fits(s outbox.test_window_slots, i outbox.items) RETURNS boolean
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_parent text;
BEGIN
  IF i.channel <> s.channel OR i.kind <> s.kind OR NOT outbox._test_allowlist_target_ok(i.channel, i.kind, i.target) THEN
    RETURN false;
  END IF;
  IF s.channel = 'whatsapp' THEN
    RETURN i.target ->> 'chat_jid' = s.recipient_value AND i.target ->> 'handle_kind' = s.recipient_kind
       AND i.ref_document_id IS NULL AND i.payload = pg_catalog.jsonb_build_object('text', s.body);
  END IF;
  IF i.target ->> 'mode' IS DISTINCT FROM s.email_mode
     OR i.target -> 'to' <> pg_catalog.jsonb_build_array(s.recipient_value)
     OR COALESCE(i.target -> 'cc', '[]'::jsonb) <> '[]'::jsonb THEN
    RETURN false;
  END IF;
  IF s.thread_of IS NULL THEN
    RETURN true;
  END IF;
  -- The reply threads onto the parent's write-ahead Message-ID (set on the parent item,
  -- which may not yet be consumed): In-Reply-To is set and References names that id.
  -- Round 88: a pre-assigned write-ahead Message-ID is enough to bind the reply
  -- in the same transaction as the parent draft. consumed_at is still required
  -- before a second bind of the same slot (the slot guard) and is set at claim.
  SELECT p.provider_id INTO v_parent FROM outbox.test_window_slots ps JOIN outbox.items p ON p.id = ps.draft_id
  WHERE ps.slot = s.thread_of AND p.provider_id IS NOT NULL;
  RETURN v_parent IS NOT NULL AND COALESCE(i.payload ->> 'in_reply_to', '') <> ''
     AND pg_catalog.jsonb_typeof(i.payload -> 'references') = 'array' AND (i.payload -> 'references') ? v_parent;
END
$$;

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
  v_tcode text;
  v_slot smallint;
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
    -- 038: an R row is not claimable while any post-send notice is still queued.
    AND NOT (i.approval_path = 'owner_card' AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued'))
  ORDER BY i.approved_at, i.created_at
  LIMIT 1 FOR UPDATE SKIP LOCKED;
  IF NOT FOUND THEN
    -- 038: fail closed. If the only thing waiting is an R row held back by a queued notice, say so
    -- with a distinct code. Nothing is claimed, consumed or cancelled; the draft keeps waiting.
    IF EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued')
       AND EXISTS (SELECT 1 FROM outbox.items i
                   WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
                     AND i.kind <> 'approval_preview' AND i.approval_path = 'owner_card'
                     AND NOT EXISTS (SELECT 1 FROM outbox.approvals h WHERE h.draft_id = i.id AND h.hold_until > pg_catalog.now())) THEN
      RETURN QUERY SELECT 'notice_unsent', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text;
      RETURN;
    END IF;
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
  -- 046: the test window. Every recipient is an exact allowlist row, and the row is bound to an
  -- unconsumed slot with this content hash and an R approval. Stricter than, and in addition to,
  -- class A eligibility and everything below (approval, R gate, daily cap, caps, notice).
  v_tcode := outbox._test_window_check(v);
  IF v_tcode IS NOT NULL THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', v_tcode);
    RETURN QUERY SELECT v_tcode, 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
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
  SET state = 'sending', provider_id = COALESCE(i.provider_id, p_provider_id), claimed_at = pg_catalog.clock_timestamp(),
      lease_until = pg_catalog.clock_timestamp() + pg_catalog.make_interval(secs => p_lease_seconds),
      attempts = i.attempts + 1
  WHERE i.id = v.id;
  -- 046: the slot is consumed in the claim transaction (one send per slot, ever).
  IF outbox._test_window_enforced() THEN
    UPDATE outbox.test_window_slots t SET consumed_at = pg_catalog.now()
    WHERE t.draft_id = v.id AND t.consumed_at IS NULL AND t.content_sha256 = v.content_sha256
    RETURNING t.slot INTO v_slot;
    IF v_slot IS NULL THEN
      RAISE EXCEPTION 'test_slot_missing';
    END IF;
  END IF;
  PERFORM send_audit.audit_append(v.id, 'dispatcher', 'dispatcher', 'claimed', 'approved', 'sending', v.channel,
                                  v.risk_class, v.content_sha256,
                                  CASE WHEN v_slot IS NULL THEN '{}'::jsonb ELSE pg_catalog.jsonb_build_object('test_slot', v_slot) END);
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
                                                                  'approval_channel', ap.approval_channel,
                                                                  'req', ap.request_id::text,
                                                                  'jti', pg_catalog.left(ap.nonce_hash, 16),
                                                                  'chash', pg_catalog.left(ap.content_hash, 16)));
  END IF;
  RETURN QUERY SELECT 'ok', 0, v.id, v.kind, v.risk_class, v.target, v.payload, v.ref_document_id, v.raw_mime,
                      v.content_sha256, COALESCE(v.provider_id, p_provider_id);
END
$$;


-- 4. The pre-approve hook ------------------------------------------------------------------------
-- ok=true reasons: preapproved (at least one slot was written now), already_done (all three
-- already bound to matching approved-or-later drafts; nothing changes). ok=false reasons
-- (nothing is written): window_not_enforced, allowlist_empty, slots_missing.
CREATE FUNCTION outbox.outbox_t422u_slot_preapprove(p_actor text, p_verified_by text)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_body     constant text := 'Test from the owner''s assistant, please ignore';
  v_from     constant text := 'owner@example.com';
  v_to       constant text := 'owner-alerts@example.com';
  v_wa_jid   constant text := '10000000000000@lid';
  v_creator  constant text := 't422u_preapprove';
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
  v_n integer;
  v_bound integer;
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
  v_channel text;
  v_key text;
  v_slot smallint;
  v_item outbox.items%ROWTYPE;
  v_slotrow outbox.test_window_slots%ROWTYPE;
  v_wrote boolean := false;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF session_user NOT IN ('context_migrator', 'context_owner') THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;

  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_preapprove', 0));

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

  -- already_done: all three bound to matching approved-or-later drafts.
  SELECT pg_catalog.count(*) INTO v_bound
  FROM outbox.test_window_slots t
  JOIN outbox.items i ON i.id = t.draft_id
  WHERE t.slot IN (1, 2, 3)
    AND t.content_sha256 = i.content_sha256
    AND i.state IN ('approved', 'sending', 'sent', 'unknown')
    AND i.approval_path = 'owner_card';
  IF v_bound = 3 THEN
    RETURN QUERY SELECT true, 'already_done'::text;
    RETURN;
  END IF;

  SELECT a.tip_id, a.tip_hash INTO v_tip_id, v_tip_hash FROM send_audit.tip_anchor a WHERE a.singleton;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
  SELECT v.ok INTO v_ok FROM send_audit.audit_verify(v_tip_id, v_tip_hash) v;
  IF NOT v_ok THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;

  -- Slot 2's Message-ID is assigned first (existing or new) so slot 3 can reference it.
  SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = 2 FOR UPDATE;
  IF v_slotrow.draft_id IS NOT NULL THEN
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_slotrow.draft_id FOR UPDATE;
    IF v_item.provider_id IS NULL OR v_slotrow.content_sha256 IS DISTINCT FROM v_item.content_sha256 THEN
      RAISE EXCEPTION 'hash_mismatch';
    END IF;
    v_mid := v_item.provider_id;
  ELSE
    v_mid := '<' || pg_catalog.gen_random_uuid()::text || '@example.com>';
  END IF;

  v_exp := pg_catalog.now() + pg_catalog.make_interval(hours => outbox._limit('draft_ttl_hours'));
  v_aexp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));

  FOR v_slot IN 1..3 LOOP
    SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = v_slot FOR UPDATE;

    IF v_slot = 1 THEN
      v_channel := 'whatsapp';
      v_kind := 'message';
      v_key := 't422u-slot-1';
      v_target := pg_catalog.jsonb_build_object(
        'chat_jid', v_wa_jid, 'handle', v_wa_jid, 'handle_kind', 'whatsapp_lid', 'is_group', false);
      v_payload := pg_catalog.jsonb_build_object('text', v_body);
    ELSIF v_slot = 2 THEN
      v_channel := 'email';
      v_kind := 'email_new';
      v_key := 't422u-slot-2';
      v_target := pg_catalog.jsonb_build_object(
        'mode', 'new', 'from', v_from, 'to', pg_catalog.jsonb_build_array(v_to), 'cc', '[]'::jsonb);
      v_payload := pg_catalog.jsonb_build_object('subject', v_body, 'body_text', v_body);
    ELSE
      v_channel := 'email';
      v_kind := 'email_reply';
      v_key := 't422u-slot-3';
      v_target := pg_catalog.jsonb_build_object(
        'mode', 'reply', 'from', v_from, 'to', pg_catalog.jsonb_build_array(v_to), 'cc', '[]'::jsonb,
        'source_from', v_from);
      v_payload := pg_catalog.jsonb_build_object(
        'subject', 'Re: ' || v_body, 'body_text', v_body,
        'in_reply_to', v_mid, 'references', pg_catalog.jsonb_build_array(v_mid));
    END IF;

    v_hash := outbox.content_digest(v_target, v_payload, NULL);

    IF v_slotrow.draft_id IS NOT NULL THEN
      SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_slotrow.draft_id FOR UPDATE;
      IF v_slotrow.content_sha256 IS DISTINCT FROM v_item.content_sha256
         OR v_item.content_sha256 IS DISTINCT FROM v_hash
         OR v_item.channel IS DISTINCT FROM v_channel
         OR v_item.kind IS DISTINCT FROM v_kind THEN
        RAISE EXCEPTION 'hash_mismatch';
      END IF;
      v_id := v_item.id;
      -- Already approved (or further): leave it; only a leftover draft is finished below.
      IF v_item.state IN ('approved', 'sending', 'sent', 'unknown') AND v_item.approval_path = 'owner_card' THEN
        CONTINUE;
      END IF;
      IF v_item.state IS DISTINCT FROM 'draft' THEN
        RAISE EXCEPTION 'hash_mismatch';
      END IF;
    ELSE
      -- Idempotency: a previous insert of this key that failed to bind.
      SELECT i.* INTO v_item FROM outbox.items i
       WHERE i.created_by = v_creator AND i.idempotency_key = v_key FOR UPDATE;
      IF FOUND THEN
        IF v_item.content_sha256 IS DISTINCT FROM v_hash
           OR v_item.channel IS DISTINCT FROM v_channel
           OR v_item.kind IS DISTINCT FROM v_kind THEN
          RAISE EXCEPTION 'idempotency_conflict';
        END IF;
        v_id := v_item.id;
        IF v_slotrow.draft_id IS NULL THEN
          -- Bind should have fired on insert; if it did not, the draft does not fit.
          RAISE EXCEPTION 'test_slot_missing';
        END IF;
        IF v_item.state IN ('approved', 'sending', 'sent', 'unknown') AND v_item.approval_path = 'owner_card' THEN
          CONTINUE;
        END IF;
        IF v_item.state IS DISTINCT FROM 'draft' THEN
          RAISE EXCEPTION 'hash_mismatch';
        END IF;
      ELSE
        INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target,
                                  ref_document_id, payload, content_sha256, expires_at, provider_id)
        VALUES (v_channel, v_kind, v_creator, v_key, 'A', v_target, NULL, v_payload, v_hash, v_exp,
                CASE WHEN v_slot = 2 THEN v_mid ELSE NULL END)
        RETURNING outbox.items.id INTO v_id;
        SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_id;
        IF v_slot = 2 THEN
          v_mid := v_item.provider_id;
        END IF;
        -- The AFTER INSERT bind trigger must have taken this slot.
        SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = v_slot;
        IF v_slotrow.draft_id IS DISTINCT FROM v_id THEN
          RAISE EXCEPTION 'test_slot_missing';
        END IF;
        PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'created', NULL, 'draft',
                                        v_channel, 'A', v_hash,
                                        pg_catalog.jsonb_build_object('kind', v_kind, 'via', 'migrate_hook',
                                                                      'reason', 't422u_test_window',
                                                                      'slot', v_slot));
      END IF;
    END IF;

    -- Do not approve twice.
    IF EXISTS (SELECT 1 FROM outbox.approvals a WHERE a.draft_id = v_id) THEN
      CONTINUE;
    END IF;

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
        approved_at = pg_catalog.now(), approved_expires_at = v_aexp
    WHERE i.id = v_id AND i.state = 'draft';
    IF NOT FOUND THEN
      RAISE EXCEPTION 'hash_mismatch';
    END IF;
    PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'approved', 'draft', 'approved',
                                    v_channel, 'A', v_hash,
                                    pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R',
                                                                  'method', 't422u_preapprove',
                                                                  'approval_channel', 'migrate_hook',
                                                                  'via', 'migrate_hook',
                                                                  'reason', 't422u_test_window',
                                                                  'req', v_req::text,
                                                                  'hold', outbox._limit('r_hold_seconds'),
                                                                  'slot', v_slot));
    v_wrote := true;
  END LOOP;

  INSERT INTO outbox.t422u_slot_preapprove_runs (actor, verified_by, reason)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), 't422u_test_window');

  IF v_wrote THEN
    RETURN QUERY SELECT true, 'preapproved'::text;
  ELSE
    RETURN QUERY SELECT true, 'already_done'::text;
  END IF;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_t422u_slot_preapprove(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_slot_preapprove(text, text) TO context_migrator, context_owner;

RESET ROLE;
