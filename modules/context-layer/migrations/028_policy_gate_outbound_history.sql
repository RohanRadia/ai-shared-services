-- MS-02: the class A pre-enable gate (AC11) and the outbox half of the class A
-- outbound-history check (AC6c). NOTHING in this file can send a message and it
-- creates no role and no secret. (027 is reserved for people-unconfirm.)
--
-- 1. outbox.policy_gates: one row per gate, seeded CLOSED. The class A gate is a
--    database row, not a GCE metadata key, so the alert-bridge deny-list is
--    unchanged. While it is closed the MS-02 policy engine returns class B for
--    everything that would be class A (reason class_a_gate_closed). the owner opens
--    it only after the owner credential is provisioned (docs/RUNBOOK.md "Owner
--    credential") or he records a risk acceptance in his own words. The only
--    opener is outbox_class_a_gate_set(true, ...), executable by context_owner
--    alone and refused for any other session user; no MCP tool wraps it.
--    Closing is the fail-safe direction and is also allowed to context_retention
--    (the same fallback as outbox_control_disable). A migration must not reseed it.
-- 2. outbox.outbox_sent_to: whether the owner's own outbox has a row in state `sent`
--    to exactly this chat JID / address inside the window. context_mcp holds no
--    table privilege, so this is the only way the policy can ask. Bodies and
--    targets are scrubbed 30 days after terminal, so beyond that the corpus
--    half (from_me WhatsApp documents, Sent-folder mail) is the record.
--
-- NEW GRANTS (every one in this file). Functions are in schema outbox.
--   context_mcp       : EXECUTE outbox_class_a_gate_get, outbox_sent_to
--   context_owner     : EXECUTE outbox_class_a_gate_get, outbox_class_a_gate_set
--   context_retention : EXECUTE outbox_class_a_gate_get, outbox_class_a_gate_set
--                       (the function itself refuses to open for this role)
--   Nobody gets a table privilege.

SET LOCAL ROLE context_outbox_owner;

CREATE TABLE outbox.policy_gates (
  gate       text PRIMARY KEY CHECK (gate IN ('class_a')),
  open       boolean NOT NULL DEFAULT false,
  reason     text,
  changed_by text,
  changed_at timestamptz NOT NULL DEFAULT now()
);
-- Seeded once, CLOSED. Nothing resets it.
INSERT INTO outbox.policy_gates (gate, open, reason, changed_by) VALUES ('class_a', false, 'default_closed', 'migration');
CREATE TRIGGER policy_gates_no_delete BEFORE DELETE ON outbox.policy_gates
  FOR EACH ROW EXECUTE FUNCTION outbox.no_delete_guard();
CREATE TRIGGER policy_gates_no_truncate BEFORE TRUNCATE ON outbox.policy_gates
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.no_delete_guard();

CREATE FUNCTION outbox.outbox_class_a_gate_get()
RETURNS TABLE (open boolean, reason text, changed_by text, changed_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT g.open, g.reason, g.changed_by, g.changed_at FROM outbox.policy_gates g WHERE g.gate = 'class_a'
$$;

-- Open (owner only, session user context_owner) or close (owner or retention).
-- Opening is at least as strict as enabling a channel: the audit chain must
-- verify against the recorded tip. Both directions write an audit row.
CREATE FUNCTION outbox.outbox_class_a_gate_set(p_open boolean, p_actor text, p_reason text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  PERFORM outbox._check_code(p_reason);
  IF p_open IS NULL THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  IF p_open THEN
    IF session_user <> 'context_owner' THEN
      RAISE EXCEPTION 'not_permitted';
    END IF;
    SELECT a.tip_id, a.tip_hash INTO v_tip_id, v_tip_hash FROM send_audit.tip_anchor a WHERE a.singleton;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'anchor_missing';
    END IF;
    SELECT v.ok INTO v_ok FROM send_audit.audit_verify(v_tip_id, v_tip_hash) v;
    IF NOT v_ok THEN
      RAISE EXCEPTION 'chain_verify_failure';
    END IF;
  END IF;
  UPDATE outbox.policy_gates g
  SET open = p_open, reason = p_reason, changed_by = p_actor, changed_at = pg_catalog.now()
  WHERE g.gate = 'class_a' AND g.open <> p_open;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  PERFORM send_audit.audit_append(NULL, p_actor,
                                  CASE WHEN p_open THEN 'owner_cli' ELSE outbox._caller_class() END,
                                  'kill_switch', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('gate', 'class_a', 'open', p_open, 'reason', p_reason));
  RETURN true;
END
$$;

-- Outbound history, outbox half. Exact match on the stored target: a WhatsApp
-- chat JID/LID, or an email address in to/cc (lower case). Never the person.
CREATE FUNCTION outbox.outbox_sent_to(p_channel text, p_handle text, p_days integer DEFAULT 90)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_found boolean;
BEGIN
  PERFORM outbox._check_channel(p_channel);
  IF p_handle IS NULL OR pg_catalog.length(p_handle) = 0 OR pg_catalog.length(p_handle) > 320
     OR p_days IS NULL OR p_days < 1 OR p_days > 90 THEN
    RETURN false;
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

REVOKE ALL ON FUNCTION outbox.outbox_class_a_gate_get() FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_class_a_gate_set(boolean, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_sent_to(text, text, integer) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION outbox.outbox_class_a_gate_get(), outbox.outbox_sent_to(text, text, integer) TO context_mcp;
GRANT EXECUTE ON FUNCTION outbox.outbox_class_a_gate_get(), outbox.outbox_class_a_gate_set(boolean, text, text) TO context_owner;
GRANT EXECUTE ON FUNCTION outbox.outbox_class_a_gate_get(), outbox.outbox_class_a_gate_set(boolean, text, text) TO context_retention;

RESET ROLE;
