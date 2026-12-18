-- MS-05: owner approval over the WhatsApp self-chat. NOTHING in this file sends a
-- message, enables a channel, creates a role or a secret. Both channels stay
-- disabled (outbox.control is not touched).
--
-- 1. outbox.owner_self: the user parts (phone and LID) of the linked account,
--    recorded by the dispatcher when the bridge attaches. outbox._is_self tells
--    whether a draft target names the owner's own chat. It is checked in
--    outbox_create_draft (AC3, replaced here) and again in the self-chat approve
--    check, so a draft created before the row existed still cannot be approved.
-- 2. outbox._selfchat_check (replaced, same signature) also refuses a YES for a
--    body over 4,000 characters (body_too_long, AC7) and for a draft addressed to
--    the owner (recipient_is_self). Every earlier check and code is unchanged.
-- 3. Approval previews. A preview is an outbox row of kind approval_preview with
--    preview_for = the draft, a write-ahead provider id and the full hash it
--    showed (payload.hash). An acknowledgement ("Approved") is the same kind with
--    preview_for NULL, so it can be neither quoted as a preview nor counted
--    toward a cap on drafts. The existing own-send join suppresses the echo of
--    either (FF-DD-WA-7: linked to its row, no document).
--      outbox_record_self, outbox_preview_pending, outbox_preview_create,
--      outbox_ack_create, outbox_preview_cancel, outbox_preview_lookup
--    are executable by context_dispatcher only.
-- 4. outbox_selfchat_evidence_list (context_retention only): the daily job's
--    cross-check of each evidence raw item (the TODO(MS-05) in 025). Ids, a
--    decision, timestamps and the owner's recorded user parts (digits of the
--    owner's own number and LID, which the corpus already holds) only.
--
-- NEW GRANTS (every one in this file). Functions are in schema outbox.
--   context_dispatcher : EXECUTE outbox_record_self, outbox_preview_pending,
--       outbox_preview_create, outbox_ack_create, outbox_preview_cancel,
--       outbox_preview_lookup
--   context_retention  : EXECUTE outbox_selfchat_evidence_list
--   Nobody gets a table privilege. outbox._is_self is an owner-only helper.

SET LOCAL ROLE context_outbox_owner;

INSERT INTO outbox.limits (name, value) VALUES ('previews_per_hour', 30), ('previews_per_draft', 3), ('acks_per_hour', 60);

