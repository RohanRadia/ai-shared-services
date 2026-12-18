-- Round 84 (t422u, Security Reviewer r83-r1): the test-window recipient allowlist, three hash-bound send
-- slots, self-chat approval made unreachable in SQL, and a migrator-only, flag-gated class A open
-- for allowlisted recipients. Forward-only; 045 and earlier are not edited.
--
-- NOTHING in this file sends a message, enables a channel, opens the R gate, opens the class A
-- gate, inserts an approval, or changes outbox.limits (r_daily_cap 5, r_hold_seconds 120 stay).
-- Applying it only adds stricter gates. The class A gate opens only through an explicit call of
-- outbox_class_a_gate_open_allowlist, which the migrate job makes only when
-- CLASS_A_ALLOWLIST_OPEN is exactly "true" with a valid CLASS_A_ALLOWLIST_OPEN_VERIFIED_BY
-- (cmd/context/classa_allowlist.go, off by default and unset in Terraform).
--
-- 1. Test window (outbox.test_window, one row, seeded ENFORCED). While enforced, outbox_claim
--    refuses any row whose every recipient is not an exact (kind, value) row of
--    outbox.test_allowlist, and any row that is not bound to an unconsumed test-window slot
--    with the same content hash and an Option R (owner_card) approval. A missing row counts as
--    enforced. No function changes it and its guard refuses UPDATE, DELETE and TRUNCATE: ending
--    the window is a new migration.
-- 2. Allowlist (outbox.test_allowlist), seeded with exactly two rows, each under its own
--    approval row (outbox.test_window_approvals, verified_by "Engineering Lead chat t422u, 1 Dec 2026
--    10:21 Europe/London"):
--      whatsapp_lid 10000000000000@lid   (1:1 only; a LID, not a phone JID, no E.164)
--      email        owner-alerts@example.com
--    Exact equality only: no trim, no case fold, no display name, no list. Widening is
--    outbox_test_allowlist_add (context_migrator and context_owner only), which writes a NEW
--    approval row with verified_by in the same transaction. A plain INSERT by any login role
--    fails (no table privilege), and the guard trigger refuses an insert whose approval row was
--    not written in the same transaction or is already used; UPDATE, DELETE and TRUNCATE are
--    refused for everyone.
-- 3. Slots (outbox.test_window_slots), exactly three, unbound:
--      1 whatsapp message      to the LID above, payload exactly {"text": "Test from the owner's assistant, please ignore"}
--      2 email    email_new    mode new,   To exactly [the Gmail address], no Cc, no Bcc
--      3 email    email_reply  mode reply, To exactly [the Gmail address], no Cc, no Bcc,
--                              In-Reply-To set and References naming slot 2's Message-ID
--    An AFTER INSERT trigger on outbox.items binds the first matching unbound slot, once, to the
--    new draft's id and content hash. A bound slot cannot be rebound or edited; outbox_claim
--    consumes it in the claim transaction. A slot is NOT an approval: the per-message R card
--    tap, the 120 s hold, the post-send notice, the kill switch and r_daily_cap all still apply
--    (claim checks them as before), and a slot send counts toward r_daily_cap like any R send.
-- 4. outbox_claim (replaced, same signature, owner and grants): 038 plus the test-window check
--    after the class A gate. Refusals cancel the row (policy_denied) with not_allowlisted,
--    test_slot_missing, test_slot_consumed, test_slot_hash or test_slot_needs_r.
-- 5. Self-chat approval is unreachable in SQL: EXECUTE on outbox_approve_selfchat and
--    outbox_reject_selfchat is revoked from context_dispatcher (and PUBLIC). The functions are
--    kept; nothing grants them back. SELFCHAT_APPROVAL_ENABLED stays off as a second layer.
-- 6. outbox_class_a_gate_open_allowlist(actor, verified_by): context_migrator (and
--    context_owner) only, session user checked. Opens the existing class_a gate with reason
--    test_allowlist_open when the test window is enforced and the allowlist is not empty,
--    after the audit chain verifies (as outbox_class_a_gate_set does); already open is ok with
--    reason already_open and changes nothing. Recorded in outbox.class_a_gate_opens (actor,
--    verified_by) and audited (kill_switch, codes only). outbox_class_a_gate_set is unchanged
--    and context_migrator gets no EXECUTE on it.
--
-- NEW GRANTS (every one in this file; functions in schema outbox, no table privilege):
--   context_dispatcher : EXECUTE outbox_test_window_enforced, outbox_test_allowlist_has
--   context_migrator   : EXECUTE outbox_test_allowlist_add, outbox_class_a_gate_open_allowlist
--   context_owner      : EXECUTE outbox_test_allowlist_add, outbox_class_a_gate_open_allowlist
-- REVOKED: EXECUTE outbox_approve_selfchat, outbox_reject_selfchat FROM context_dispatcher, PUBLIC.

SET LOCAL ROLE context_outbox_owner;
-- Belt and braces (025, 036, 041): no new function is executable by PUBLIC.
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 0. Shared guards -------------------------------------------------------------------------------
CREATE FUNCTION outbox.test_window_immutable() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  RAISE EXCEPTION 'test_window_immutable';
END
$$;

-- 1. The window ----------------------------------------------------------------------------------
CREATE TABLE outbox.test_window (
  singleton  boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  enforced   boolean NOT NULL,
  changed_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO outbox.test_window (singleton, enforced) VALUES (true, true);
CREATE TRIGGER test_window_no_update BEFORE UPDATE OR DELETE ON outbox.test_window
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER test_window_no_truncate BEFORE TRUNCATE ON outbox.test_window
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- Fail closed: a missing row is enforced.
CREATE FUNCTION outbox._test_window_enforced() RETURNS boolean LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT COALESCE((SELECT w.enforced FROM outbox.test_window w WHERE w.singleton), true)
$$;

-- 2. Approvals and the allowlist -------------------------------------------------------------------
CREATE TABLE outbox.test_window_approvals (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  purpose     text NOT NULL CHECK (purpose IN ('allowlist', 'slots')),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  origin      text NOT NULL CHECK (origin IN ('migration', 'function')),
  approved_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER test_window_approvals_no_update BEFORE UPDATE OR DELETE ON outbox.test_window_approvals
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER test_window_approvals_no_truncate BEFORE TRUNCATE ON outbox.test_window_approvals
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- An approval row written by this transaction (xmin is the inserting transaction's id).
CREATE FUNCTION outbox._test_window_approval_fresh(p_id bigint) RETURNS boolean LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT EXISTS (SELECT 1 FROM outbox.test_window_approvals a
                 WHERE a.id = p_id AND a.xmin::text::bigint = pg_catalog.txid_current() % 4294967296)
$$;

CREATE TABLE outbox.test_allowlist (
  kind        text NOT NULL CHECK (kind IN ('whatsapp_lid', 'whatsapp_jid', 'email')),
  value       text NOT NULL,
  approval_id bigint NOT NULL UNIQUE REFERENCES outbox.test_window_approvals (id),
  added_at    timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (kind, value),
  -- Exact, canonical shapes only. A display name, a list, upper case or white space cannot fit.
  CHECK ((kind = 'whatsapp_lid' AND value ~ '^[1-9][0-9]{0,19}@lid$')
      OR (kind = 'whatsapp_jid' AND value ~ '^[1-9][0-9]{6,14}@s\.whatsapp\.net$')
      OR (kind = 'email' AND value ~ '^[a-z0-9._+-]{1,64}@[a-z0-9-]{1,63}(\.[a-z0-9-]{1,63})+$'))
);

CREATE FUNCTION outbox.test_allowlist_insert_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM outbox.test_window_approvals a WHERE a.id = NEW.approval_id AND a.purpose = 'allowlist')
     OR NOT outbox._test_window_approval_fresh(NEW.approval_id) THEN
    RAISE EXCEPTION 'approval_required';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER test_allowlist_insert_guard BEFORE INSERT ON outbox.test_allowlist
  FOR EACH ROW EXECUTE FUNCTION outbox.test_allowlist_insert_guard();
CREATE TRIGGER test_allowlist_no_update BEFORE UPDATE OR DELETE ON outbox.test_allowlist
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER test_allowlist_no_truncate BEFORE TRUNCATE ON outbox.test_allowlist
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- The seed: one approval row per recipient. Nothing else.
WITH a AS (
  INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
  VALUES ('allowlist', 'Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London', 'migration', 'migration')
  RETURNING id)
INSERT INTO outbox.test_allowlist (kind, value, approval_id) SELECT 'whatsapp_lid', '10000000000000@lid', a.id FROM a;
WITH a AS (
  INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
  VALUES ('allowlist', 'Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London', 'migration', 'migration')
  RETURNING id)
INSERT INTO outbox.test_allowlist (kind, value, approval_id) SELECT 'email', 'owner-alerts@example.com', a.id FROM a;

CREATE FUNCTION outbox._test_allowlisted(p_kind text, p_value text) RETURNS boolean LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT p_kind IS NOT NULL AND p_value IS NOT NULL
     AND EXISTS (SELECT 1 FROM outbox.test_allowlist l WHERE l.kind = p_kind AND l.value = p_value)
$$;

-- Every recipient of a stored target is an exact allowlist row. WhatsApp: a 1:1 message or reply
-- whose chat_jid and handle are the same allowlisted JID/LID of the stated kind; a group, a
-- reaction, the owner's own chat or anything else is false. Email: To (non-empty) and Cc are
-- arrays of allowlisted addresses and there is no Bcc.
CREATE FUNCTION outbox._test_allowlist_target_ok(p_channel text, p_kind text, p_target jsonb) RETURNS boolean
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_jid text;
  v_hk text;
  v_n integer;
BEGIN
  IF p_target IS NULL OR pg_catalog.jsonb_typeof(p_target) <> 'object' THEN
    RETURN false;
  END IF;
  IF p_channel = 'whatsapp' THEN
    IF p_kind NOT IN ('message', 'reply') OR (p_target -> 'is_group') IS DISTINCT FROM 'false'::jsonb THEN
      RETURN false;
    END IF;
    v_jid := p_target ->> 'chat_jid';
    v_hk := p_target ->> 'handle_kind';
    IF v_jid IS NULL OR (p_target ->> 'handle') IS DISTINCT FROM v_jid
       OR NOT ((v_hk = 'whatsapp_lid' AND v_jid LIKE '%@lid') OR (v_hk = 'whatsapp_jid' AND v_jid LIKE '%@s.whatsapp.net'))
       OR outbox._is_self('whatsapp', p_target) THEN
      RETURN false;
    END IF;
    RETURN outbox._test_allowlisted(v_hk, v_jid);
  ELSIF p_channel = 'email' THEN
    IF pg_catalog.jsonb_typeof(p_target -> 'to') IS DISTINCT FROM 'array'
       OR pg_catalog.jsonb_array_length(p_target -> 'to') = 0
       OR (p_target ? 'cc' AND pg_catalog.jsonb_typeof(p_target -> 'cc') IS DISTINCT FROM 'array')
       OR p_target ? 'bcc' THEN
      RETURN false;
    END IF;
    SELECT pg_catalog.count(*) INTO v_n
    FROM pg_catalog.jsonb_array_elements(p_target -> 'to' || COALESCE(p_target -> 'cc', '[]'::jsonb)) r (a)
    WHERE pg_catalog.jsonb_typeof(r.a) <> 'string' OR NOT outbox._test_allowlisted('email', r.a #>> '{}');
    RETURN v_n = 0;
  END IF;
  RETURN false;
END
$$;

-- The dispatchers' own (Go) checks ask these two; the claim does not depend on them.
CREATE FUNCTION outbox.outbox_test_window_enforced() RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT outbox._test_window_enforced() $$;

CREATE FUNCTION outbox.outbox_test_allowlist_has(p_kind text, p_value text) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$ SELECT outbox._test_allowlisted(p_kind, p_value) $$;

-- Widening: one new approval row (verified_by) and one allowlist row, in one transaction.
-- ok=false reason already_present when the exact row exists (nothing is written).
CREATE FUNCTION outbox.outbox_test_allowlist_add(p_kind text, p_value text, p_actor text, p_verified_by text)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_id bigint;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF session_user NOT IN ('context_migrator', 'context_owner') THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;
  IF p_kind IS NULL OR p_kind NOT IN ('whatsapp_lid', 'whatsapp_jid', 'email') OR p_value IS NULL THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF outbox._test_allowlisted(p_kind, p_value) THEN
    RETURN QUERY SELECT false, 'already_present'::text;
    RETURN;
  END IF;
  INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
  VALUES ('allowlist', pg_catalog.btrim(p_verified_by), p_actor, 'function') RETURNING id INTO v_id;
  INSERT INTO outbox.test_allowlist (kind, value, approval_id) VALUES (p_kind, p_value, v_id);
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'approval_gate', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('gate', 'test_allowlist', 'kind', p_kind));
  RETURN QUERY SELECT true, 'added'::text;
END
$$;

-- 3. Slots -----------------------------------------------------------------------------------------
CREATE TABLE outbox.test_window_slots (
  slot            smallint PRIMARY KEY CHECK (slot BETWEEN 1 AND 3),
  approval_id     bigint NOT NULL REFERENCES outbox.test_window_approvals (id),
  channel         text NOT NULL CHECK (channel IN ('whatsapp', 'email')),
  kind            text NOT NULL CHECK (kind IN ('message', 'email_new', 'email_reply')),
  recipient_kind  text NOT NULL,
  recipient_value text NOT NULL,
  email_mode      text CHECK (email_mode IN ('new', 'reply')),
  body            text,
  thread_of       smallint REFERENCES outbox.test_window_slots (slot),
  draft_id        uuid UNIQUE,
  content_sha256  text CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
  bound_at        timestamptz,
  consumed_at     timestamptz,
  FOREIGN KEY (recipient_kind, recipient_value) REFERENCES outbox.test_allowlist (kind, value),
  CHECK ((draft_id IS NULL) = (content_sha256 IS NULL) AND (draft_id IS NULL) = (bound_at IS NULL)),
  CHECK (consumed_at IS NULL OR draft_id IS NOT NULL),
  CHECK ((channel = 'whatsapp' AND body IS NOT NULL AND email_mode IS NULL)
      OR (channel = 'email' AND body IS NULL AND email_mode IS NOT NULL))
);

CREATE FUNCTION outbox.test_window_slots_guard() RETURNS trigger LANGUAGE plpgsql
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
  RAISE EXCEPTION 'test_window_immutable';
END
$$;
CREATE TRIGGER test_window_slots_guard BEFORE INSERT OR UPDATE ON outbox.test_window_slots
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_slots_guard();
CREATE TRIGGER test_window_slots_no_delete BEFORE DELETE ON outbox.test_window_slots
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER test_window_slots_no_truncate BEFORE TRUNCATE ON outbox.test_window_slots
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- Exactly three slots under one approval row.
WITH a AS (
  INSERT INTO outbox.test_window_approvals (purpose, verified_by, actor, origin)
  VALUES ('slots', 'Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London', 'migration', 'migration')
  RETURNING id)
INSERT INTO outbox.test_window_slots (slot, approval_id, channel, kind, recipient_kind, recipient_value, email_mode, body, thread_of)
SELECT s.slot, a.id, s.channel, s.kind, s.rk, s.rv, s.mode, s.body, s.thread_of FROM a, (VALUES
  (1::smallint, 'whatsapp', 'message', 'whatsapp_lid', '10000000000000@lid', NULL, 'Test from the owner''s assistant, please ignore', NULL::smallint),
  (2::smallint, 'email', 'email_new', 'email', 'owner-alerts@example.com', 'new', NULL, NULL::smallint),
  (3::smallint, 'email', 'email_reply', 'email', 'owner-alerts@example.com', 'reply', NULL, 2::smallint)
) s (slot, channel, kind, rk, rv, mode, body, thread_of);

-- Does this new draft fit this slot exactly?
CREATE FUNCTION outbox._test_slot_fits(s outbox.test_window_slots, i outbox.items) RETURNS boolean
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
  -- The reply threads onto the mail the parent slot sent: In-Reply-To is set and References
  -- names the parent's write-ahead Message-ID.
  SELECT p.provider_id INTO v_parent FROM outbox.test_window_slots ps JOIN outbox.items p ON p.id = ps.draft_id
  WHERE ps.slot = s.thread_of AND ps.consumed_at IS NOT NULL;
  RETURN v_parent IS NOT NULL AND COALESCE(i.payload ->> 'in_reply_to', '') <> ''
     AND pg_catalog.jsonb_typeof(i.payload -> 'references') = 'array' AND (i.payload -> 'references') ? v_parent;
END
$$;

-- Bind the first matching unbound slot to a new draft, once. Runs inside outbox_create_draft.
CREATE FUNCTION outbox.test_window_bind() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  s outbox.test_window_slots%ROWTYPE;
BEGIN
  FOR s IN SELECT * FROM outbox.test_window_slots t
           WHERE t.draft_id IS NULL AND t.channel = NEW.channel AND t.kind = NEW.kind
           ORDER BY t.slot FOR UPDATE LOOP
    IF outbox._test_slot_fits(s, NEW) THEN
      UPDATE outbox.test_window_slots t
      SET draft_id = NEW.id, content_sha256 = NEW.content_sha256, bound_at = pg_catalog.now()
      WHERE t.slot = s.slot AND t.draft_id IS NULL;
      RETURN NULL;
    END IF;
  END LOOP;
  RETURN NULL;
END
$$;
CREATE TRIGGER items_test_window_bind AFTER INSERT ON outbox.items
  FOR EACH ROW WHEN (NEW.kind <> 'approval_preview') EXECUTE FUNCTION outbox.test_window_bind();

-- The claim-time check. NULL when acceptable (or the window is not enforced), else a code.
CREATE FUNCTION outbox._test_window_check(v outbox.items) RETURNS text LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  s outbox.test_window_slots%ROWTYPE;
BEGIN
  IF NOT outbox._test_window_enforced() THEN
    RETURN NULL;
  END IF;
  IF NOT outbox._test_allowlist_target_ok(v.channel, v.kind, v.target) THEN
    RETURN 'not_allowlisted';
  END IF;
  SELECT t.* INTO s FROM outbox.test_window_slots t WHERE t.draft_id = v.id;
  IF NOT FOUND THEN
    RETURN 'test_slot_missing';
  ELSIF s.consumed_at IS NOT NULL THEN
    RETURN 'test_slot_consumed';
  ELSIF s.content_sha256 <> v.content_sha256 THEN
    RETURN 'test_slot_hash';
  ELSIF v.approval_path IS DISTINCT FROM 'owner_card' THEN
    RETURN 'test_slot_needs_r';
  END IF;
  RETURN NULL;
END
$$;

-- 4. outbox_claim: 038 plus the test-window check and the slot consumption ------------------------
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
  SET state = 'sending', provider_id = p_provider_id, claimed_at = pg_catalog.clock_timestamp(),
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
                                                                  'approval_channel', 'grok_app_link',
                                                                  'req', ap.request_id::text,
                                                                  'jti', pg_catalog.left(ap.nonce_hash, 16),
                                                                  'chash', pg_catalog.left(ap.content_hash, 16)));
  END IF;
  RETURN QUERY SELECT 'ok', 0, v.id, v.kind, v.risk_class, v.target, v.payload, v.ref_document_id, v.raw_mime,
                      v.content_sha256, p_provider_id;
END
$$;

-- The Go-side refusal code (a dispatcher that finds a claimed row outside the allowlist fails it).
INSERT INTO outbox.result_codes (code, kind) VALUES ('not_allowlisted', 'failed');

-- 5. Self-chat approval: unreachable in SQL --------------------------------------------------------
REVOKE EXECUTE ON FUNCTION
  outbox.outbox_approve_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz),
  outbox.outbox_reject_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)
  FROM context_dispatcher, PUBLIC;

