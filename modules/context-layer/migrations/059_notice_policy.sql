-- BUI-28 M4 (Security Reviewer SA-RPT-118 s5.2, review 114-r2): the post-send "sent as you" notice is no
-- longer required, so a card-approved send no longer waits for one. Forward-only; 058 and earlier
-- are not edited. Applied by the same migrate as 058.
--
-- Authority (recorded as verified_by in outbox.notice_policy_changes, below), primary: Context Owner,
-- primary bot chat question card (Security Reviewer SA-RPT-118 s8 question), 11 Dec 2026 10:27:23 GMT:
-- "Yes, send without the notice". The question: "Can approved emails and WhatsApp messages go out
-- without waiting for the 'sent as you' notice?", with the context that the tap to approve, the
-- 2-minute hold and the 5-a-day limit all stay in place.
-- Background: Context Owner, chat t336u, 2 Dec 2026 14:47:10 GMT: "Why do I keep getting emails saying
-- an email or WhatsApp message was sent as you. Can we disable that please!" (#106 set
-- APPROVAL_NOTICE_ENABLED=false on context-approval; SA-RPT-108 L45 records the accepted residual:
-- no notice email).
--
-- Why: since #106 the mailer no-ops, but outbox_claim (055) still queued one send_notices row per R
-- send and then skipped every owner_card row while any notice was queued (notice_unsent). The
-- notice queued by the last test send (about 2 Dec 15:51 GMT) has stayed queued since, the daily
-- retention job logs approval.notice.stale, and no card-approved send can be claimed. The approval
-- service's env flag lives in another service, so SQL gets its own source of truth.
--
-- What this file does, in this migration's own transaction:
--   1. outbox.notice_policy: one row (singleton), required boolean, changed_at. Seeded
--      required = false. UPDATE, DELETE and TRUNCATE are refused for everyone (the 046
--      test_window guard style): a change is a new migration. A missing row reads as required
--      (fail closed: the 055 behaviour).
--      outbox.notice_policy_changes: append-only (required, verified_by with the 046 CHECK, actor,
--      changed_at), same guards; one seed row quoting the owner's 11 Dec 10:27:23 GMT answer (background t336u). No login role gets a table privilege.
--   2. outbox._notice_required() (owner-only helper) and outbox_notice_policy_get() (SECURITY
--      DEFINER, read-only, EXECUTE context_approval only: approval-serve logs a mismatch between
--      APPROVAL_NOTICE_ENABLED and the policy at start; log only, no behaviour change).
--   3. outbox.send_notices: state may also be 'retired', with retired_at and retired_code
--      (bui28_notice_disabled only); the update guard allows queued -> retired with both set, and
--      keeps queued -> sent / unconfirmed with both NULL. Nothing is deleted. Every row queued now
--      is retired here, with one notice_retired audit event each (notice id and code only).
--      send_audit.events accepts 'notice_retired'. One approval_gate audit event records the policy
--      (gate notice_policy, required false; codes only).
--   4. outbox_claim (same signature, owner, grants): 055's body with only the notice parts
--      changed. v_notice := outbox._notice_required() once per claim. When it is true every
--      predicate is 055's (the owner_card notice gate, notice_unsent, the notice INSERT). When it
--      is false the claim neither gates on queued notices nor queues one, and the R
--      approval_consumed audit detail carries notice = not_required. Hold, r_daily_cap, kill
--      switch, hash, class A gate, the approval for this digest, the test window check and the
--      send caps are unchanged (internal/outboxfit/bui28_m4_test.go diffs the body against 055).
--   5. outbox_approval_orphans (same signature and grant): r_consumed_without_notice no longer
--      counts an R consumption whose approval_consumed event says notice = not_required.
--      outbox_notice_backlog (same signature and grant): counts nothing while the policy is not
--      required, and never counts a retired row (only 'queued' ever counted).
--
-- NOT touched: the mailer, outbox_notice_pending, outbox_notice_mark_unconfirmed, the hold,
-- r_daily_cap, outbox.limits, the gates, the control rows, approvals, the R/P functions, the test
-- window and its hooks. No env var, Terraform, GCE metadata key or secret.
--
-- NEW GRANTS: context_approval : EXECUTE outbox_notice_policy_get(). Nothing else.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. The policy and its record ----------------------------------------------------------------------
CREATE FUNCTION outbox.notice_policy_immutable() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  RAISE EXCEPTION 'notice_policy_immutable';
END
$$;

