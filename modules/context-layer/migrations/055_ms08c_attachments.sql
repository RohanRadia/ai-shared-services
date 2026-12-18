-- Round 106 / MS-08c + inline CID photos: outbound email file attachments and
-- inline photos by reference (Route A only). Forward-only; 054 and earlier are
-- not edited.
--
-- Changes:
--  1. outbox.result_codes: add 'attachment_changed' and 'inline_invalid' ('failed').
--  2. Daily cap: 3 attachment/inline-bearing (class F) email claims per Europe/London
--     day, enforced as a SQL literal in outbox_claim (no outbox.limits row, so
--     TestR84_LimitsUnchanged stays pinned).
--  3. outbox.outbox_store_raw_mime: raise cap from 10 MiB to 20 MiB (20971520 bytes)
--     so base64-encoded attachments stay under Apple's 20 MB ceiling.
--  4. outbox._validate_attachments (owner-only helper) + outbox.outbox_create_draft
--     (redefined from 032): allow risk_class 'F' ONLY for email new/reply/reply_all
--     with 1..3 validated attachment/inline parts (<=5 MiB each, <=10 MiB total,
--     UUID v4 staging_id, allow-listed MIME/disposition, server CID on inline parts);
--     refuse attachments on any non-F row. Audit detail carries counts and total
--     bytes only (never filenames, part hashes, or CIDs).
--  5. Class-A gate/eligibility re-checks and Option R (card tap) support for 'F'
--     (Architect A6 / Security Reviewer 106-r1): outbox_set_class_a_routes,
--     outbox_approval_request_create, _approve_common_check,
--     outbox_approve_card_tap, _selfchat_check, outbox_claim (from 048, plus the
--     3/day attachment send cap), and outbox_claim_refuse_class_a.
--     Token approval (outbox_approve_token / _approve) stays class A only
--     ('owner_approval_required' for F).
--     Class F is approved ONLY via the Option R card (Security Reviewer 102-r1 should-fix):
--     a method P request, a P (passkey) approve, and a self-chat YES on a class F
--     row are refused with 'card_only' in SQL, even if those gates are later on.
--  6. outbox.outbox_notice_pending (from 040): also return stored attachment
--     metadata (payload->'attachments') and body_text ONLY for email class F rows
--     (NULL for plain-text class A and WhatsApp), so the post-send notice shows
--     every attachment/inline and the full escaped body without granting GCS read
--     to context_approval (Security Reviewer S-IAM / S-AC1).
--  7. Single-use live test hook: outbox.ms08c_test_runs + outbox.outbox_ms08c_test
--     (context_migrator and context_owner EXECUTE only, flag-gated by MS08C_TEST=true).
--     Retires consumed+sent slot 3 (from 053 or 054) and inserts a fresh slot 3 for
--     one class F email_new with one inline JPEG and one PDF attachment, enables
--     EMAIL only, never touches slot 1, slot 2, or WhatsApp.
--
-- NEW GRANTS (every one in this file; functions in schema outbox, no table privilege):
--   context_migrator : EXECUTE outbox_ms08c_test(text, text, jsonb)
--   context_owner    : EXECUTE outbox_ms08c_test(text, text, jsonb)
-- RE-GRANTED (same grantee as 040, recreated due to return-column expansion):
--   context_approval : EXECUTE outbox_notice_pending(integer)

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Result codes ----------------------------------------------------------------------------
INSERT INTO outbox.result_codes (code, kind) VALUES
  ('attachment_changed', 'failed'),
  ('inline_invalid', 'failed')
ON CONFLICT (code, kind) DO NOTHING;

-- Widen approvals_auth_method_check and approvals_evidence_combo_check (from 048) to include ms08c_test.
ALTER TABLE outbox.approvals DROP CONSTRAINT approvals_auth_method_check;
ALTER TABLE outbox.approvals DROP CONSTRAINT approvals_evidence_combo_check;
ALTER TABLE outbox.approvals
  ADD CONSTRAINT approvals_auth_method_check
    CHECK (auth_method IN ('webauthn', 'card_tap', 't422u_preapprove', 'ms08c_test')),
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
    );