-- 6. Class A open for allowlisted recipients (migrate hook) ---------------------------------------
CREATE TABLE outbox.class_a_gate_opens (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  opened_at   timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER class_a_gate_opens_no_update BEFORE UPDATE OR DELETE ON outbox.class_a_gate_opens
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER class_a_gate_opens_no_truncate BEFORE TRUNCATE ON outbox.class_a_gate_opens
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- ok=true reasons: opened, already_open. ok=false reasons (nothing changes): window_not_enforced,
-- allowlist_empty, no_row.
CREATE FUNCTION outbox.outbox_class_a_gate_open_allowlist(p_actor text, p_verified_by text)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_open boolean;
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF session_user NOT IN ('context_migrator', 'context_owner') THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;
  SELECT g.open INTO v_open FROM outbox.policy_gates g WHERE g.gate = 'class_a' FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'no_row'::text;
    RETURN;
  END IF;
  IF v_open THEN
    RETURN QUERY SELECT true, 'already_open'::text;
    RETURN;
  END IF;
  -- Class A for allowlisted recipients only: never while the window is not enforced or empty.
  IF NOT outbox._test_window_enforced() THEN
    RETURN QUERY SELECT false, 'window_not_enforced'::text;
    RETURN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM outbox.test_allowlist) THEN
    RETURN QUERY SELECT false, 'allowlist_empty'::text;
    RETURN;
  END IF;
  -- As strict as outbox_class_a_gate_set: the audit chain verifies against the recorded tip.
  SELECT a.tip_id, a.tip_hash INTO v_tip_id, v_tip_hash FROM send_audit.tip_anchor a WHERE a.singleton;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
  SELECT v.ok INTO v_ok FROM send_audit.audit_verify(v_tip_id, v_tip_hash) v;
  IF NOT v_ok THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;
  UPDATE outbox.policy_gates g
  SET open = true, reason = 'test_allowlist_open', changed_by = p_actor, changed_at = pg_catalog.now()
  WHERE g.gate = 'class_a' AND NOT g.open;
  INSERT INTO outbox.class_a_gate_opens (actor, verified_by, reason)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), 'test_allowlist_open');
  PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'kill_switch', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('gate', 'class_a', 'open', true, 'reason', 'test_allowlist_open',
                                                                'via', 'migrate_hook'));
  RETURN QUERY SELECT true, 'opened'::text;
END
$$;

-- 7. Grants ----------------------------------------------------------------------------------------
REVOKE ALL ON FUNCTION outbox.outbox_test_window_enforced(), outbox.outbox_test_allowlist_has(text, text),
  outbox.outbox_test_allowlist_add(text, text, text, text), outbox.outbox_class_a_gate_open_allowlist(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_test_window_enforced(), outbox.outbox_test_allowlist_has(text, text) TO context_dispatcher;
GRANT EXECUTE ON FUNCTION outbox.outbox_test_allowlist_add(text, text, text, text),
  outbox.outbox_class_a_gate_open_allowlist(text, text) TO context_migrator, context_owner;

RESET ROLE;