CREATE TABLE outbox.notice_policy (
  singleton  boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  required   boolean NOT NULL,
  changed_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO outbox.notice_policy (singleton, required) VALUES (true, false);
CREATE TRIGGER notice_policy_no_update BEFORE UPDATE OR DELETE ON outbox.notice_policy
  FOR EACH ROW EXECUTE FUNCTION outbox.notice_policy_immutable();
CREATE TRIGGER notice_policy_no_truncate BEFORE TRUNCATE ON outbox.notice_policy
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.notice_policy_immutable();
REVOKE ALL ON TABLE outbox.notice_policy FROM PUBLIC;

CREATE TABLE outbox.notice_policy_changes (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  required    boolean NOT NULL,
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  changed_at  timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER notice_policy_changes_no_update BEFORE UPDATE OR DELETE ON outbox.notice_policy_changes
  FOR EACH ROW EXECUTE FUNCTION outbox.notice_policy_immutable();
CREATE TRIGGER notice_policy_changes_no_truncate BEFORE TRUNCATE ON outbox.notice_policy_changes
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.notice_policy_immutable();
REVOKE ALL ON TABLE outbox.notice_policy_changes FROM PUBLIC;
INSERT INTO outbox.notice_policy_changes (required, verified_by, actor)
VALUES (false, 'Context Owner, primary bot chat question card 11 Dec 2026 10:27:23 GMT: Yes, send without the notice (BUI-28 M4, SA-RPT-118 s8; background t336u 2 Dec 14:47:10 GMT)',
        'migration');

-- 2. Readers ------------------------------------------------------------------------------------------
-- Fail closed: a missing row is required (the 055 behaviour).
CREATE FUNCTION outbox._notice_required() RETURNS boolean LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT COALESCE((SELECT p.required FROM outbox.notice_policy p WHERE p.singleton), true)
$$;
REVOKE ALL ON FUNCTION outbox._notice_required() FROM PUBLIC;

CREATE FUNCTION outbox.outbox_notice_policy_get()
RETURNS TABLE (required boolean, changed_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT outbox._notice_required(), (SELECT p.changed_at FROM outbox.notice_policy p WHERE p.singleton)
$$;
REVOKE ALL ON FUNCTION outbox.outbox_notice_policy_get() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_notice_policy_get() TO context_approval;

-- 3. Retire the queued notices (record, never delete) ---------------------------------------------------
ALTER TABLE send_audit.events DROP CONSTRAINT events_event_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_event_check
  CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked', 'unknown', 'failed',
                   'cancelled', 'expired', 'kill_switch', 'policy_denied',
                   'approval_requested', 'approval_consumed', 'approval_gate', 'passkey_enrol_token', 'passkey_enrolled', 'passkey_revoked',
                   'notice_sent', 'notice_selftest_claimed', 'notice_selftest_sent', 'notice_selftest_failed',
                   'notice_selftest_retry_allowed', 'notice_selftest_unconfirmed', 'notice_unconfirmed',
                   'notice_retired'));

ALTER TABLE outbox.send_notices
  ADD COLUMN retired_at timestamptz,
  ADD COLUMN retired_code text CHECK (retired_code IN ('bui28_notice_disabled'));
ALTER TABLE outbox.send_notices DROP CONSTRAINT send_notices_state_check;
ALTER TABLE outbox.send_notices ADD CONSTRAINT send_notices_state_check
  CHECK (state IN ('queued', 'sent', 'unconfirmed', 'retired'));
ALTER TABLE outbox.send_notices ADD CONSTRAINT send_notices_retired_check
  CHECK ((state = 'retired') = (retired_code IS NOT NULL) AND (retired_code IS NULL) = (retired_at IS NULL));

CREATE OR REPLACE FUNCTION outbox.send_notices_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF OLD.state <> 'queued' OR NEW.id <> OLD.id OR NEW.draft_id <> OLD.draft_id
     OR NEW.channel <> OLD.channel OR NEW.hash_prefix <> OLD.hash_prefix OR NEW.queued_at <> OLD.queued_at THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  IF NEW.state IN ('sent', 'unconfirmed') AND NEW.retired_at IS NULL AND NEW.retired_code IS NULL THEN
    RETURN NEW;
  END IF;
  IF NEW.state = 'retired' AND NEW.retired_at IS NOT NULL AND NEW.retired_code IS NOT NULL AND NEW.sent_at IS NULL THEN
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'immutable_column';
END
$$;

DO $$
DECLARE
  n record;
BEGIN
  FOR n IN
    UPDATE outbox.send_notices q SET state = 'retired', retired_at = pg_catalog.now(), retired_code = 'bui28_notice_disabled'
    WHERE q.state = 'queued'
    RETURNING q.id, q.draft_id, q.channel
  LOOP
    PERFORM send_audit.audit_append(n.draft_id, 'migration', outbox._caller_class(), 'notice_retired', NULL, NULL, n.channel,
                                    (SELECT i.risk_class FROM outbox.items i WHERE i.id = n.draft_id),
                                    (SELECT i.content_sha256 FROM outbox.items i WHERE i.id = n.draft_id),
                                    pg_catalog.jsonb_build_object('notice', n.id::text, 'code', 'bui28_notice_disabled'));
  END LOOP;
  PERFORM send_audit.audit_append(NULL, 'migration', outbox._caller_class(), 'approval_gate', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('gate', 'notice_policy', 'required', false,
                                                                'reason', 'bui28_notice_disabled', 'via', 'migration'));
END
$$;

-- 4. Claim (055's body; only the notice parts change) --------------------------------------------------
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
  v_notice boolean;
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
  v_notice := outbox._notice_required();
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
    AND i.kind <> 'approval_preview'
    AND NOT (i.approval_path = 'owner_card' AND EXISTS (SELECT 1 FROM outbox.approvals h
                                                         WHERE h.draft_id = i.id AND h.hold_until > pg_catalog.now()))
    AND NOT (i.approval_path = 'owner_card' AND v_notice AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued'))
  ORDER BY i.approved_at, i.created_at
  LIMIT 1 FOR UPDATE SKIP LOCKED;
  IF NOT FOUND THEN
    IF v_notice AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued')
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
  -- Class A and class F (which requires class-A recipients) both require the class_a gate open now.
  IF v.risk_class IN ('A', 'F') AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'class_a_gate_closed');
    RETURN QUERY SELECT 'class_a_gate_closed', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  v_tcode := outbox._test_window_check(v);
  IF v_tcode IS NOT NULL THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', v_tcode);
    RETURN QUERY SELECT v_tcode, 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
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
      WHEN ap.evidence_type = 'R' AND v.risk_class NOT IN ('A', 'F') THEN 'class_a_only'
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
  -- MS-08c / 08c-C4: at most 3 attachment-bearing email sends per Europe/London day.
  IF v.channel = 'email' AND v.risk_class = 'F' THEN
    IF (SELECT pg_catalog.count(*) FROM outbox.items i2
        WHERE i2.channel = 'email' AND i2.risk_class = 'F'
          AND i2.claimed_at >= outbox._london_day_start()) >= 3 THEN
      RETURN QUERY SELECT 'rate_limited'::text,
                          GREATEST(1, pg_catalog.ceil(extract(epoch FROM (outbox._london_day_start() + interval '1 day' - pg_catalog.now())))::integer),
                          NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text;
      RETURN;
    END IF;
  END IF;
  UPDATE outbox.items i
  SET state = 'sending', provider_id = COALESCE(i.provider_id, p_provider_id), claimed_at = pg_catalog.clock_timestamp(),
      lease_until = pg_catalog.clock_timestamp() + pg_catalog.make_interval(secs => p_lease_seconds),
      attempts = i.attempts + 1
  WHERE i.id = v.id;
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
    UPDATE outbox.approvals a SET consumed_at = pg_catalog.now() WHERE a.id = ap.id AND a.consumed_at IS NULL;
    UPDATE outbox.approval_requests r SET state = 'consumed' WHERE r.id = ap.request_id AND r.state = 'approved';
    IF ap.evidence_type = 'R' AND v_notice THEN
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
                                                                  'chash', pg_catalog.left(ap.content_hash, 16))
                                    || CASE WHEN ap.evidence_type = 'R' AND NOT v_notice
                                            THEN pg_catalog.jsonb_build_object('notice', 'not_required')
                                            ELSE '{}'::jsonb END);
  END IF;
  RETURN QUERY SELECT 'ok', 0, v.id, v.kind, v.risk_class, v.target, v.payload, v.ref_document_id, v.raw_mime,
                      v.content_sha256, COALESCE(v.provider_id, p_provider_id);