CREATE TABLE outbox.owner_self (
  user_part   text PRIMARY KEY CHECK (user_part ~ '^[0-9]{5,20}$'),
  recorded_at timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER owner_self_no_delete BEFORE DELETE ON outbox.owner_self
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER owner_self_no_update BEFORE UPDATE ON outbox.owner_self
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER owner_self_no_truncate BEFORE TRUNCATE ON outbox.owner_self
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

-- The user part of a JID or a bare number: no device, no server, no plus.
CREATE FUNCTION outbox._user_part(p_jid text) RETURNS text LANGUAGE sql IMMUTABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT pg_catalog.split_part(pg_catalog.split_part(pg_catalog.ltrim(COALESCE(p_jid, ''), '+'), '@', 1), ':', 1)
$$;

-- True when a WhatsApp target names the owner's own chat (its chat or its handle).
CREATE FUNCTION outbox._is_self(p_channel text, p_target jsonb) RETURNS boolean LANGUAGE sql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT p_channel = 'whatsapp' AND p_target IS NOT NULL AND pg_catalog.jsonb_typeof(p_target) = 'object'
    AND EXISTS (SELECT 1 FROM outbox.owner_self s
                WHERE s.user_part IN (outbox._user_part(p_target ->> 'chat_jid'), outbox._user_part(p_target ->> 'handle')))
$$;

CREATE FUNCTION outbox.outbox_record_self(p_user_part text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF p_user_part IS NULL OR p_user_part !~ '^[0-9]{5,20}$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  INSERT INTO outbox.owner_self (user_part) VALUES (p_user_part) ON CONFLICT (user_part) DO NOTHING;
  RETURN FOUND;
END
$$;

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
  -- Class C is not approved. F, H and I have no owner path in this filing set.
  -- Fail closed (v2 section 9.1): the server refuses to draft them.
  IF p_risk_class IS NULL OR p_risk_class NOT IN ('A', 'B', 'E', 'G') THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;
  IF p_kind IS NULL OR p_kind NOT IN ('message', 'reply', 'reaction', 'email_new', 'email_reply', 'email_reply_all', 'email_forward') THEN
    RAISE EXCEPTION 'policy_blocked';
  END IF;
  IF (p_channel = 'email' AND p_kind NOT LIKE 'email\_%') OR (p_channel = 'whatsapp' AND p_kind LIKE 'email\_%')
     OR (p_kind = 'reaction' AND p_channel <> 'whatsapp') THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  -- MS-05 AC3: a draft addressed to the owner's own chat is refused (no "approve a
  -- message to myself" loop). The owner's own user parts are recorded by the dispatcher.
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
  PERFORM send_audit.audit_append(v_id, p_client, 'client', 'created', NULL, 'draft', p_channel, p_risk_class, v_hash,
                                  pg_catalog.jsonb_build_object('kind', p_kind));
  RETURN QUERY SELECT v_id, false, 'draft'::text, v_hash, v_exp;
END
$$;

-- The self-chat evidence check with the MS-05 additions. Same signature, so the
-- grants and ownership are unchanged. NULL when acceptable, else the refusal code.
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
  END IF;
  RETURN NULL;
END
$$;

-- Drafts that still need a preview: a live draft with no live preview, fewer than
-- previews_per_draft tries, a body the chat can show in full, not to the owner's
-- own chat, and under the hourly preview cap. Dispatcher only.
CREATE FUNCTION outbox.outbox_preview_pending(p_limit integer DEFAULT 3)
RETURNS TABLE (draft_id uuid, channel text, kind text, risk_class text, content_sha256 text, expires_at timestamptz,
               target jsonb, payload jsonb)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF (SELECT pg_catalog.count(*) FROM outbox.items pv
      WHERE pv.kind = 'approval_preview' AND pv.preview_for IS NOT NULL
        AND pv.created_at > pg_catalog.now() - interval '1 hour') >= outbox._limit('previews_per_hour') THEN
    RETURN;
  END IF;
  RETURN QUERY
  SELECT i.id, i.channel, i.kind, i.risk_class, i.content_sha256, i.expires_at, i.target, i.payload
  FROM outbox.items i
  WHERE i.kind <> 'approval_preview' AND i.state = 'draft' AND i.expires_at > pg_catalog.now()
    AND pg_catalog.char_length(COALESCE(i.payload ->> 'text', i.payload ->> 'body_text', '')) <= 4000
    AND NOT outbox._is_self(i.channel, i.target)
    AND NOT EXISTS (SELECT 1 FROM outbox.items pv WHERE pv.preview_for = i.id AND pv.state = 'draft')
    AND (SELECT pg_catalog.count(*) FROM outbox.items pv WHERE pv.preview_for = i.id) < outbox._limit('previews_per_draft')
  ORDER BY i.created_at
  LIMIT GREATEST(1, LEAST(COALESCE(p_limit, 3), 10));
END
$$;

-- Creates the preview row (write-ahead provider id) BEFORE the message is sent. The
-- hash the preview is going to show must be the draft's hash. Dispatcher only.
CREATE FUNCTION outbox.outbox_preview_create(p_draft_id uuid, p_provider_id text, p_shown_hash text, p_chat_jid text)
RETURNS TABLE (ok boolean, code text, preview_id uuid)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
  v_target jsonb;
  v_payload jsonb;
  v_n integer;
  v_id uuid;
BEGIN
  IF p_provider_id IS NULL OR p_provider_id !~ '^[!-~]{8,250}$' OR p_shown_hash IS NULL OR p_chat_jid IS NULL
     OR p_chat_jid !~ '^[0-9]{5,20}(:[0-9]{1,5})?@(s\.whatsapp\.net|lid)$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.preview', 0));
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id FOR UPDATE;
  IF NOT FOUND OR v.kind = 'approval_preview' THEN
    RETURN QUERY SELECT false, 'not_found', NULL::uuid;
    RETURN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM outbox.owner_self s WHERE s.user_part = outbox._user_part(p_chat_jid)) THEN
    RETURN QUERY SELECT false, 'not_self_chat', NULL::uuid;
    RETURN;
  END IF;
  IF NOT outbox.outbox_control_enabled('whatsapp') THEN
    RETURN QUERY SELECT false, 'channel_disabled', NULL::uuid;
    RETURN;
  END IF;
  IF v.state <> 'draft' OR v.expires_at <= pg_catalog.now() THEN
    RETURN QUERY SELECT false, 'not_draft', NULL::uuid;
    RETURN;
  END IF;
  IF v.content_sha256 IS DISTINCT FROM p_shown_hash
     OR outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    RETURN QUERY SELECT false, 'hash_mismatch', NULL::uuid;
    RETURN;
  END IF;
  IF pg_catalog.char_length(COALESCE(v.payload ->> 'text', v.payload ->> 'body_text', '')) > 4000 THEN
    RETURN QUERY SELECT false, 'body_too_long', NULL::uuid;
    RETURN;
  END IF;
  IF outbox._is_self(v.channel, v.target) THEN
    RETURN QUERY SELECT false, 'recipient_is_self', NULL::uuid;
    RETURN;
  END IF;
  IF EXISTS (SELECT 1 FROM outbox.items pv WHERE pv.preview_for = v.id AND pv.state = 'draft') THEN
    RETURN QUERY SELECT false, 'preview_exists', NULL::uuid;
    RETURN;
  END IF;
  SELECT pg_catalog.count(*) INTO v_n FROM outbox.items pv WHERE pv.preview_for = v.id;
  IF v_n >= outbox._limit('previews_per_draft') THEN
    RETURN QUERY SELECT false, 'preview_limit', NULL::uuid;
    RETURN;
  END IF;
  IF (SELECT pg_catalog.count(*) FROM outbox.items pv
      WHERE pv.kind = 'approval_preview' AND pv.preview_for IS NOT NULL
        AND pv.created_at > pg_catalog.now() - interval '1 hour') >= outbox._limit('previews_per_hour') THEN
    RETURN QUERY SELECT false, 'rate_limited', NULL::uuid;
    RETURN;
  END IF;
  v_target := pg_catalog.jsonb_build_object('chat_jid', p_chat_jid);
  v_payload := pg_catalog.jsonb_build_object('role', 'preview', 'hash', v.content_sha256);
  INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, payload,
                            content_sha256, provider_id, preview_for, expires_at)
  VALUES ('whatsapp', 'approval_preview', 'dispatcher', 'preview:' || v.id::text || ':' || (v_n + 1)::text,
          v.risk_class, v_target, v_payload, outbox.content_digest(v_target, v_payload, NULL),
          p_provider_id, v.id, v.expires_at)
  RETURNING outbox.items.id INTO v_id;
  PERFORM send_audit.audit_append(v_id, 'dispatcher', outbox._caller_class(), 'created', NULL, 'draft', 'whatsapp',
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('kind', 'approval_preview', 'for', v.id::text));
  RETURN QUERY SELECT true, 'ok', v_id;