-- 2. Attachment array validator (owner-only helper) ------------------------------------------
CREATE FUNCTION outbox._validate_attachments(p_parts jsonb)
RETURNS TABLE (part_count integer, total_bytes bigint)
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_el jsonb;
  v_n integer := 0;
  v_total bigint := 0;
  v_size numeric;
  v_gen numeric;
  v_disp text;
  v_mime text;
  v_fn text;
  v_sid text;
  v_sha text;
  v_cid text;
BEGIN
  IF p_parts IS NULL OR pg_catalog.jsonb_typeof(p_parts) <> 'array' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF pg_catalog.jsonb_array_length(p_parts) NOT BETWEEN 1 AND 3 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  FOR v_el IN SELECT e FROM pg_catalog.jsonb_array_elements(p_parts) AS t(e) LOOP
    v_n := v_n + 1;
    IF pg_catalog.jsonb_typeof(v_el) <> 'object' THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.jsonb_object_keys(v_el) AS k(name)
               WHERE k.name NOT IN ('staging_id', 'filename', 'mime', 'size', 'sha256', 'generation', 'disposition', 'cid')) THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    v_sid := v_el ->> 'staging_id';
    IF v_sid IS NULL OR v_sid !~ '^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$' THEN
      RAISE EXCEPTION 'policy_blocked';
    END IF;
    v_fn := v_el ->> 'filename';
    IF v_fn IS NULL OR pg_catalog.octet_length(v_fn) NOT BETWEEN 1 AND 100
       OR v_fn ~ '[/\\\r\n]' OR pg_catalog.strpos(v_fn, '..') > 0 THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    v_disp := v_el ->> 'disposition';
    v_mime := v_el ->> 'mime';
    IF v_disp = 'attachment' THEN
      IF v_mime IS NULL OR v_mime NOT IN ('application/pdf', 'image/jpeg', 'image/png', 'image/webp', 'text/plain', 'text/csv') THEN
        RAISE EXCEPTION 'policy_blocked';
      END IF;
      IF COALESCE(v_el ->> 'cid', '') <> '' THEN
        RAISE EXCEPTION 'invalid_request';
      END IF;
    ELSIF v_disp = 'inline' THEN
      IF v_mime IS NULL OR v_mime NOT IN ('image/jpeg', 'image/png', 'image/gif', 'image/webp') THEN
        RAISE EXCEPTION 'policy_blocked';
      END IF;
      v_cid := v_el ->> 'cid';
      IF v_cid IS NULL OR v_cid !~ '^[0-9a-f]{32}@[a-z0-9-]+(\.[a-z0-9-]+)+$' OR pg_catalog.octet_length(v_cid) > 128 THEN
        RAISE EXCEPTION 'invalid_request';
      END IF;
    ELSE
      RAISE EXCEPTION 'invalid_request';
    END IF;
    IF pg_catalog.jsonb_typeof(v_el -> 'size') <> 'number' THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    v_size := (v_el ->> 'size')::numeric;
    IF v_size <> pg_catalog.trunc(v_size) OR v_size < 1 OR v_size > 5242880 THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    v_total := v_total + v_size::bigint;
    IF v_total > 10485760 THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    v_sha := v_el ->> 'sha256';
    IF v_sha IS NULL OR v_sha !~ '^[0-9a-f]{64}$' THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    IF pg_catalog.jsonb_typeof(v_el -> 'generation') <> 'number' THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
    v_gen := (v_el ->> 'generation')::numeric;
    IF v_gen <> pg_catalog.trunc(v_gen) OR v_gen < 1 THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
  END LOOP;
  RETURN QUERY SELECT v_n, v_total;
END
$$;
REVOKE ALL ON FUNCTION outbox._validate_attachments(jsonb) FROM PUBLIC;

-- 3. outbox_store_raw_mime: raise cap from 10 MiB to 20 MiB (20971520) ----------------------
CREATE OR REPLACE FUNCTION outbox.outbox_store_raw_mime(p_id uuid, p_raw_mime bytea) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_raw_mime IS NULL OR pg_catalog.octet_length(p_raw_mime) > 20971520 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  UPDATE outbox.items i SET raw_mime = p_raw_mime
  WHERE i.id = p_id AND i.state = 'sending' AND i.raw_mime IS NULL AND i.channel = 'email';
  RETURN FOUND;
