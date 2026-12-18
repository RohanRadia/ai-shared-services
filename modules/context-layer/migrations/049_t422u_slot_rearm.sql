-- Round 91 (t422u): a migrator-only, flag-gated re-arm of the three hash-bound
-- test-window slots after the Round 89 hold, plus a re-enable of only the email
-- and whatsapp channels, so the automatic re-run does not need the owner CLI.
-- Forward-only; 048 and earlier are not edited except where this file
-- CREATE OR REPLACE-s test_window_slots_guard (see §2).
--
-- The 048 hook left slots 1–3 bound to unclaimed, approved drafts (consumed_at
-- NULL). test_window_slots_guard was bind-once / consume-once, so those slots
-- could not be pointed at fresh rows. already_done on 048 would leave them
-- unclaimable after approved_ttl (60 minutes) lapsed. This hook, in one
-- transaction: refuses if any of the three slots was claimed; otherwise
-- cancels the unclaimed bound drafts, unbinds the slots, inserts and
-- pre-approves fresh hash-bound rows for exactly the same three sends
-- (same recipients and texts as 048), and re-enables only email and whatsapp,
-- recording reason t422u_rearm. It never INSERTs a fourth slot.
--
-- approved_ttl: 048 used outbox.limits.approved_ttl_minutes (60). That value
-- stays the default for ordinary R card-tap approvals. This hook sets
-- approved_expires_at to now() + 180 minutes explicitly. Justification: the
-- reviewed execute order is merge, worker upload/activate/restart and gate
-- verify, approval pin, migrate, cleanup, 120 s hold, then claim/send/notice.
-- The TTL starts at migrate, after the worker restart. 180 minutes is 3× the
-- previous TTL and also covers the worst case where migrate runs first:
-- worker upload/activate/restart (~20 min), approval-pin Deploy (~10 min),
-- cleanup remake+Deploy (~10 min), 120 s hold, three 15 s polls plus a cold
-- approval notice mailer (~15 min), and a stalled Deploy or a second verify
-- cycle (~30 min), with more than an hour of margin, without leaving a
-- multi-day preapproved window. hold_until remains now() + r_hold_seconds
-- (120), never a caller argument.
--
-- already_done (all three bound to matching, unconsumed, approved drafts with
-- at least 90 minutes of TTL remaining, and both channels already on) changes
-- nothing, so a repeated run never fails the job and never creates a fourth
-- slot. 90 minutes is half of the 180-minute TTL and still covers cleanup +
-- hold + sends. If any slot was claimed (consumed_at not null, or the bound
-- draft is sending/sent/unknown, or its approval is consumed) the function
-- raises slot_claimed and the transaction writes nothing, including no
-- channel enable.
--
-- Authority: the same t422u fixture as 047/048; the function does not pin
-- verified_by. The hook does not send and does not wait 120 s.
--
-- NEW GRANTS (every one in this file; a function in schema outbox, no table
-- privilege). No EXECUTE is added on outbox_cancel, outbox_create_draft,
-- outbox_approve_card_tap, or outbox_control_enable.
--   context_migrator : EXECUTE outbox_t422u_slot_rearm
--   context_owner    : EXECUTE outbox_t422u_slot_rearm

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Record of each successful re-arm (immutable) ------------------------------------------------
CREATE TABLE outbox.t422u_slot_rearm_runs (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  run_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER t422u_slot_rearm_runs_no_update BEFORE UPDATE OR DELETE ON outbox.t422u_slot_rearm_runs
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER t422u_slot_rearm_runs_no_truncate BEFORE TRUNCATE ON outbox.t422u_slot_rearm_runs
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- 2. Allow an unconsumed binding to be cleared so slots 1–3 can be reused (never a 4th slot).
-- Consume-once is unchanged; a consumed row cannot be unbound or un-consumed.
CREATE OR REPLACE FUNCTION outbox.test_window_slots_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.draft_id IS NOT NULL OR NEW.consumed_at IS NOT NULL
       OR NOT EXISTS (SELECT 1 FROM outbox.test_window_approvals a WHERE a.id = NEW.approval_id AND a.purpose = 'slots')
       OR NOT outbox._test_window_approval_fresh(NEW.approval_id) THEN
      RAISE EXCEPTION 'approval_required';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.slot <> OLD.slot OR NEW.approval_id <> OLD.approval_id OR NEW.channel <> OLD.channel OR NEW.kind <> OLD.kind
     OR NEW.recipient_kind <> OLD.recipient_kind OR NEW.recipient_value <> OLD.recipient_value
     OR NEW.email_mode IS DISTINCT FROM OLD.email_mode OR NEW.body IS DISTINCT FROM OLD.body
     OR NEW.thread_of IS DISTINCT FROM OLD.thread_of THEN
    RAISE EXCEPTION 'test_window_immutable';
  END IF;
  -- Bind once: unbound -> bound, nothing consumed.
  IF OLD.draft_id IS NULL AND NEW.draft_id IS NOT NULL AND NEW.consumed_at IS NULL THEN
    RETURN NEW;
  END IF;
  -- Consume once: bound and unconsumed -> consumed, the binding unchanged.
  IF OLD.draft_id IS NOT NULL AND OLD.consumed_at IS NULL AND NEW.consumed_at IS NOT NULL
     AND NEW.draft_id = OLD.draft_id AND NEW.content_sha256 = OLD.content_sha256 AND NEW.bound_at = OLD.bound_at THEN
    RETURN NEW;
  END IF;
  -- Unbind an unconsumed binding only (Round 91 re-arm). consumed_at stays NULL.
  IF OLD.draft_id IS NOT NULL AND OLD.consumed_at IS NULL
     AND NEW.draft_id IS NULL AND NEW.content_sha256 IS NULL AND NEW.bound_at IS NULL
     AND NEW.consumed_at IS NULL THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'test_window_immutable';
END
$$;

-- 3. The re-arm ------------------------------------------------------------------------------------
-- ok=true reasons: rearmed (fresh rows were written now), already_done (all three already
-- bound to matching unconsumed approved drafts with >= 90 minutes of TTL remaining, and
-- both channels on; nothing changes). ok=false reasons (nothing is written):
-- window_not_enforced, allowlist_empty, slots_missing. slot_claimed raises.
CREATE FUNCTION outbox.outbox_t422u_slot_rearm(p_actor text, p_verified_by text)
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
  v_creator  constant text := 't422u_rearm';
  v_channels constant text[] := ARRAY['email', 'whatsapp'];
  v_ttl      constant interval := interval '180 minutes';
  v_fresh    constant interval := interval '90 minutes';
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
  v_n integer;
  v_fresh_n integer;
  v_claimed integer;
  v_off text[];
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
  v_slot smallint;
  v_item outbox.items%ROWTYPE;
  v_slotrow outbox.test_window_slots%ROWTYPE;
  v_cancel record;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF session_user NOT IN ('context_migrator', 'context_owner') THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;

  -- Serialize with 048 (same lock first) and with a concurrent re-arm.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_preapprove', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_rearm', 0));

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

  -- Lock the three slots in slot order. Refuse if any was claimed; write nothing.
  PERFORM 1 FROM outbox.test_window_slots t WHERE t.slot IN (1, 2, 3) ORDER BY t.slot FOR UPDATE;
  SELECT pg_catalog.count(*) INTO v_claimed
  FROM outbox.test_window_slots t
  LEFT JOIN outbox.items i ON i.id = t.draft_id
  LEFT JOIN outbox.approvals a ON a.draft_id = t.draft_id
  WHERE t.slot IN (1, 2, 3)
    AND (t.consumed_at IS NOT NULL
         OR i.state IN ('sending', 'sent', 'unknown')
         OR a.consumed_at IS NOT NULL);
  IF v_claimed > 0 THEN
    RAISE EXCEPTION 'slot_claimed';
  END IF;

  -- already_done: three matching unconsumed approved drafts with enough TTL, both channels on.
  SELECT pg_catalog.count(*) INTO v_fresh_n
  FROM outbox.test_window_slots t
  JOIN outbox.items i ON i.id = t.draft_id
  WHERE t.slot IN (1, 2, 3)
    AND t.consumed_at IS NULL
    AND t.content_sha256 = i.content_sha256
    AND i.state = 'approved'
    AND i.approval_path = 'owner_card'
    AND i.approved_expires_at > pg_catalog.now() + v_fresh;
  IF v_fresh_n = 3
     AND NOT EXISTS (SELECT 1 FROM outbox.control c WHERE c.channel = ANY (v_channels) AND NOT c.enabled) THEN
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

  -- Cancel and unbind any unclaimed bound leftover (048 or a previous short-TTL re-arm).
  FOR v_slot IN 1..3 LOOP
    SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = v_slot;
    IF v_slotrow.draft_id IS NULL THEN
      CONTINUE;
    END IF;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_slotrow.draft_id FOR UPDATE;
    IF FOUND AND v_item.state IN ('draft', 'approved') THEN
      SELECT c.ok, c.code INTO v_cancel
      FROM outbox._cancel(v_item.id, p_actor, outbox._caller_class(), 'cancelled', false, 't422u_rearm',
                          pg_catalog.jsonb_build_object('via', 'migrate_hook', 'reason', 't422u_rearm',
                                                        'slot', v_slot)) c;
      IF NOT v_cancel.ok THEN
        RAISE EXCEPTION 'cancel_failed';
      END IF;
    END IF;
    UPDATE outbox.test_window_slots t
    SET draft_id = NULL, content_sha256 = NULL, bound_at = NULL
    WHERE t.slot = v_slot AND t.consumed_at IS NULL AND t.draft_id IS NOT NULL;
  END LOOP;

  -- Slot 2's Message-ID is assigned first so slot 3 can reference it (same as 048).
  v_mid := '<' || pg_catalog.gen_random_uuid()::text || '@example.com>';
  v_exp := pg_catalog.now() + pg_catalog.make_interval(hours => outbox._limit('draft_ttl_hours'));
  v_aexp := pg_catalog.now() + v_ttl;
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));

  FOR v_slot IN 1..3 LOOP
    IF v_slot = 1 THEN
      v_channel := 'whatsapp';
      v_kind := 'message';
      v_target := pg_catalog.jsonb_build_object(
        'chat_jid', v_wa_jid, 'handle', v_wa_jid, 'handle_kind', 'whatsapp_lid', 'is_group', false);
      v_payload := pg_catalog.jsonb_build_object('text', v_body);
    ELSIF v_slot = 2 THEN
      v_channel := 'email';
      v_kind := 'email_new';
      v_target := pg_catalog.jsonb_build_object(
        'mode', 'new', 'from', v_from, 'to', pg_catalog.jsonb_build_array(v_to), 'cc', '[]'::jsonb);
      v_payload := pg_catalog.jsonb_build_object('subject', v_body, 'body_text', v_body);
    ELSE
      v_channel := 'email';
      v_kind := 'email_reply';
      v_target := pg_catalog.jsonb_build_object(
        'mode', 'reply', 'from', v_from, 'to', pg_catalog.jsonb_build_array(v_to), 'cc', '[]'::jsonb,
        'source_from', v_from);
      v_payload := pg_catalog.jsonb_build_object(
        'subject', 'Re: ' || v_body, 'body_text', v_body,
        'in_reply_to', v_mid, 'references', pg_catalog.jsonb_build_array(v_mid));
    END IF;

    v_hash := outbox.content_digest(v_target, v_payload, NULL);

    INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target,
                              ref_document_id, payload, content_sha256, expires_at, provider_id)
    VALUES (v_channel, v_kind, v_creator,
            't422u-rearm-slot-' || v_slot::text || '-' || pg_catalog.gen_random_uuid()::text,
            'A', v_target, NULL, v_payload, v_hash, v_exp,
            CASE WHEN v_slot = 2 THEN v_mid ELSE NULL END)
    RETURNING outbox.items.id INTO v_id;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_id;
    IF v_slot = 2 THEN
      v_mid := v_item.provider_id;
    END IF;
    SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = v_slot;
    IF v_slotrow.draft_id IS DISTINCT FROM v_id THEN
      RAISE EXCEPTION 'test_slot_missing';
    END IF;
    PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'created', NULL, 'draft',
                                    v_channel, 'A', v_hash,
                                    pg_catalog.jsonb_build_object('kind', v_kind, 'via', 'migrate_hook',
                                                                  'reason', 't422u_rearm',
                                                                  'slot', v_slot));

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
                                                                  'reason', 't422u_rearm',
                                                                  'req', v_req::text,
                                                                  'hold', outbox._limit('r_hold_seconds'),
                                                                  'ttl_minutes', 180,
                                                                  'slot', v_slot));
  END LOOP;

  -- Re-enable only email and whatsapp (the 047 path, with reason t422u_rearm).
  PERFORM 1 FROM outbox.control c WHERE c.channel = ANY (v_channels) ORDER BY c.channel FOR UPDATE;
  SELECT pg_catalog.array_agg(c.channel ORDER BY c.channel) INTO v_off
  FROM outbox.control c WHERE c.channel = ANY (v_channels) AND NOT c.enabled;
  IF v_off IS NOT NULL THEN
    FOREACH v_channel IN ARRAY v_off LOOP
      UPDATE outbox.control c
      SET enabled = true, reason = 't422u_rearm', changed_by = p_actor, changed_at = pg_catalog.now(),
          consecutive_errors = 0, tripped_code = NULL
      WHERE c.channel = v_channel AND NOT c.enabled;
      INSERT INTO outbox.channel_enable_opens (channel, actor, verified_by, reason)
      VALUES (v_channel, p_actor, pg_catalog.btrim(p_verified_by), 't422u_rearm');
      PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'kill_switch', NULL, NULL, v_channel, NULL, NULL,
                                      pg_catalog.jsonb_build_object('enabled', true, 'reason', 't422u_rearm',
                                                                    'via', 'migrate_hook'));
    END LOOP;
  END IF;

  INSERT INTO outbox.t422u_slot_rearm_runs (actor, verified_by, reason)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), 't422u_rearm');

  RETURN QUERY SELECT true, 'rearmed'::text;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_t422u_slot_rearm(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_slot_rearm(text, text) TO context_migrator, context_owner;

RESET ROLE;
