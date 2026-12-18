-- Round 102 (t422u): a migrator-only, flag-gated, ONE-TIME second retry of the two t422u test
-- emails (slots 2 and 3) after the Round 101 retry (052) failed before SMTP. Forward-only; 052
-- and earlier are not edited except where this file CREATE OR REPLACE-s the two shared guard
-- functions (test_window_slots_guard, test_window_slot_retired_guard; see §2) and widens one
-- column of 052's archive table.
--
-- Authority: the owner's fresh, named yes for a second attempt (the t279s938 approval was used by
-- 052). It covers ONLY those two emails, to the same allowlisted address, with the same
-- content. The function does not pin verified_by; the reviewed plan passes the owner's words.
-- Slot 1 (the WhatsApp message) was sent and is left alone: no WhatsApp item is created and
-- the whatsapp control row is never read or written.
--
-- Live shape this is built for (R101 outcome, Security Reviewer SA-RPT-102):
--   slot 1: consumed, item sent.
--   slot 2: consumed, item failed with result_code auth_failed, sent_at and raw_mime NULL. The
--           worker claimed it, then could not read the mail credential (the secret had no
--           version), so the dispatcher's failTrip failed the row (outbox_mark_failed:
--           a 'failed' event, sending -> failed, actor dispatcher, code auth_failed) and
--           tripped email. Nothing reached the provider.
--   slot 3: bound, item approved (owner_card), UNCONSUMED and never claimed; its
--           approved_expires_at has passed (or the row was since moved to expired / cancelled).
--   email control: disabled (auth_failed trip). The claim of slot 2 queued a post-send notice.
--
-- In one transaction the function archives BOTH slot rows into outbox.test_window_slot_retired
-- (slot 2 consumed, slot 3 unconsumed: 052's archive is widened to take an unconsumed slot that
-- can no longer be claimed), cancels slot 3's old item if it is still approved (outbox._cancel,
-- as 049 does), deletes both rows (slot 3 first: thread_of), inserts fresh unbound slot 2 and 3
-- rows with the SAME definitions under a new test_window_approvals row, inserts and
-- pre-approves two fresh hash-bound email drafts exactly as 052 does (same From, To, subject,
-- body; a new write-ahead Message-ID on slot 2; slot 3 replies to it), and enables the email
-- channel only.
--
-- Early exits, in order (ok=false writes nothing; a RAISE writes nothing):
--   window_not_enforced, allowlist_empty, slots_missing      ok=false
--   already_done (a run row exists and both fresh drafts are still unconsumed, approved
--     owner_card with >= 60 minutes of TTL, and email is on)  ok=true, no writes
--   retry_exhausted (a run row exists)                         RAISE
--   notice_queued (any outbox.send_notices row is queued)      ok=false, no writes
--   retry_not_eligible (not exactly the live shape above)      RAISE
--   anchor_missing / chain_verify_failure                      RAISE
--
-- notice_queued (Security Reviewer F3): while any notice is queued, outbox_claim refuses every R row
-- (notice_unsent), and opening the window on top of a stale slot-2 notice would leave it
-- unaccounted. The hook never suppresses, edits or deletes a notice (only context_approval
-- can mark one); it writes nothing, records no run, and the reviewed order drains the notice
-- (wakes the approval service) and runs migrate once more. Only the code is returned; no
-- notice content or count leaves the database.
--
-- r_daily_cap (5) and outbox.limits are not read or changed here. The run happens on a new
-- Europe/London day, so the two retried sends count 1 and 2.
--
-- The hook does not send, does not wait, never touches slot 1, never inserts a fourth slot,
-- never creates a whatsapp item or a reaction, and does not replay 049 or 052 (049 raises
-- slot_claimed and 052 raises retry_exhausted on this shape).
--
-- NEW GRANTS (every one in this file; a function in schema outbox, no table privilege).
-- No EXECUTE is added on outbox_cancel, outbox_create_draft, outbox_approve_card_tap or
-- outbox_control_enable. outbox.t422u_email_retry2_runs is granted to nobody.
--   context_migrator : EXECUTE outbox_t422u_email_retry2
--   context_owner    : EXECUTE outbox_t422u_email_retry2

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Record of the one successful second retry (immutable) -----------------------------------------
CREATE TABLE outbox.t422u_email_retry2_runs (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  run_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER t422u_email_retry2_runs_no_update BEFORE UPDATE OR DELETE ON outbox.t422u_email_retry2_runs
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER t422u_email_retry2_runs_no_truncate BEFORE TRUNCATE ON outbox.t422u_email_retry2_runs
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- 2. Widen the archive and the two guards to an unconsumed, no-longer-claimable slot ---------------
-- An unclaimable unconsumed slot: bound, never claimed, nothing sent, no consumed approval, and
-- its item either approved with an elapsed approved TTL, or already expired or cancelled.
CREATE FUNCTION outbox._test_slot_unclaimable(p_draft uuid) RETURNS boolean LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT EXISTS (
    SELECT 1 FROM outbox.items i
    WHERE i.id = p_draft
      AND i.claimed_at IS NULL AND i.sent_at IS NULL AND i.raw_mime IS NULL
      AND ((i.state = 'approved' AND i.approved_expires_at <= pg_catalog.now())
           OR i.state IN ('expired', 'cancelled'))
      AND NOT EXISTS (SELECT 1 FROM outbox.approvals a WHERE a.draft_id = i.id AND a.consumed_at IS NOT NULL)
      AND NOT EXISTS (SELECT 1 FROM send_audit.events ev
                      WHERE ev.draft_id = i.id
                        AND (ev.event IN ('claimed', 'approval_consumed', 'provider_ack', 'unknown', 'linked')
                             OR ev.to_state IN ('sending', 'sent', 'unknown'))))
$$;
REVOKE ALL ON FUNCTION outbox._test_slot_unclaimable(uuid) FROM PUBLIC;

ALTER TABLE outbox.test_window_slot_retired ALTER COLUMN consumed_at DROP NOT NULL;

-- A retired row must copy a live slot 2 or 3 row exactly: a consumed one (052), or (053) an
-- unconsumed bound one whose item can no longer be claimed, recording that item's state now.
CREATE OR REPLACE FUNCTION outbox.test_window_slot_retired_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM outbox.test_window_slots t
                 WHERE t.slot = NEW.slot AND t.draft_id IS NOT NULL
                   AND t.approval_id = NEW.approval_id AND t.channel = NEW.channel AND t.kind = NEW.kind
                   AND t.recipient_kind = NEW.recipient_kind AND t.recipient_value = NEW.recipient_value
                   AND t.email_mode IS NOT DISTINCT FROM NEW.email_mode AND t.body IS NOT DISTINCT FROM NEW.body
                   AND t.thread_of IS NOT DISTINCT FROM NEW.thread_of
                   AND t.draft_id = NEW.draft_id AND t.content_sha256 = NEW.content_sha256
                   AND t.bound_at = NEW.bound_at AND t.consumed_at IS NOT DISTINCT FROM NEW.consumed_at) THEN
    RAISE EXCEPTION 'test_window_immutable';
  END IF;
  IF NEW.consumed_at IS NULL
     AND (NOT outbox._test_slot_unclaimable(NEW.draft_id)
          OR NOT EXISTS (SELECT 1 FROM outbox.items i WHERE i.id = NEW.draft_id AND i.state = NEW.old_item_state)) THEN
    RAISE EXCEPTION 'test_window_immutable';
  END IF;
  RETURN NEW;