END
$$;

-- 4. outbox_create_draft (redefined from 032): class F + SQL attachment checks ---------------
CREATE OR REPLACE FUNCTION outbox.outbox_create_draft(
  p_client text, p_idempotency_key text, p_channel text, p_kind text, p_risk_class text,
  p_target jsonb, p_payload jsonb, p_ref_document_id uuid DEFAULT NULL)
RETURNS TABLE (id uuid, replay boolean, state text, content_sha256 text, expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_hash text;
  v_existing outbox.items%ROWTYPE;
  v_pending integer;
  v_recent integer;
  v_oldest timestamptz;
  v_id uuid;
  v_exp timestamptz;
  v_att_count integer := 0;
  v_att_bytes bigint := 0;
  v_detail jsonb;
BEGIN
  PERFORM outbox._check_actor(p_client);
  PERFORM outbox._check_channel(p_channel);
  IF p_idempotency_key IS NULL OR p_idempotency_key !~ '^[A-Za-z0-9_.:-]{1,128}$' THEN
    RAISE EXCEPTION 'invalid_idempotency_key';
  END IF;
  IF p_target IS NULL OR p_payload IS NULL OR pg_catalog.jsonb_typeof(p_target) <> 'object'
     OR pg_catalog.jsonb_typeof(p_payload) <> 'object' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF pg_catalog.octet_length(p_payload::text) > 65536 OR pg_catalog.octet_length(p_target::text) > 16384 THEN
    RAISE EXCEPTION 'payload_too_large';
  END IF;
  -- Class C is not approved. H and I have no owner path in this filing set.
  -- MS-08c: F is allowed ONLY for email new/reply/reply_all carrying 1..3 validated parts.
  IF p_risk_class IS NULL OR p_risk_class NOT IN ('A', 'B', 'E', 'F', 'G') THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;
  IF p_kind IS NULL OR p_kind NOT IN ('message', 'reply', 'reaction', 'email_new', 'email_reply', 'email_reply_all', 'email_forward') THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;
  IF (p_channel = 'email' AND p_kind NOT LIKE 'email\_%') OR (p_channel = 'whatsapp' AND p_kind LIKE 'email\_%')
     OR (p_kind = 'reaction' AND p_channel <> 'whatsapp') THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF p_risk_class = 'F' THEN
    IF p_channel <> 'email' OR p_kind NOT IN ('email_new', 'email_reply', 'email_reply_all') THEN
      RAISE EXCEPTION 'policy_blocked';
    END IF;
    IF NOT (p_payload ? 'attachments') THEN
      RAISE EXCEPTION 'policy_blocked';
    END IF;
    SELECT a.part_count, a.total_bytes INTO v_att_count, v_att_bytes
    FROM outbox._validate_attachments(p_payload -> 'attachments') a;
  ELSE
    IF p_payload ? 'attachments' THEN
      RAISE EXCEPTION 'policy_blocked';
    END IF;
  END IF;
  -- MS-05 AC3: a draft addressed to the owner's own chat is refused.
  IF outbox._is_self(p_channel, p_target) THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;

  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.create', 0));
  v_hash := outbox.content_digest(p_target, p_payload, p_ref_document_id);

  SELECT i.* INTO v_existing FROM outbox.items i WHERE i.created_by = p_client AND i.idempotency_key = p_idempotency_key;
  IF FOUND THEN
    IF v_existing.content_sha256 <> v_hash OR v_existing.channel <> p_channel OR v_existing.kind <> p_kind
       OR v_existing.risk_class <> p_risk_class THEN
      RAISE EXCEPTION 'idempotency_conflict';
    END IF;
    RETURN QUERY SELECT v_existing.id, true, v_existing.state, v_existing.content_sha256, v_existing.expires_at;
    RETURN;
  END IF;

  SELECT pg_catalog.count(*), pg_catalog.min(i.created_at) INTO v_recent, v_oldest FROM outbox.items i
  WHERE i.created_by = p_client AND i.created_at > pg_catalog.now() - interval '1 hour' AND i.kind <> 'approval_preview';
  IF v_recent >= outbox._limit('drafts_per_client_hour') THEN
    RAISE EXCEPTION 'rate_limited' USING DETAIL = 'cap=client_hourly retry_after_seconds='
      || GREATEST(1, pg_catalog.ceil(extract(epoch FROM (v_oldest + interval '1 hour' - pg_catalog.now()))))::integer;
  END IF;

  SELECT pg_catalog.count(*), pg_catalog.min(i.expires_at) INTO v_pending, v_oldest FROM outbox.items i
  WHERE i.state = 'draft' AND i.expires_at > pg_catalog.now() AND i.kind <> 'approval_preview';
  IF v_pending >= outbox._limit('pending_cap') THEN
    RAISE EXCEPTION 'rate_limited' USING DETAIL = 'cap=pending_global retry_after_seconds='
      || GREATEST(1, pg_catalog.ceil(extract(epoch FROM (v_oldest - pg_catalog.now()))))::integer;
  END IF;

  v_exp := pg_catalog.now() + pg_catalog.make_interval(hours => outbox._limit('draft_ttl_hours'));
  INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, ref_document_id,
                            payload, content_sha256, expires_at)
  VALUES (p_channel, p_kind, p_client, p_idempotency_key, p_risk_class, p_target, p_ref_document_id,
          p_payload, v_hash, v_exp)
  RETURNING outbox.items.id INTO v_id;
  v_detail := pg_catalog.jsonb_build_object('kind', p_kind);
  IF p_risk_class = 'F' THEN
    -- AC9 / AC10 / S-AC8: counts and total bytes only, never filenames, part hashes, or CIDs.
    v_detail := v_detail || pg_catalog.jsonb_build_object('attachments', v_att_count, 'attachment_bytes', v_att_bytes);
  END IF;
  PERFORM send_audit.audit_append(v_id, p_client, 'client', 'created', NULL, 'draft', p_channel, p_risk_class, v_hash,
                                  v_detail);
  RETURN QUERY SELECT v_id, false, 'draft'::text, v_hash, v_exp;
