-- BUI-28 r12 (Security Reviewer SA-RPT-128 condition C1 / F-1): a passkey (evidence P) approval can never
-- send a class B, E or G row. The passkey request path (036) accepts class B in SQL, and the claim's
-- class check (061/062) only looked at evidence R, so a P-approved class B draft would have been
-- claimed had P ever been switched on. This closes it at claim: a P approval of any class other
-- than A or F is cancelled class_a_only. Forward-only; 061 and 062 are not edited.
--
-- What this file does, in this migration's own transaction:
--   1. outbox_claim is recreated with 062's body (same signature and result columns, including
--      approved_by and auth_method) plus exactly one arm, placed before the evidence-R class arm:
--        WHEN ap.evidence_type = 'P' AND v.risk_class NOT IN ('A', 'F') THEN 'class_a_only'
--      Everything else (hold, hash, class A gate, test window, owner_self, R gate, r_daily_cap,
--      notice policy, send caps, attachment cap) is unchanged.
--   2. Re-asserts EXECUTE for context_dispatcher only, and that 058 is intact.
--
-- NEW GRANTS: none (context_dispatcher keeps EXECUTE outbox_claim(text, text, integer)).

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Claim: passkey approvals are class A / F only -------------------------------------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer DEFAULT 300)
RETURNS TABLE (code text, retry_after_seconds integer, id uuid, kind text, risk_class text, target jsonb,
               payload jsonb, ref_document_id uuid, raw_mime bytea, content_sha256 text, provider_id text,
               approved_by text, auth_method text)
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
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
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
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
      RETURN;
    END IF;
    RETURN QUERY SELECT 'none', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
    RETURN;
  END IF;
  IF outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'hash_mismatch');
    RETURN QUERY SELECT 'hash_mismatch', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
    RETURN;
  END IF;
  -- Class A and class F (which requires class-A recipients) both require the class_a gate open now.
  IF v.risk_class IN ('A', 'F') AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'class_a_gate_closed');
    RETURN QUERY SELECT 'class_a_gate_closed', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
    RETURN;
  END IF;
  v_tcode := outbox._test_window_check(v);
  IF v_tcode IS NOT NULL THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', v_tcode);
    RETURN QUERY SELECT v_tcode, 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
    RETURN;
  END IF;
  -- 062 (BUI-28 r11b, Security Reviewer ruling b): a row to the owner's own chat is claimed only when it was
  -- approved through approve_with_owner_words (approved_by and the approval's auth_method, below).
  IF outbox._is_self(v.channel, v.target)
     AND (v.approval_path IS DISTINCT FROM 'owner_card' OR v.approved_by IS DISTINCT FROM 'owner_words') THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'recipient_is_self');
    RETURN QUERY SELECT 'recipient_is_self', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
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
      WHEN outbox._is_self(v.channel, v.target)
           AND (ap.evidence_type IS DISTINCT FROM 'R' OR ap.auth_method IS DISTINCT FROM 'owner_words') THEN 'recipient_is_self'
      -- 063 (BUI-28 r12, SA-RPT-128 C1): a passkey (evidence P) approval is class A / F only.
      WHEN ap.evidence_type = 'P' AND v.risk_class NOT IN ('A', 'F') THEN 'class_a_only'
      -- 061 (BUI-28 r11, SA-RPT-127 D1): a class B row passes only on the owner's own words (owner_words);
      -- a card tap or passkey approval of class B (or any R approval of E/G) is still class_a_only.
      WHEN ap.evidence_type = 'R' AND v.risk_class NOT IN ('A', 'F')
           AND NOT (v.risk_class = 'B' AND ap.auth_method = 'owner_words') THEN 'class_a_only'
      WHEN ap.evidence_type = 'R' AND NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false)
        THEN 'r_not_enabled'
      WHEN ap.evidence_type = 'R' AND (SELECT pg_catalog.count(*) FROM outbox.approvals a2
                                       WHERE a2.evidence_type = 'R' AND a2.consumed_at >= outbox._london_day_start())
                                      >= outbox._limit('r_daily_cap') THEN 'r_daily_cap'
      ELSE NULL END;
    IF v_pcode IS NOT NULL THEN
      PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', v_pcode);
      RETURN QUERY SELECT v_pcode, 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
      RETURN;
    END IF;
  END IF;
  SELECT c.allowed, c.cap, c.retry_after_seconds INTO v_allowed, v_cap, v_retry
  FROM outbox.outbox_send_caps_check(v.channel, v.kind) c;
  IF NOT v_allowed THEN
    RETURN QUERY SELECT CASE WHEN v_cap = 'kind_not_enabled' THEN 'kind_not_enabled' ELSE 'rate_limited' END,
                        v_retry, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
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
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text, NULL::text, NULL::text;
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
                      v.content_sha256, COALESCE(v.provider_id, p_provider_id), v.approved_by, ap.auth_method;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_claim(text, text, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_claim(text, text, integer) TO context_dispatcher;

-- 2. Assertions ------------------------------------------------------------------------------------------
DO $$
DECLARE
  v_claim constant regprocedure := 'outbox.outbox_claim(text, text, integer)'::regprocedure;
  v_bad text;
BEGIN
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_dispatcher'
    AND pg_catalog.has_function_privilege(r.oid, v_claim, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'passkey_claim_too_wide: %', v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_dispatcher', v_claim, 'EXECUTE') THEN
    RAISE EXCEPTION 'passkey_claim_not_granted';
  END IF;
  -- 058 intact: no login role may run the token path.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper
    AND pg_catalog.has_function_privilege(r.oid, 'outbox.outbox_approve_token(uuid, text, text)'::regprocedure, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'approve_token_still_executable: %', v_bad;
  END IF;
END
$$;

RESET ROLE;