END
$$;

-- 5. The retention job's checks ---------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_approval_orphans()
RETURNS TABLE (kind text, n bigint)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT 'approval_without_request'::text, pg_catalog.count(*) FROM outbox.approvals a
   WHERE NOT EXISTS (SELECT 1 FROM outbox.approval_requests r
                     WHERE r.id = a.request_id AND r.draft_id = a.draft_id AND r.content_hash = a.content_hash
                       AND r.nonce_hash = a.nonce_hash AND r.draft_digest = a.draft_digest
                       AND r.method = a.evidence_type AND r.state IN ('approved', 'consumed'))
  UNION ALL
  SELECT 'approved_row_without_approval', pg_catalog.count(*) FROM outbox.items i
   WHERE i.approval_path IN ('owner_passkey', 'owner_card')
     AND NOT EXISTS (SELECT 1 FROM outbox.approvals a WHERE a.draft_id = i.id AND a.draft_digest = i.content_sha256
                       AND a.evidence_type = CASE i.approval_path WHEN 'owner_passkey' THEN 'P' ELSE 'R' END)
  UNION ALL
  SELECT 'approval_without_audit', pg_catalog.count(*) FROM outbox.approvals a
   WHERE NOT EXISTS (SELECT 1 FROM send_audit.events e
                     WHERE e.draft_id = a.draft_id AND e.event = 'approved' AND e.detail ->> 'req' = a.request_id::text)
  UNION ALL
  SELECT 'consumed_without_audit', pg_catalog.count(*) FROM outbox.approvals a
   WHERE a.consumed_at IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM send_audit.events e
                     WHERE e.draft_id = a.draft_id AND e.event = 'approval_consumed' AND e.detail ->> 'req' = a.request_id::text)
  UNION ALL
  SELECT 'r_consumed_without_notice', pg_catalog.count(*) FROM outbox.approvals a
   WHERE a.evidence_type = 'R' AND a.consumed_at IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM outbox.send_notices n WHERE n.draft_id = a.draft_id)
     AND NOT EXISTS (SELECT 1 FROM send_audit.events e
                     WHERE e.draft_id = a.draft_id AND e.event = 'approval_consumed'
                       AND e.detail ->> 'req' = a.request_id::text AND e.detail ->> 'notice' = 'not_required')
$$;

CREATE OR REPLACE FUNCTION outbox.outbox_notice_backlog() RETURNS bigint
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT CASE WHEN outbox._notice_required()
    THEN (SELECT pg_catalog.count(*) FROM outbox.send_notices n
          WHERE n.state = 'queued' AND n.queued_at < pg_catalog.now() - interval '15 minutes')
    ELSE 0::bigint END
$$;

-- Nothing is queued after this file, and the policy reads as not required.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued') THEN
    RAISE EXCEPTION 'notice_still_queued';
  END IF;
  IF outbox._notice_required() THEN
    RAISE EXCEPTION 'notice_policy_still_required';
  END IF;
END
$$;

RESET ROLE;
