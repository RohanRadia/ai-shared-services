-- BUI-28 r11b (Security Reviewer ruling (b) on SA-RPT-127): the owner's own WhatsApp chat (outbox.owner_self,
-- the phone and LID user parts the dispatcher records) may be a WhatsApp target ONLY for a draft
-- approved through approve_with_owner_words (items.approved_by = 'owner_words' and the approval's
-- auth_method = 'owner_words'). The R card, the passkey, the token and the self-chat paths stay
-- refused for a self target. Forward-only; 061 and earlier are not edited.
--
-- What this file does, in this migration's own transaction:
--   1. outbox_create_draft (055's body; one line changes): the MS-05 AC3 refusal of a self target
--      no longer applies to primary-bot-drafter, the only client whose drafts owner_words can approve.
--      Every other client still gets policy_blocked. Any WhatsApp kind is covered by the same rule.
--   2. outbox_set_draft_warnings (061's body plus one step): when the draft targets the owner's own
--      chat the stored warnings always include owner_self (put first), whatever the client passed.
--      Still write-once, creator only, draft state only. No digits leave the database.
--   3. outbox_draft_warnings_get(draft, client) (new, EXECUTE context_mcp only): the stored warnings
--      of the caller's own draft, so the draft tool can report owner_self. Codes only.
--   4. outbox_approval_request_create and outbox._approve_common_check (055's bodies; one arm each):
--      recipient_is_self for a self target, so neither a card request, a card tap nor a passkey
--      assertion can approve one.
--   5. Two guards (triggers, defence in depth): an approvals row for a self draft must be
--      auth_method owner_words, and an item to the owner's own chat may enter 'approved' only with
--      approved_by owner_words. Both raise recipient_is_self.
--   6. outbox_claim is dropped and recreated (061's body) with two more result columns,
--      approved_by and auth_method, so the WhatsApp dispatcher can tell an owner_words row, and
--      one more check: a self row whose approval is not owner_words is cancelled recipient_is_self.
--      Hold, hash, class A gate, test window, R gate, r_daily_cap, notice policy, caps and the
--      attachment cap are unchanged. EXECUTE context_dispatcher only, as before. The old column
--      list is a prefix of the new one, so a previous worker revision reading the named columns
--      keeps working during a deploy overlap.
--   7. Asserts the grants.
--
-- NEW GRANTS: context_mcp : EXECUTE outbox_draft_warnings_get(uuid, text);
--             context_dispatcher : EXECUTE outbox_claim(text, text, integer) (re-granted on the
--             recreated function). Nothing else.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Draft creation -------------------------------------------------------------------------------------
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
  -- MS-05 AC3: a draft addressed to the owner's own chat is refused, except (062, BUI-28 r11b,
  -- Security Reviewer ruling b) a draft by primary-bot-drafter, the only client whose drafts
  -- outbox_approve_owner_words can approve; it can be sent only on that approval (claim).
  IF outbox._is_self(p_channel, p_target) AND p_client <> 'primary-bot-drafter' THEN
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

-- 2. Warnings: owner_self is always recorded for a self target -------------------------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_set_draft_warnings(p_draft_id uuid, p_client text, p_warnings text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
  v_w text := p_warnings;
BEGIN
  PERFORM outbox._check_actor(p_client);
  IF p_warnings IS NULL OR p_warnings !~ '^([a-z0-9_]{1,48}(:[a-z0-9_]{1,48}){0,9})?$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.id = p_draft_id AND i.created_by = p_client AND i.state = 'draft'
    AND i.kind <> 'approval_preview' AND i.warnings IS NULL
  FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  -- 062: the database, not the client, decides owner_self.
  IF outbox._is_self(v.channel, v.target) AND NOT ('owner_self' = ANY (pg_catalog.string_to_array(v_w, ':'))) THEN
    v_w := CASE WHEN v_w = '' THEN 'owner_self' ELSE 'owner_self:' || v_w END;
    IF v_w !~ '^([a-z0-9_]{1,48}(:[a-z0-9_]{1,48}){0,9})?$' THEN
      RAISE EXCEPTION 'invalid_request';
    END IF;
  END IF;
  UPDATE outbox.items i SET warnings = v_w WHERE i.id = v.id;
  RETURN true;
END
$$;

-- 3. Read back the stored warnings of the caller's own draft ---------------------------------------------
CREATE FUNCTION outbox.outbox_draft_warnings_get(p_draft_id uuid, p_client text)
RETURNS text LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_client);
  RETURN (SELECT i.warnings FROM outbox.items i
          WHERE i.id = p_draft_id AND i.created_by = p_client AND i.kind <> 'approval_preview');
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_draft_warnings_get(uuid, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_draft_warnings_get(uuid, text) TO context_mcp;

-- 4. Card request, card tap and passkey refuse a self target ---------------------------------------------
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
  ELSIF outbox._is_self(v.channel, v.target) THEN
    -- 062 (BUI-28 r11b, Security Reviewer ruling b): the owner's own chat is approved only by owner_words.
    v_code := 'recipient_is_self';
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
  ELSIF outbox._is_self(v.channel, v.target) THEN
    -- 062 (BUI-28 r11b, Security Reviewer ruling b): no card tap or passkey approves the owner's own chat.
    RETURN 'recipient_is_self';
  END IF;
  RETURN NULL;
END
$$;


-- 5. Guards ----------------------------------------------------------------------------------------------
CREATE FUNCTION outbox.approvals_self_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.auth_method IS DISTINCT FROM 'owner_words'
     AND EXISTS (SELECT 1 FROM outbox.items i WHERE i.id = NEW.draft_id AND outbox._is_self(i.channel, i.target)) THEN
    RAISE EXCEPTION 'recipient_is_self';
  END IF;
  RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION outbox.approvals_self_guard() FROM PUBLIC;
CREATE TRIGGER approvals_self_guard BEFORE INSERT ON outbox.approvals
  FOR EACH ROW EXECUTE FUNCTION outbox.approvals_self_guard();

CREATE FUNCTION outbox.items_self_approve_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.state = 'approved' AND OLD.state IS DISTINCT FROM 'approved'
     AND NEW.approved_by IS DISTINCT FROM 'owner_words' AND outbox._is_self(NEW.channel, NEW.target) THEN
    RAISE EXCEPTION 'recipient_is_self';
  END IF;
  RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION outbox.items_self_approve_guard() FROM PUBLIC;
CREATE TRIGGER items_self_approve_guard BEFORE UPDATE ON outbox.items
  FOR EACH ROW EXECUTE FUNCTION outbox.items_self_approve_guard();

-- 6. Claim: approved_by and auth_method in the result; self only on owner_words --------------------------
DROP FUNCTION outbox.outbox_claim(text, text, integer);
CREATE FUNCTION outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer DEFAULT 300)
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

-- 7. Assertions ------------------------------------------------------------------------------------------
DO $$
DECLARE
  v_claim constant regprocedure := 'outbox.outbox_claim(text, text, integer)'::regprocedure;
  v_get constant regprocedure := 'outbox.outbox_draft_warnings_get(uuid, text)'::regprocedure;
  v_f regprocedure;
  v_role text;
  v_bad text;
BEGIN
  FOR v_f, v_role IN SELECT * FROM (VALUES (v_claim, 'context_dispatcher'), (v_get, 'context_mcp')) x LOOP
    SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
    FROM pg_catalog.pg_roles r
    WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> v_role
      AND pg_catalog.has_function_privilege(r.oid, v_f, 'EXECUTE');
    IF v_bad IS NOT NULL THEN
      RAISE EXCEPTION 'owner_self_too_wide: % %', v_f, v_bad;
    END IF;
    IF NOT pg_catalog.has_function_privilege(v_role, v_f, 'EXECUTE') THEN
      RAISE EXCEPTION 'owner_self_not_granted: %', v_f;
    END IF;
  END LOOP;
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