END
$$;

-- 5. Class-A gate/eligibility and Option R card support for class F --------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_set_class_a_routes(p_draft_id uuid, p_client text, p_routes text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_client);
  IF p_routes IS NULL OR p_routes !~ '^[a-z_]+(:[a-z_]+){0,9}$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  UPDATE outbox.items i SET class_a_routes = p_routes
  WHERE i.id = p_draft_id AND i.created_by = p_client AND i.state = 'draft'
    AND i.risk_class IN ('A', 'F') AND i.class_a_routes IS NULL;
  RETURN FOUND;
END
$$;

CREATE OR REPLACE FUNCTION outbox.outbox_approval_request_create(p_draft_id uuid, p_actor text, p_content_hash text, p_nonce_hash text,
                                                      p_link_hash text, p_method text DEFAULT 'P', p_ttl_seconds integer DEFAULT 900)
RETURNS TABLE (ok boolean, code text, request_id uuid, expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_code text;
  v_id uuid;
  v_exp timestamptz;
  v_recent integer;
  v_pending integer;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_content_hash IS NULL OR p_content_hash !~ '^[0-9a-f]{64}$' OR p_nonce_hash IS NULL OR p_nonce_hash !~ '^[0-9a-f]{64}$'
     OR p_link_hash IS NULL OR p_link_hash !~ '^[0-9a-f]{64}$' OR p_method IS NULL OR p_method NOT IN ('P', 'R')
     OR p_ttl_seconds IS NULL OR p_ttl_seconds NOT BETWEEN 60 AND 900 THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.approval_request', 0));
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id FOR UPDATE;
  IF NOT FOUND OR v.created_by <> p_actor THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::uuid, NULL::timestamptz;
    RETURN;
  END IF;
  IF v.kind = 'approval_preview' THEN
    v_code := 'not_permitted';
  ELSIF v.state <> 'draft' THEN
    v_code := 'not_draft';
  ELSIF v.expires_at <= pg_catalog.now() THEN
    v_code := 'draft_expired';
  ELSIF outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    v_code := 'hash_mismatch';
  ELSIF NOT outbox.outbox_control_enabled(v.channel) THEN
    v_code := 'channel_disabled';
  ELSIF v.risk_class IN ('A', 'F') AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    v_code := 'class_a_gate_closed';
  ELSIF p_method <> 'R' AND v.risk_class = 'F' THEN
    -- Security Reviewer 102-r1 should-fix: class F is approved only via the Option R card.
    v_code := 'card_only';
  ELSIF p_method = 'P' AND NOT EXISTS (SELECT 1 FROM outbox.passkey_credentials c WHERE c.revoked_at IS NULL) THEN
    v_code := 'no_passkey';
  ELSIF p_method = 'R' AND NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
    v_code := 'r_not_enabled';
  ELSIF p_method = 'R' AND v.risk_class NOT IN ('A', 'F') THEN
    v_code := 'class_a_only';
  ELSIF p_method = 'R' AND (SELECT pg_catalog.count(*) FROM outbox.approval_requests r
                            WHERE r.method = 'R' AND r.created_at >= outbox._london_day_start()
                              AND r.state IN ('pending', 'approved', 'consumed')) >= outbox._limit('r_daily_cap') THEN
    v_code := 'r_daily_cap';
  END IF;
  IF v_code IS NULL THEN
    SELECT pg_catalog.count(*) INTO v_recent FROM outbox.approval_requests r
    WHERE r.draft_id = v.id AND r.created_at > pg_catalog.now() - interval '1 hour';
    SELECT pg_catalog.count(*) INTO v_pending FROM outbox.approval_requests r
    WHERE r.state = 'pending' AND r.expires_at > pg_catalog.now() AND r.draft_id <> v.id;
    IF v_recent >= 5 OR v_pending >= 5 THEN
      v_code := 'rate_limited';
    END IF;
  END IF;
  IF v_code IS NOT NULL THEN
    PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', v_code, 'evidence', p_method, 'step', 'request'));
    RETURN QUERY SELECT false, v_code, NULL::uuid, NULL::timestamptz;
    RETURN;
  END IF;
  UPDATE outbox.approval_requests r SET state = 'superseded', decided_at = pg_catalog.now()
  WHERE r.draft_id = v.id AND r.state = 'pending';
  v_exp := pg_catalog.now() + pg_catalog.make_interval(secs => p_ttl_seconds);
  INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
  VALUES (v.id, v.content_sha256, p_content_hash, p_nonce_hash, p_link_hash, p_method, p_actor, v_exp) RETURNING id INTO v_id;
  PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'approval_requested', v.state, v.state, v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('evidence', p_method,
                                                                'method', CASE p_method WHEN 'P' THEN 'webauthn' ELSE 'card_tap' END,
                                                                'approval_channel', 'grok_app_link',
                                                                'req', v_id::text,
                                                                'jti', pg_catalog.left(p_nonce_hash, 16),
                                                                'chash', pg_catalog.left(p_content_hash, 16)));
  RETURN QUERY SELECT true, 'ok'::text, v_id, v_exp;