END
$$;

-- The acknowledgement the dispatcher sends to the self chat after a YES or NO. Same
-- kind, no preview_for: it can never be the quoted preview of an approval, and the
-- own-send join suppresses its echo. Dispatcher only.
CREATE FUNCTION outbox.outbox_ack_create(p_draft_id uuid, p_provider_id text, p_chat_jid text)
RETURNS uuid
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
  v_target jsonb;
  v_payload jsonb;
  v_id uuid;
BEGIN
  IF p_provider_id IS NULL OR p_provider_id !~ '^[!-~]{8,250}$' OR p_chat_jid IS NULL
     OR p_chat_jid !~ '^[0-9]{5,20}(:[0-9]{1,5})?@(s\.whatsapp\.net|lid)$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id;
  IF NOT FOUND OR v.kind = 'approval_preview' THEN
    RETURN NULL;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM outbox.owner_self s WHERE s.user_part = outbox._user_part(p_chat_jid))
     OR NOT outbox.outbox_control_enabled('whatsapp') THEN
    RETURN NULL;
  END IF;
  IF (SELECT pg_catalog.count(*) FROM outbox.items a
      WHERE a.kind = 'approval_preview' AND a.preview_for IS NULL
        AND a.created_at > pg_catalog.now() - interval '1 hour') >= outbox._limit('acks_per_hour') THEN
    RETURN NULL;
  END IF;
  v_target := pg_catalog.jsonb_build_object('chat_jid', p_chat_jid);
  v_payload := pg_catalog.jsonb_build_object('role', 'ack', 'for', v.id::text);
  INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, payload,
                            content_sha256, provider_id, expires_at)
  VALUES ('whatsapp', 'approval_preview', 'dispatcher', 'ack:' || p_provider_id,
          v.risk_class, v_target, v_payload, outbox.content_digest(v_target, v_payload, NULL),
          p_provider_id, pg_catalog.now() + interval '1 hour')
  RETURNING outbox.items.id INTO v_id;
  PERFORM send_audit.audit_append(v_id, 'dispatcher', outbox._caller_class(), 'created', NULL, 'draft', 'whatsapp',
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('kind', 'approval_preview', 'role', 'ack', 'for', v.id::text));
  RETURN v_id;
