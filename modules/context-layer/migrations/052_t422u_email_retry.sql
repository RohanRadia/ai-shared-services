-- Round 101 (t422u): a migrator-only, flag-gated, ONE-TIME retry of the two t422u test
-- emails (slots 2 and 3) after they failed post-claim AC13 with class_a_not_eligible
-- (context_processor had no EXECUTE on outbox_sent_to; fixed by 051). Forward-only;
-- 051 and earlier are not edited except where this file CREATE OR REPLACE-s
-- test_window_slots_guard and swaps the slot DELETE trigger for it (see §2).
--
-- Authority: the owner, card t279s938, 1 Dec 2026 20:05 Europe/London ("Yes, retry the two
-- test emails"). It covers ONLY retrying those two emails, to the same allowlisted
-- address, with the same content. Slot 1 (the WhatsApp message) was sent and is left
-- alone: no WhatsApp item is created and the whatsapp control row is never read for
-- update or written. The function does not pin verified_by; the reviewed plan passes
-- "the owner card t279s938, 1 Dec 2026 20:05 Europe/London".
--
-- Live shape this is built for (R100 outbox-item-state, image D): slot 1 sent; slots 2
-- and 3 consumed, their items failed with class_a_not_eligible, sent_at NULL. Slots are
-- consume-once and there are at most three slot rows (CHECK slot BETWEEN 1 AND 3), so
-- a retry cannot bind a new draft to a consumed slot and cannot add a fourth. Instead,
-- in one transaction, the function archives the two consumed rows (every column plus
-- the old item id, state and result_code) into the new immutable
-- outbox.test_window_slot_retired, deletes them (slot 3 first: thread_of), and inserts
-- fresh unbound slot 2 and 3 rows with the SAME channel, kind, recipient, email_mode,
-- body and thread_of under a new test_window_approvals row (purpose slots, verified_by
-- from the caller, origin function). It then inserts and pre-approves two fresh
-- hash-bound email drafts exactly as 049 does for its slots 2 and 3 (same From, To,
-- subject and body; a new write-ahead Message-ID on slot 2; slot 3 replies to it), and
-- enables the email channel only.
--
-- Eligibility (else RAISE retry_not_eligible, nothing written): slot 1 consumed and its
-- item sent; slots 2 and 3 consumed, bound to email items that are failed with
-- result_code class_a_not_eligible, sent_at NULL, raw_mime NULL, whose failure was the
-- pre-SMTP AC13 refusal (a policy_denied audit event with code class_a_not_eligible)
-- and which have no provider_ack, unknown or linked audit event and no audit
-- transition to sent. raw_mime is stored before any SMTP byte (MS-03 order), so NULL
-- raw_mime plus no ack/unknown proves neither reached SMTP. Both recipients are exactly
-- owner-alerts@example.com and that address is an allowlisted kind email row.
--
-- Once only: a successful run is recorded in outbox.t422u_email_retry_runs (immutable).
-- A later call that is not already_done raises retry_exhausted, checked before the
-- eligibility check so a replay after the retried emails were claimed says so. A second
-- retry needs a new migration.
--
-- already_done (ok=true, no writes): slots 2 and 3 are bound to matching, unconsumed,
-- approved owner_card drafts with at least 60 minutes of TTL left, and email is enabled.
--
-- approved_ttl: approved_expires_at = now() + 120 minutes, set explicitly here;
-- outbox.limits.approved_ttl_minutes (60) is unchanged for ordinary approvals. The
-- reviewed order is: migrate-pin apply, one migrate (the TTL starts here), cleanup
-- apply, 120 s hold, two sends, verify. That is about 30 to 45 minutes including a
-- stalled Deploy. 120 minutes keeps a 60-minute already_done margin over that without
-- a long pre-approved window. hold_until is now() + r_hold_seconds (120), never a
-- caller argument.
--
-- r_daily_cap (5 R approvals consumed per Europe/London day) is not changed. Slot 1
-- plus the two failed claims consumed three R approvals; the two retried sends make
-- five, which the claim allows (it refuses when the count is already 5). Any other R
-- approval consumed the same London day would push the second retried send over the
-- cap; the RUNBOOK covers this.
--
-- The hook does not send, does not wait, never touches slot 1, never inserts a fourth
-- slot, never creates a whatsapp item or a reaction, and does not replay 049 (049's
-- function is unchanged and raises slot_claimed on this shape).
--
-- NEW GRANTS (every one in this file; a function in schema outbox, no table privilege).
-- No EXECUTE is added on outbox_cancel, outbox_create_draft, outbox_approve_card_tap or
-- outbox_control_enable. outbox.test_window_slot_retired and
-- outbox.t422u_email_retry_runs are granted to nobody.
--   context_migrator : EXECUTE outbox_t422u_email_retry
--   context_owner    : EXECUTE outbox_t422u_email_retry

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Record of the one successful retry, and the retired slot rows (both immutable) ---------------
CREATE TABLE outbox.t422u_email_retry_runs (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  run_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER t422u_email_retry_runs_no_update BEFORE UPDATE OR DELETE ON outbox.t422u_email_retry_runs
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER t422u_email_retry_runs_no_truncate BEFORE TRUNCATE ON outbox.t422u_email_retry_runs
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

CREATE TABLE outbox.test_window_slot_retired (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  slot            smallint NOT NULL CHECK (slot IN (2, 3)),
  approval_id     bigint NOT NULL REFERENCES outbox.test_window_approvals (id),
  channel         text NOT NULL,
  kind            text NOT NULL,
  recipient_kind  text NOT NULL,
  recipient_value text NOT NULL,
  email_mode      text,
  body            text,
  thread_of       smallint,
  draft_id        uuid NOT NULL UNIQUE,
  content_sha256  text NOT NULL,
  bound_at        timestamptz NOT NULL,
  consumed_at     timestamptz NOT NULL,
  old_item_state  text NOT NULL,
  old_result_code text,
  actor           text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  reason          text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  retired_at      timestamptz NOT NULL DEFAULT now()
);

-- A retired row must copy a live, consumed slot 2 or 3 row exactly.
CREATE FUNCTION outbox.test_window_slot_retired_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM outbox.test_window_slots t
                 WHERE t.slot = NEW.slot AND t.consumed_at IS NOT NULL
                   AND t.approval_id = NEW.approval_id AND t.channel = NEW.channel AND t.kind = NEW.kind
                   AND t.recipient_kind = NEW.recipient_kind AND t.recipient_value = NEW.recipient_value
                   AND t.email_mode IS NOT DISTINCT FROM NEW.email_mode AND t.body IS NOT DISTINCT FROM NEW.body
                   AND t.thread_of IS NOT DISTINCT FROM NEW.thread_of
                   AND t.draft_id = NEW.draft_id AND t.content_sha256 = NEW.content_sha256
                   AND t.bound_at = NEW.bound_at AND t.consumed_at = NEW.consumed_at) THEN
    RAISE EXCEPTION 'test_window_immutable';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER test_window_slot_retired_guard BEFORE INSERT ON outbox.test_window_slot_retired
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_slot_retired_guard();
CREATE TRIGGER test_window_slot_retired_no_update BEFORE UPDATE OR DELETE ON outbox.test_window_slot_retired
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER test_window_slot_retired_no_truncate BEFORE TRUNCATE ON outbox.test_window_slot_retired
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- 2. The slot guard: every 046/049 rule, plus one DELETE path ------------------------------------
-- A slot row may be deleted only if it is consumed, it is slot 2 or 3, and a retired row with
-- the same slot, draft_id, content_sha256 and consumed_at was written in THIS transaction.
-- Every other DELETE raises test_window_immutable. TRUNCATE stays refused (046 trigger).
CREATE OR REPLACE FUNCTION outbox.test_window_slots_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF OLD.consumed_at IS NOT NULL AND OLD.slot IN (2, 3)
       AND EXISTS (SELECT 1 FROM outbox.test_window_slot_retired r
                   WHERE r.slot = OLD.slot AND r.draft_id = OLD.draft_id
                     AND r.content_sha256 = OLD.content_sha256 AND r.consumed_at = OLD.consumed_at
                     AND r.xmin::text::bigint = pg_catalog.txid_current() % 4294967296) THEN
      RETURN OLD;
    END IF;
    RAISE EXCEPTION 'test_window_immutable';
  END IF;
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
DROP TRIGGER test_window_slots_no_delete ON outbox.test_window_slots;
DROP TRIGGER test_window_slots_guard ON outbox.test_window_slots;
CREATE TRIGGER test_window_slots_guard BEFORE INSERT OR UPDATE OR DELETE ON outbox.test_window_slots
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_slots_guard();

-- 3. The retry -------------------------------------------------------------------------------------
-- ok=true reasons: retried (fresh rows were written now), already_done (nothing changes).
-- ok=false reasons (nothing is written): window_not_enforced, allowlist_empty, slots_missing.
-- Raises (nothing is written): not_permitted, verified_by_required, invalid_actor,
-- retry_exhausted, retry_not_eligible, anchor_missing, chain_verify_failure,
-- test_slot_missing, hash_mismatch.
CREATE FUNCTION outbox.outbox_t422u_email_retry(p_actor text, p_verified_by text)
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
  v_creator constant text := 't422u_email_retry';
  v_reason  constant text := 't422u_email_retry';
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
  v_mode text;
  v_thread smallint;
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

  -- Serialize with 048 and 049 (their locks first, same order), then with a concurrent retry.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_preapprove', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_rearm', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_retry', 0));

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

  -- Lock slots 2 and 3 only. Slot 1 is read, never locked for update or written.
  PERFORM 1 FROM outbox.test_window_slots t WHERE t.slot IN (2, 3) ORDER BY t.slot FOR UPDATE;
  SELECT t.* INTO v_s1 FROM outbox.test_window_slots t WHERE t.slot = 1;
  SELECT t.* INTO v_old2 FROM outbox.test_window_slots t WHERE t.slot = 2;
  SELECT t.* INTO v_old3 FROM outbox.test_window_slots t WHERE t.slot = 3;

  -- already_done: both email slots bound to matching unconsumed approved drafts with enough TTL,
  -- and email on. Nothing changes.
  SELECT pg_catalog.count(*) INTO v_n
  FROM outbox.test_window_slots t
  JOIN outbox.items i ON i.id = t.draft_id
  WHERE t.slot IN (2, 3)
    AND t.consumed_at IS NULL
    AND t.content_sha256 = i.content_sha256
    AND i.channel = 'email'
    AND i.state = 'approved'
    AND i.approval_path = 'owner_card'
    AND i.approved_expires_at > pg_catalog.now() + v_fresh;
  IF v_n = 2 AND EXISTS (SELECT 1 FROM outbox.control c WHERE c.channel = 'email' AND c.enabled) THEN
    RETURN QUERY SELECT true, 'already_done'::text;
    RETURN;
  END IF;

  -- Once only. A second retry needs a new migration.
  IF EXISTS (SELECT 1 FROM outbox.t422u_email_retry_runs) THEN
    RAISE EXCEPTION 'retry_exhausted';
  END IF;

  -- Eligibility: exactly the live R100 shape, else nothing is written.
  IF v_s1.consumed_at IS NULL
     OR NOT EXISTS (SELECT 1 FROM outbox.items i WHERE i.id = v_s1.draft_id AND i.state = 'sent') THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  IF NOT outbox._test_allowlisted('email', v_to) THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  FOREACH v_slot IN ARRAY ARRAY[2, 3]::smallint[] LOOP
    v_old := CASE WHEN v_slot = 2 THEN v_old2 ELSE v_old3 END;
    v_kind := CASE WHEN v_slot = 2 THEN 'email_new' ELSE 'email_reply' END;
    v_mode := CASE WHEN v_slot = 2 THEN 'new' ELSE 'reply' END;
    v_thread := CASE WHEN v_slot = 2 THEN NULL ELSE 2 END;
    IF v_old.consumed_at IS NULL OR v_old.draft_id IS NULL
       OR v_old.channel <> 'email' OR v_old.kind <> v_kind
       OR v_old.recipient_kind <> 'email' OR v_old.recipient_value <> v_to
       OR v_old.email_mode IS DISTINCT FROM v_mode
       OR v_old.thread_of IS DISTINCT FROM v_thread THEN
      RAISE EXCEPTION 'retry_not_eligible';
    END IF;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old.draft_id;
    IF NOT FOUND
       OR v_item.channel <> 'email' OR v_item.kind <> v_kind
       OR v_item.state <> 'failed' OR v_item.result_code IS DISTINCT FROM 'class_a_not_eligible'
       OR v_item.sent_at IS NOT NULL OR v_item.raw_mime IS NOT NULL
       OR v_item.content_sha256 IS DISTINCT FROM v_old.content_sha256
       OR v_item.target -> 'to' IS DISTINCT FROM pg_catalog.jsonb_build_array(v_to)
       OR COALESCE(v_item.target -> 'cc', '[]'::jsonb) <> '[]'::jsonb
       OR v_item.target ? 'bcc' THEN
      RAISE EXCEPTION 'retry_not_eligible';
    END IF;
    -- It never reached SMTP: no ack, no unknown, no link, no move to sent; and it failed on the
    -- pre-render AC13 refusal (sending -> failed, policy_denied, class_a_not_eligible).
    IF EXISTS (SELECT 1 FROM send_audit.events ev
               WHERE ev.draft_id = v_item.id
                 AND (ev.event IN ('provider_ack', 'unknown', 'linked') OR ev.to_state IN ('sent', 'unknown')))
       OR NOT EXISTS (SELECT 1 FROM send_audit.events ev
                      WHERE ev.draft_id = v_item.id AND ev.event = 'policy_denied'
                        AND ev.from_state = 'sending' AND ev.to_state = 'failed'
                        AND ev.detail ->> 'code' = 'class_a_not_eligible') THEN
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

  -- Archive, then remove, the two consumed rows (slot 3 first: it references slot 2).
  FOREACH v_slot IN ARRAY ARRAY[3, 2]::smallint[] LOOP
    v_old := CASE WHEN v_slot = 2 THEN v_old2 ELSE v_old3 END;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old.draft_id;
    INSERT INTO outbox.test_window_slot_retired (slot, approval_id, channel, kind, recipient_kind, recipient_value,
                                                 email_mode, body, thread_of, draft_id, content_sha256, bound_at,
                                                 consumed_at, old_item_state, old_result_code, actor, reason)
    VALUES (v_old.slot, v_old.approval_id, v_old.channel, v_old.kind, v_old.recipient_kind, v_old.recipient_value,
            v_old.email_mode, v_old.body, v_old.thread_of, v_old.draft_id, v_old.content_sha256, v_old.bound_at,
            v_old.consumed_at, v_item.state, v_item.result_code, p_actor, v_reason);
    DELETE FROM outbox.test_window_slots t WHERE t.slot = v_slot AND t.draft_id = v_old.draft_id;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'test_slot_missing';
    END IF;
  END LOOP;

  -- Fresh slot 2 and 3 rows: the same definitions, under a new approval row (verified_by).
  INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
  VALUES ('slots', pg_catalog.btrim(p_verified_by), p_actor, 'function') RETURNING id INTO v_appr;
  FOREACH v_slot IN ARRAY ARRAY[2, 3]::smallint[] LOOP
    v_old := CASE WHEN v_slot = 2 THEN v_old2 ELSE v_old3 END;
    INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value,
                                          email_mode, body, thread_of)
    VALUES (v_old.slot, v_appr, v_old.channel, v_old.kind, v_old.recipient_kind, v_old.recipient_value,
            v_old.email_mode, v_old.body, v_old.thread_of);
  END LOOP;

  -- Two fresh hash-bound email drafts, pre-approved exactly as 049 does for slots 2 and 3.
  v_mid := '<' || pg_catalog.gen_random_uuid()::text || '@example.com>';
  v_exp := pg_catalog.now() + pg_catalog.make_interval(hours => outbox._limit('draft_ttl_hours'));
  v_aexp := pg_catalog.now() + v_ttl;
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));

  FOREACH v_slot IN ARRAY ARRAY[2, 3]::smallint[] LOOP
    IF v_slot = 2 THEN
      v_kind := 'email_new';
      v_target := pg_catalog.jsonb_build_object(
        'mode', 'new', 'from', v_from, 'to', pg_catalog.jsonb_build_array(v_to), 'cc', '[]'::jsonb);
      v_payload := pg_catalog.jsonb_build_object('subject', v_body, 'body_text', v_body);
    ELSE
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
    VALUES ('email', v_kind, v_creator,
            't422u-email-retry-slot-' || v_slot::text || '-' || pg_catalog.gen_random_uuid()::text,
            'A', v_target, NULL, v_payload, v_hash, v_exp,
            CASE WHEN v_slot = 2 THEN v_mid ELSE NULL END)
    RETURNING outbox.items.id INTO v_id;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_id;
    IF v_slot = 2 THEN
      v_mid := v_item.provider_id;
    END IF;
    -- The AFTER INSERT bind trigger must have taken the fresh slot.
    SELECT t.* INTO v_slotrow FROM outbox.test_window_slots t WHERE t.slot = v_slot;
    IF v_slotrow.draft_id IS DISTINCT FROM v_id OR v_slotrow.content_sha256 IS DISTINCT FROM v_hash THEN
      RAISE EXCEPTION 'test_slot_missing';
    END IF;
    PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'created', NULL, 'draft',
                                    'email', 'A', v_hash,
                                    pg_catalog.jsonb_build_object('kind', v_kind, 'via', 'migrate_hook',
                                                                  'reason', v_reason,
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
    -- approved_at is the wall clock so slot 2 (the parent) is always claimed before slot 3.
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
                                                                  'slot', v_slot));
  END LOOP;

  -- Enable EMAIL only (the 047 shape, reason t422u_email_retry). The whatsapp row is not read.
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

  INSERT INTO outbox.t422u_email_retry_runs (actor, verified_by, reason)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), v_reason);

  RETURN QUERY SELECT true, 'retried'::text;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_t422u_email_retry(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_email_retry(text, text) TO context_migrator, context_owner;

RESET ROLE;