END
$$;

-- The slot guard: every 046/049/052 rule. The DELETE path also accepts (053) an unconsumed
-- slot 2 or 3 whose item is now terminal and was never claimed (cancelled or expired), with a
-- retired copy written in THIS transaction. Every other DELETE raises test_window_immutable.
CREATE OR REPLACE FUNCTION outbox.test_window_slots_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF OLD.slot IN (2, 3) AND OLD.draft_id IS NOT NULL
       AND (OLD.consumed_at IS NOT NULL
            OR (outbox._test_slot_unclaimable(OLD.draft_id)
                AND EXISTS (SELECT 1 FROM outbox.items i
                            WHERE i.id = OLD.draft_id AND i.state IN ('cancelled', 'expired'))))
       AND EXISTS (SELECT 1 FROM outbox.test_window_slot_retired r
                   WHERE r.slot = OLD.slot AND r.draft_id = OLD.draft_id
                     AND r.content_sha256 = OLD.content_sha256
                     AND r.consumed_at IS NOT DISTINCT FROM OLD.consumed_at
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

-- 3. The second retry --------------------------------------------------------------------------------
-- ok=true reasons: retried2 (fresh rows were written now), already_done (nothing changes).
-- ok=false reasons (nothing is written): window_not_enforced, allowlist_empty, slots_missing,
-- notice_queued.
-- Raises (nothing is written): not_permitted, verified_by_required, invalid_actor,
-- retry_exhausted, retry_not_eligible, anchor_missing, chain_verify_failure, cancel_failed,
-- test_slot_missing, hash_mismatch, no_row.
CREATE FUNCTION outbox.outbox_t422u_email_retry2(p_actor text, p_verified_by text)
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
  v_creator constant text := 't422u_email_retry2';
  v_reason  constant text := 't422u_email_retry2';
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

  -- Serialize with 048, 049 and 052 (their locks first, same order), then with a concurrent run.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_preapprove', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_rearm', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_retry', 0));
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.t422u_email_retry2', 0));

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

  IF EXISTS (SELECT 1 FROM outbox.t422u_email_retry2_runs) THEN
    -- already_done: this function's two drafts are still unconsumed, approved, with enough TTL,
    -- and email is on. Nothing changes.
    SELECT pg_catalog.count(*) INTO v_n
    FROM outbox.test_window_slots t
    JOIN outbox.items i ON i.id = t.draft_id
    WHERE t.slot IN (2, 3)
      AND t.consumed_at IS NULL
      AND t.content_sha256 = i.content_sha256
      AND i.created_by = v_creator
      AND i.channel = 'email'
      AND i.state = 'approved'
      AND i.approval_path = 'owner_card'
      AND i.approved_expires_at > pg_catalog.now() + v_fresh;
    IF v_n = 2 AND EXISTS (SELECT 1 FROM outbox.control c WHERE c.channel = 'email' AND c.enabled) THEN
      RETURN QUERY SELECT true, 'already_done'::text;
      RETURN;
    END IF;
    -- Once only. A third attempt needs a new migration.
    RAISE EXCEPTION 'retry_exhausted';
  END IF;

  -- F3: never open the window while a post-send notice is queued. Nothing is written and no run
  -- is recorded, so the reviewed order can drain the notice and run migrate once more.
  IF EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued') THEN
    RETURN QUERY SELECT false, 'notice_queued'::text;
    RETURN;
  END IF;

  -- Eligibility: exactly the live R101 shape, else nothing is written.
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
  FOREACH v_slot IN ARRAY ARRAY[2, 3]::smallint[] LOOP
    v_old := CASE WHEN v_slot = 2 THEN v_old2 ELSE v_old3 END;
    v_kind := CASE WHEN v_slot = 2 THEN 'email_new' ELSE 'email_reply' END;
    v_mode := CASE WHEN v_slot = 2 THEN 'new' ELSE 'reply' END;
    v_thread := CASE WHEN v_slot = 2 THEN NULL ELSE 2 END;
    IF v_old.draft_id IS NULL
       OR v_old.channel <> 'email' OR v_old.kind <> v_kind
       OR v_old.recipient_kind <> 'email' OR v_old.recipient_value <> v_to
       OR v_old.email_mode IS DISTINCT FROM v_mode
       OR v_old.thread_of IS DISTINCT FROM v_thread THEN
      RAISE EXCEPTION 'retry_not_eligible';
    END IF;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old.draft_id;
    IF NOT FOUND
       OR v_item.channel <> 'email' OR v_item.kind <> v_kind
       OR v_item.sent_at IS NOT NULL OR v_item.raw_mime IS NOT NULL
       OR v_item.content_sha256 IS DISTINCT FROM v_old.content_sha256
       OR v_item.target -> 'to' IS DISTINCT FROM pg_catalog.jsonb_build_array(v_to)
       OR COALESCE(v_item.target -> 'cc', '[]'::jsonb) <> '[]'::jsonb
       OR v_item.target ? 'bcc' THEN
      RAISE EXCEPTION 'retry_not_eligible';
    END IF;
    -- Neither ever reached the provider: no ack, no unknown, no link, no move to sent/unknown.
    IF EXISTS (SELECT 1 FROM send_audit.events ev
               WHERE ev.draft_id = v_item.id
                 AND (ev.event IN ('provider_ack', 'unknown', 'linked') OR ev.to_state IN ('sent', 'unknown'))) THEN
      RAISE EXCEPTION 'retry_not_eligible';
    END IF;
    IF v_slot = 2 THEN
      -- Slot 2: consumed by a claim, then failed by the dispatcher's failTrip(auth_failed) before
      -- any render: outbox_mark_failed's 'failed' event, sending -> failed, code auth_failed.
      IF v_old.consumed_at IS NULL
         OR v_item.state <> 'failed' OR v_item.result_code IS DISTINCT FROM 'auth_failed'
         OR NOT EXISTS (SELECT 1 FROM send_audit.events ev
                        WHERE ev.draft_id = v_item.id AND ev.event = 'claimed'
                          AND ev.from_state = 'approved' AND ev.to_state = 'sending')
         OR NOT EXISTS (SELECT 1 FROM send_audit.events ev
                        WHERE ev.draft_id = v_item.id AND ev.event = 'failed'
                          AND ev.actor = 'dispatcher' AND ev.actor_class = 'dispatcher'
                          AND ev.from_state = 'sending' AND ev.to_state = 'failed'
                          AND ev.detail ->> 'code' = 'auth_failed') THEN
        RAISE EXCEPTION 'retry_not_eligible';
      END IF;
    ELSE
      -- Slot 3: never consumed or claimed, and no longer claimable (approved TTL elapsed, or
      -- already expired / cancelled). A still-claimable approved row refuses.
      IF v_old.consumed_at IS NOT NULL OR NOT outbox._test_slot_unclaimable(v_item.id) THEN
        RAISE EXCEPTION 'retry_not_eligible';
      END IF;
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

  -- Archive both rows (the item state as it is now), cancel slot 3's old item if it is still
  -- approved, then remove both rows (slot 3 first: it references slot 2).
  FOREACH v_slot IN ARRAY ARRAY[3, 2]::smallint[] LOOP
    v_old := CASE WHEN v_slot = 2 THEN v_old2 ELSE v_old3 END;
    SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old.draft_id FOR UPDATE;
    INSERT INTO outbox.test_window_slot_retired (slot, approval_id, channel, kind, recipient_kind, recipient_value,
                                                 email_mode, body, thread_of, draft_id, content_sha256, bound_at,
                                                 consumed_at, old_item_state, old_result_code, actor, reason)
    VALUES (v_old.slot, v_old.approval_id, v_old.channel, v_old.kind, v_old.recipient_kind, v_old.recipient_value,
            v_old.email_mode, v_old.body, v_old.thread_of, v_old.draft_id, v_old.content_sha256, v_old.bound_at,
            v_old.consumed_at, v_item.state, v_item.result_code, p_actor, v_reason);
    IF v_item.state = 'approved' THEN
      SELECT c.ok, c.code INTO v_cancel
      FROM outbox._cancel(v_item.id, p_actor, outbox._caller_class(), 'cancelled', false, v_reason,
                          pg_catalog.jsonb_build_object('via', 'migrate_hook', 'reason', v_reason,
                                                        'slot', v_slot)) c;
      IF NOT v_cancel.ok THEN
        RAISE EXCEPTION 'cancel_failed';
      END IF;
    END IF;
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

  -- Two fresh hash-bound email drafts, pre-approved exactly as 052 / 049 do for slots 2 and 3.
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
            't422u-email-retry2-slot-' || v_slot::text || '-' || pg_catalog.gen_random_uuid()::text,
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

  INSERT INTO outbox.t422u_email_retry2_runs (actor, verified_by, reason)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), v_reason);

  RETURN QUERY SELECT true, 'retried2'::text;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_t422u_email_retry2(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_t422u_email_retry2(text, text) TO context_migrator, context_owner;

RESET ROLE;