END
$$;

-- A preview or ack whose send was definitely refused locally: cancel it so the next
-- pass may try again (previews_per_draft bounds the tries). Dispatcher only.
CREATE FUNCTION outbox.outbox_preview_cancel(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND OR v.kind <> 'approval_preview' OR v.state <> 'draft' THEN
    RETURN false;
  END IF;
  PERFORM outbox._move(v.id, 'cancelled', 'cancelled', 'dispatcher', outbox._caller_class(), 'send_failed');
  RETURN true;
END
$$;

-- Which draft (and which hash) a quoted preview belongs to. Only a real preview
-- (preview_for set); an ack is never found here. Dispatcher only.
CREATE FUNCTION outbox.outbox_preview_lookup(p_provider_id text)
RETURNS TABLE (draft_id uuid, shown_hash text, draft_state text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT pv.preview_for, pv.payload ->> 'hash', d.state
  FROM outbox.items pv JOIN outbox.items d ON d.id = pv.preview_for
  WHERE pv.kind = 'approval_preview' AND pv.provider_id = p_provider_id AND pv.preview_for IS NOT NULL
$$;

-- The daily cross-check input: one row per used piece of evidence. Ids, the
-- decision and times only; no hash, no text, no recipient. Retention only.
CREATE FUNCTION outbox.outbox_selfchat_evidence_list(p_limit integer DEFAULT 200)
RETURNS TABLE (evidence_raw_item_id uuid, quoted_preview_id text, draft_id uuid, decision text, used_at timestamptz,
               draft_created_at timestamptz, self_users text[])
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT e.evidence_raw_item_id, e.quoted_preview_id, e.draft_id, e.decision, e.used_at, d.created_at,
         COALESCE((SELECT pg_catalog.array_agg(s.user_part) FROM outbox.owner_self s), ARRAY[]::text[])
  FROM outbox.selfchat_evidence e JOIN outbox.items d ON d.id = e.draft_id
  WHERE e.used_at > pg_catalog.now() - interval '48 hours'
  ORDER BY e.used_at DESC
  LIMIT GREATEST(1, LEAST(COALESCE(p_limit, 200), 1000))
$$;

REVOKE ALL ON FUNCTION outbox._user_part(text), outbox._is_self(text, jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_record_self(text), outbox.outbox_preview_pending(integer),
  outbox.outbox_preview_create(uuid, text, text, text), outbox.outbox_ack_create(uuid, text, text),
  outbox.outbox_preview_cancel(uuid), outbox.outbox_preview_lookup(text),
  outbox.outbox_selfchat_evidence_list(integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION
  outbox.outbox_record_self(text),
  outbox.outbox_preview_pending(integer),
  outbox.outbox_preview_create(uuid, text, text, text),
  outbox.outbox_ack_create(uuid, text, text),
  outbox.outbox_preview_cancel(uuid),
  outbox.outbox_preview_lookup(text)
  TO context_dispatcher;
GRANT EXECUTE ON FUNCTION outbox.outbox_selfchat_evidence_list(integer) TO context_retention;

RESET ROLE;