END
$$;

CREATE OR REPLACE FUNCTION outbox._approve_common_check(r outbox.approval_requests, v outbox.items, p_nonce_hash text, p_content_hash text)
RETURNS text
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF r.state IN ('approved', 'consumed') THEN
    RETURN 'request_used';
  ELSIF r.state <> 'pending' THEN
    RETURN 'request_' || r.state;
  ELSIF r.expires_at <= pg_catalog.now() THEN
    RETURN 'request_expired';
  ELSIF r.nonce_hash <> p_nonce_hash THEN
    RETURN 'nonce_mismatch';
  ELSIF r.content_hash <> p_content_hash THEN
    RETURN 'hash_mismatch';
  ELSIF v.state <> 'draft' THEN
    RETURN 'not_draft';
  ELSIF v.expires_at <= pg_catalog.now() THEN
    RETURN 'draft_expired';
  ELSIF r.draft_digest <> v.content_sha256
        OR outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    RETURN 'hash_mismatch';
  ELSIF NOT outbox.outbox_control_enabled(v.channel) THEN
    RETURN 'channel_disabled';
  ELSIF v.risk_class = 'F' AND r.method IS DISTINCT FROM 'R' THEN
    -- Security Reviewer 102-r1 should-fix: method P (passkey) never approves class F.
    RETURN 'card_only';
  ELSIF v.risk_class IN ('A', 'F') AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    RETURN 'class_a_gate_closed';
  END IF;
  RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION outbox.outbox_approve_card_tap(p_request_id uuid, p_nonce_hash text, p_content_hash text)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz, hold_until timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  r outbox.approval_requests%ROWTYPE;
  v outbox.items%ROWTYPE;
  v_code text;
  v_exp timestamptz;
  v_hold timestamptz;
