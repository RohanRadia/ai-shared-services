-- MS-04: the WhatsApp dispatcher's database surface. NOTHING in this file sends a
-- message, enables a channel, creates a role or creates a secret. Both channels
-- stay disabled (outbox.control is not touched).
--
-- 1. outbox.outbox_provider_lookup now returns the row's kind and falls back to
--    the chat the row is addressed to (target ->> 'chat_jid') while no
--    provider_chat_jid is recorded yet. This is the canonicalisation half of the
--    own-send join (v2 section 10.2, FF-DD-WA-3): a send made to the phone form of
--    a chat can echo back under the LID form, and ingest must land the echo under
--    the chat the dispatcher used, or the source id differs and a second document
--    appears. The kind lets ingest recognise an approval preview (FF-DD-WA-7) and
--    suppress it. The writer and processor already had EXECUTE; the function now
--    exposes one more value of a row they could already find by provider id, and
--    never a body, a hash or a recipient list.
-- 2. outbox.outbox_wa_reconcile_list: the WhatsApp rows the dispatcher must still
--    settle from evidence (state sending or unknown, an echo already linked a raw
--    item, claimed in the last 72 hours). Dispatcher only. FF-DD-WA-5.
-- 3. outbox_control_trip also accepts client_outdated, stream_replaced and
--    bad_user_agent (v2.1 section 3.4). Same signature, owner and grants.
-- 4. outbox.result_codes: not_connected and duplicate_body (failed). A send
--    refused because the client was not connected is a definite non-send; it is
--    not an unknown.
-- 5. outbox.outbox_wa_refuse_duplicate: the "no identical body to many
--    recipients" rule (v2.1 section 3.4, code 104). Called by the dispatcher
--    right after a claim and before any provider call: a message or reply whose
--    text (case and whitespace folded, 24 characters or more) already went, or is
--    going, to a different chat in the last 24 hours is failed with
--    duplicate_body. Like outbox_claim_refuse_class_a it is a policy refusal, not
--    a send failure, so it does not count toward the channel's error trip.
--
-- NEW GRANTS (every one in this file). Functions are in schema outbox.
--   context_dispatcher : EXECUTE outbox_wa_reconcile_list
--   context_dispatcher, context_writer, context_processor : EXECUTE
--       outbox_provider_lookup (re-granted: the function is replaced because its
--       result type changed; the grants are the same three as 025)
--   context_dispatcher : EXECUTE outbox_wa_refuse_duplicate
--   Nobody gets a table privilege.

SET LOCAL ROLE context_outbox_owner;

INSERT INTO outbox.result_codes (code, kind) VALUES ('not_connected', 'failed'), ('duplicate_body', 'failed');

DROP FUNCTION outbox.outbox_provider_lookup(text);
CREATE FUNCTION outbox.outbox_provider_lookup(p_provider_id text)
RETURNS TABLE (id uuid, state text, provider_chat_jid text, kind text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT i.id, i.state, COALESCE(i.provider_chat_jid, i.target ->> 'chat_jid'), i.kind
  FROM outbox.items i WHERE i.provider_id = p_provider_id
$$;
REVOKE ALL ON FUNCTION outbox.outbox_provider_lookup(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_provider_lookup(text) TO context_dispatcher, context_writer, context_processor;

CREATE FUNCTION outbox.outbox_wa_reconcile_list(p_limit integer DEFAULT 20)
RETURNS TABLE (id uuid, state text, provider_id text, claimed_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT i.id, i.state, i.provider_id, i.claimed_at
  FROM outbox.items i
  WHERE i.channel = 'whatsapp' AND i.state IN ('sending', 'unknown') AND i.provider_id IS NOT NULL
    AND i.raw_item_id IS NOT NULL AND i.claimed_at > pg_catalog.now() - interval '72 hours'
  ORDER BY i.claimed_at
  LIMIT GREATEST(1, LEAST(COALESCE(p_limit, 20), 100))
$$;
REVOKE ALL ON FUNCTION outbox.outbox_wa_reconcile_list(integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_wa_reconcile_list(integer) TO context_dispatcher;

CREATE FUNCTION outbox.outbox_wa_refuse_duplicate(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
  v_body text;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND OR v.channel <> 'whatsapp' OR v.state <> 'sending' OR v.sent_at IS NOT NULL
     OR v.kind NOT IN ('message', 'reply') THEN
    RETURN false;
  END IF;
  v_body := pg_catalog.btrim(pg_catalog.lower(pg_catalog.regexp_replace(COALESCE(v.payload ->> 'text', ''), '\s+', ' ', 'g')));
  IF pg_catalog.length(v_body) < 24 THEN
    RETURN false;
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM outbox.items o
    WHERE o.id <> v.id AND o.channel = 'whatsapp' AND o.kind IN ('message', 'reply')
      AND o.state IN ('sending', 'sent', 'unknown')
      AND o.claimed_at > pg_catalog.now() - interval '24 hours'
      AND COALESCE(o.target ->> 'chat_jid', '') <> COALESCE(v.target ->> 'chat_jid', '')
      AND pg_catalog.btrim(pg_catalog.lower(pg_catalog.regexp_replace(COALESCE(o.payload ->> 'text', ''), '\s+', ' ', 'g'))) = v_body
  ) THEN
    RETURN false;
  END IF;
  PERFORM outbox._move(v.id, 'failed', 'policy_denied', 'dispatcher', 'dispatcher', 'duplicate_body');
  RETURN true;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_wa_refuse_duplicate(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_wa_refuse_duplicate(uuid) TO context_dispatcher;

CREATE OR REPLACE FUNCTION outbox.outbox_control_trip(p_channel text, p_code text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_channel(p_channel);
  IF p_code IS NULL OR p_code NOT IN ('temporary_ban', 'logged_out', 'consecutive_errors', 'auth_failed',
                                      'tls_failure', 'chain_verify_failure',
                                      'client_outdated', 'stream_replaced', 'bad_user_agent') THEN
    RAISE EXCEPTION 'invalid_trip_code';
  END IF;
  UPDATE outbox.control c
  SET enabled = false, reason = p_code, changed_by = 'trip', changed_at = pg_catalog.now(), tripped_code = p_code
  WHERE c.channel = p_channel AND c.enabled;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  PERFORM send_audit.audit_append(NULL, 'trip', outbox._caller_class(), 'kill_switch', NULL, NULL, p_channel, NULL, NULL,
                                  pg_catalog.jsonb_build_object('enabled', false, 'trip', p_code));
  RETURN true;
END
$$;

RESET ROLE;
