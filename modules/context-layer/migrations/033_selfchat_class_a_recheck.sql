-- MS-09 (Architect 61-r1 S1): re-check class A at the moment of the self-chat YES.
-- NOTHING in this file sends a message, enables a channel, opens the class A gate,
-- creates a role, a secret or a table. Both channels stay disabled.
--
-- Before this file a class A draft approved in the self-chat was only re-checked at
-- claim time (AC13, migration 030). The owner-approver token path already refused
-- while the gate was closed (029). The self-chat path now does the same, in SQL,
-- and the dispatcher re-asks exact-handle eligibility before calling the approve
-- function (Go, internal/wadispatch/selfchat.go):
--
-- 1. outbox._selfchat_check (replaced, same signature, owner and grants) returns
--    class_a_gate_closed for a YES on a class A draft while the class_a gate is
--    closed. It is the last check, so every earlier code is unchanged, and a NO is
--    never refused for it (the fail-safe direction). A refusal is audited by the
--    caller as policy_denied and burns no evidence.
-- 2. outbox.outbox_preview_lookup (dropped and recreated: a function's result
--    columns cannot change in place) also returns the draft's channel, kind, risk
--    class and target, so the dispatcher can ask Store.ClassAStillEligibleDraft
--    about the exact recipient handles. Same name and arguments, same grant
--    (context_dispatcher only). The dispatcher already reads targets
--    (outbox_preview_pending, outbox_claim).
--
-- NEW GRANTS: none. The GRANT on outbox_preview_lookup(text) to context_dispatcher
-- is repeated because the function is recreated.

SET LOCAL ROLE context_outbox_owner;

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
  ELSIF p_decision_want = 'YES' AND v.risk_class = 'A'
        AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    RETURN 'class_a_gate_closed';
  END IF;
  RETURN NULL;
END
$$;

DROP FUNCTION outbox.outbox_preview_lookup(text);
CREATE FUNCTION outbox.outbox_preview_lookup(p_provider_id text)
RETURNS TABLE (draft_id uuid, shown_hash text, draft_state text, channel text, kind text, risk_class text, target jsonb)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT pv.preview_for, pv.payload ->> 'hash', d.state, d.channel, d.kind, d.risk_class, d.target
  FROM outbox.items pv JOIN outbox.items d ON d.id = pv.preview_for
  WHERE pv.kind = 'approval_preview' AND pv.provider_id = p_provider_id AND pv.preview_for IS NOT NULL
$$;

REVOKE ALL ON FUNCTION outbox.outbox_preview_lookup(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_preview_lookup(text) TO context_dispatcher;

RESET ROLE;