BEGIN
  IF p_request_id IS NULL OR p_nonce_hash IS NULL OR p_content_hash IS NULL THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT q.* INTO r FROM outbox.approval_requests q WHERE q.id = p_request_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::text, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = r.draft_id FOR UPDATE;
  v_code := outbox._approve_common_check(r, v, p_nonce_hash, p_content_hash);
  IF v_code IS NULL THEN
    IF r.method <> 'R' THEN
      v_code := 'wrong_method';
    ELSIF NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
      v_code := 'r_not_enabled';
    ELSIF v.risk_class NOT IN ('A', 'F') THEN
      v_code := 'class_a_only';
    ELSIF (SELECT pg_catalog.count(*) FROM outbox.approvals a
           WHERE a.evidence_type = 'R' AND a.approved_at >= outbox._london_day_start()) >= outbox._limit('r_daily_cap') THEN
      v_code := 'r_daily_cap';
    END IF;
  END IF;
  IF v_code IS NOT NULL THEN
    IF v_code = 'request_expired' THEN
      UPDATE outbox.approval_requests q SET state = 'expired', decided_at = pg_catalog.now() WHERE q.id = r.id;
    END IF;
    PERFORM send_audit.audit_append(v.id, 'approval_service', outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', v_code, 'evidence', 'R', 'step', 'approve',
                                                                  'req', r.id::text));
    RETURN QUERY SELECT false, v_code, v.state, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));
  INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
                                evidence_type, auth_method, approval_channel, sign_count, hold_until)
  VALUES (r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'card_tap', 'grok_app_link', 0, v_hold);
  UPDATE outbox.approval_requests q SET state = 'approved', decided_at = pg_catalog.now() WHERE q.id = r.id;
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 'card_tap', approval_path = 'owner_card',
      approved_at = pg_catalog.now(), approved_expires_at = v_exp
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'card_tap', outbox._caller_class(), 'approved', 'draft', 'approved', v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R', 'method', 'card_tap',
                                                                'approval_channel', 'grok_app_link', 'req', r.id::text,
                                                                'jti', pg_catalog.left(r.nonce_hash, 16),
                                                                'chash', pg_catalog.left(r.content_hash, 16),
                                                                'hold', outbox._limit('r_hold_seconds')));
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp, v_hold;
END
$$;

CREATE OR REPLACE FUNCTION outbox._selfchat_check(
  p_draft_id uuid, p_content_sha256 text, p_decision_want text, p_decision text, p_hash_prefix text,
  p_from_me boolean, p_in_self_chat boolean, p_sender_device integer, p_bridge_device integer,
  p_quoted_preview_id text, p_evidence_raw_item_id uuid, p_message_at timestamptz)
