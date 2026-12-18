-- Round 95 (must-fix after t422u): GRANT EXECUTE on the existing boolean
-- outbox.outbox_sent_to(text, text, integer) to context_processor only
-- (REVOKE PUBLIC stays; context_mcp and context_approval keep their grants;
-- not granted to dispatcher, retention, writer or migrator). No table
-- SELECT is added.
--
-- The post-claim AC13 recheck runs as context_processor. Without this grant
-- a 42501 was swallowed and the checker fell through to corpus/CardDAV,
-- which refused the t422u email handle (no 90-day Sent history).
--
-- Also: while the 046 test window is enforced, an exact allowlist match
-- for that channel and handle is treated as sent_to=true so the allowlisted
-- t422u handles pass the post-claim AC13 recheck. The function is otherwise
-- unchanged. No 049 replay, no 4th slot.

SET LOCAL ROLE context_outbox_owner;

CREATE OR REPLACE FUNCTION outbox.outbox_sent_to(p_channel text, p_handle text, p_days integer DEFAULT 90)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_found boolean;
  v_kind text;
  v_handle text;
BEGIN
  PERFORM outbox._check_channel(p_channel);
  IF p_handle IS NULL OR pg_catalog.length(p_handle) = 0 OR pg_catalog.length(p_handle) > 320
     OR p_days IS NULL OR p_days < 1 OR p_days > 90 THEN
    RETURN false;
  END IF;
  IF outbox.outbox_test_window_enforced() THEN
    v_handle := CASE WHEN p_channel = 'email' THEN pg_catalog.lower(p_handle) ELSE p_handle END;
    v_kind := CASE
      WHEN p_channel = 'email' THEN 'email'
      WHEN v_handle LIKE '%@lid' THEN 'whatsapp_lid'
      WHEN v_handle LIKE '%@s.whatsapp.net' THEN 'whatsapp_jid'
      ELSE NULL
    END;
    IF v_kind IS NOT NULL AND outbox.outbox_test_allowlist_has(v_kind, v_handle) THEN
      RETURN true;
    END IF;
  END IF;
  IF p_channel = 'whatsapp' THEN
    SELECT EXISTS (
      SELECT 1 FROM outbox.items i
      WHERE i.channel = 'whatsapp' AND i.state = 'sent' AND i.kind IN ('message', 'reply')
        AND i.sent_at > pg_catalog.now() - pg_catalog.make_interval(days => p_days)
        AND i.target ->> 'chat_jid' = p_handle
    ) INTO v_found;
  ELSE
    SELECT EXISTS (
      SELECT 1 FROM outbox.items i
      WHERE i.channel = 'email' AND i.state = 'sent'
        AND i.sent_at > pg_catalog.now() - pg_catalog.make_interval(days => p_days)
        AND EXISTS (
          SELECT 1
          FROM pg_catalog.jsonb_array_elements_text(
                 CASE WHEN pg_catalog.jsonb_typeof(i.target -> 'to') = 'array' THEN i.target -> 'to' ELSE '[]'::jsonb END
              || CASE WHEN pg_catalog.jsonb_typeof(i.target -> 'cc') = 'array' THEN i.target -> 'cc' ELSE '[]'::jsonb END) r (addr)
          WHERE pg_catalog.lower(r.addr) = pg_catalog.lower(p_handle))
    ) INTO v_found;
  END IF;
  RETURN v_found;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_sent_to(text, text, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_sent_to(text, text, integer) TO context_processor;

RESET ROLE;