RETURNS text LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  IF p_content_sha256 IS NULL OR p_decision IS NULL OR p_hash_prefix IS NULL OR p_from_me IS NULL
     OR p_in_self_chat IS NULL OR p_sender_device IS NULL OR p_bridge_device IS NULL
     OR p_quoted_preview_id IS NULL OR p_evidence_raw_item_id IS NULL OR p_message_at IS NULL THEN
    RETURN 'evidence_required';
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id;
  IF NOT FOUND THEN
    RETURN 'not_found';
  END IF;
  IF NOT p_from_me THEN
    RETURN 'not_from_me';
  ELSIF NOT p_in_self_chat THEN
    RETURN 'not_self_chat';
  ELSIF p_sender_device = p_bridge_device THEN
    RETURN 'device_not_owner';
  ELSIF p_decision IS DISTINCT FROM p_decision_want THEN
    RETURN 'decision_invalid';
  ELSIF v.content_sha256 IS DISTINCT FROM p_content_sha256 THEN
    RETURN 'hash_mismatch';
  ELSIF p_hash_prefix IS DISTINCT FROM pg_catalog.left(v.content_sha256, 4) THEN
    RETURN 'hash_prefix_mismatch';
  ELSIF p_decision_want = 'YES' AND v.risk_class = 'F' THEN
    -- Security Reviewer 102-r1 should-fix: self-chat YES never approves class F (NO still rejects).
    RETURN 'card_only';
  ELSIF p_decision_want = 'YES' AND outbox._is_self(v.channel, v.target) THEN
    RETURN 'recipient_is_self';
  ELSIF p_decision_want = 'YES'
        AND pg_catalog.char_length(COALESCE(v.payload ->> 'text', v.payload ->> 'body_text', '')) > 4000 THEN
    RETURN 'body_too_long';
  ELSIF NOT EXISTS (SELECT 1 FROM outbox.items pv
                    WHERE pv.kind = 'approval_preview' AND pv.provider_id = p_quoted_preview_id AND pv.preview_for = v.id) THEN
    RETURN 'preview_not_found';
  ELSIF p_message_at < v.created_at OR p_message_at > pg_catalog.now() + interval '1 minute' THEN
    RETURN 'evidence_stale';
  ELSIF EXISTS (SELECT 1 FROM outbox.selfchat_evidence e
                WHERE e.evidence_raw_item_id = p_evidence_raw_item_id OR e.quoted_preview_id = p_quoted_preview_id) THEN
    RETURN 'evidence_reused';
  ELSIF p_decision_want = 'YES' AND v.risk_class IN ('A', 'F')
        AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    RETURN 'class_a_gate_closed';
  END IF;
  RETURN NULL;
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
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
    AND i.kind <> 'approval_preview'
    AND NOT (i.approval_path = 'owner_card' AND EXISTS (SELECT 1 FROM outbox.approvals h
                                                         WHERE h.draft_id = i.id AND h.hold_until > pg_catalog.now()))
    AND NOT (i.approval_path = 'owner_card' AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued'))
  ORDER BY i.approved_at, i.created_at
  LIMIT 1 FOR UPDATE SKIP LOCKED;
  IF NOT FOUND THEN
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
    IF ap.evidence_type = 'R' THEN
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

CREATE OR REPLACE FUNCTION outbox.outbox_claim_refuse_class_a(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND OR v.state <> 'sending' OR v.risk_class NOT IN ('A', 'F') OR v.raw_mime IS NOT NULL OR v.sent_at IS NOT NULL THEN
    RETURN false;
  END IF;
  PERFORM outbox._move(v.id, 'failed', 'policy_denied', 'dispatcher', 'dispatcher', 'class_a_not_eligible');
  RETURN true;
END
$$;

-- 6. outbox_notice_pending (from 040): return stored parts + preview text for class F only ---
-- Plain-text class A and WhatsApp notices continue to receive NULL for attachments and preview_text.
DROP FUNCTION outbox.outbox_notice_pending(integer);
CREATE FUNCTION outbox.outbox_notice_pending(p_limit integer DEFAULT 10)
RETURNS TABLE (id uuid, draft_id uuid, channel text, hash_prefix text, target jsonb, queued_at timestamptz, item_state text,
               subject text, attachments jsonb, preview_text text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT n.id, n.draft_id, n.channel, n.hash_prefix, i.target, n.queued_at, i.state,
         i.payload ->> 'subject',
         CASE WHEN i.channel = 'email' AND i.risk_class = 'F' THEN i.payload -> 'attachments' ELSE NULL END,
         CASE WHEN i.channel = 'email' AND i.risk_class = 'F'
                   AND pg_catalog.jsonb_typeof(i.payload -> 'attachments') = 'array'
                   AND pg_catalog.jsonb_array_length(i.payload -> 'attachments') > 0
              THEN i.payload ->> 'body_text' ELSE NULL END
  FROM outbox.send_notices n JOIN outbox.items i ON i.id = n.draft_id
  WHERE n.state = 'queued' ORDER BY n.queued_at LIMIT GREATEST(1, LEAST(COALESCE(p_limit, 10), 50))
$$;
REVOKE ALL ON FUNCTION outbox.outbox_notice_pending(integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_notice_pending(integer) TO context_approval;

-- 7. Single-use live test hook for Round 106 (one email_new with inline JPEG + PDF) ----------
CREATE TABLE outbox.ms08c_test_runs (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  run_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER ms08c_test_runs_no_update BEFORE UPDATE OR DELETE ON outbox.ms08c_test_runs
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER ms08c_test_runs_no_truncate BEFORE TRUNCATE ON outbox.ms08c_test_runs
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- ok=true reasons: preapproved (slot 3 retired + fresh class F draft pre-approved now),
-- already_done (nothing changes).
-- ok=false reasons (nothing written): window_not_enforced, allowlist_empty, slots_missing,
-- notice_queued, cap_reached.
-- Raises (nothing written): not_permitted, verified_by_required, invalid_actor,
-- invalid_request, policy_blocked, retry_exhausted, retry_not_eligible, anchor_missing,
-- chain_verify_failure, test_slot_missing, hash_mismatch.
CREATE FUNCTION outbox.outbox_ms08c_test(p_actor text, p_verified_by text, p_parts jsonb)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_from    constant text := 'owner@example.com';
  v_to      constant text := 'owner-alerts@example.com';
  v_subject constant text := 'Test from the owner''s assistant: inline photo and PDF, please ignore';
  v_creator constant text := 'ms08c_test';
  v_reason  constant text := 'ms08c_test';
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

  IF EXISTS (SELECT 1 FROM outbox.ms08c_test_runs) THEN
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
  -- Eligibility: slot 3 must be consumed and its item sent (accepting slot 3 from 053 or 054).
  IF v_old3.consumed_at IS NULL OR v_old3.draft_id IS NULL OR v_old3.channel <> 'email' THEN
    RAISE EXCEPTION 'retry_not_eligible';
  END IF;
  SELECT i.* INTO v_item FROM outbox.items i WHERE i.id = v_old3.draft_id FOR UPDATE;
  IF NOT FOUND OR v_item.channel <> 'email' OR v_item.state <> 'sent' OR v_item.sent_at IS NULL
     OR v_item.content_sha256 IS DISTINCT FROM v_old3.content_sha256 THEN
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

  -- Retire consumed+sent slot 3 and replace it with a fresh slot 3 for email_new (never a 4th slot).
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
          'ms08c-test-slot-3-' || pg_catalog.gen_random_uuid()::text,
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
  VALUES (v_req, v_id, v_hash, v_hash, v_nonce, NULL, 'R', 'ms08c_test', 'migrate_hook', 0, v_hold);
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 'ms08c_test', approval_path = 'owner_card',
      approved_at = pg_catalog.clock_timestamp(), approved_expires_at = v_aexp
  WHERE i.id = v_id AND i.state = 'draft';
  IF NOT FOUND THEN
    RAISE EXCEPTION 'hash_mismatch';
  END IF;
  PERFORM send_audit.audit_append(v_id, p_actor, outbox._caller_class(), 'approved', 'draft', 'approved',
                                  'email', 'F', v_hash,
                                  pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R',
                                                                'method', 'ms08c_test',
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

  INSERT INTO outbox.ms08c_test_runs (actor, verified_by, reason)
  VALUES (p_actor, pg_catalog.btrim(p_verified_by), v_reason);

  RETURN QUERY SELECT true, 'preapproved'::text;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_ms08c_test(text, text, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_ms08c_test(text, text, jsonb) TO context_migrator, context_owner;

RESET ROLE;
