-- MS-10c: R notice hardening (Security Reviewer 70-r1). Forward-only; 036 to 039 are not edited.
--
-- 1. outbox_notice_pending also returns the email subject (payload->>'subject', and nothing
--    else from the payload). The notice mailer puts the draft's recipients and subject (email)
--    or the handle (WhatsApp) in the notice; it never gets the body, the raw MIME, the draft's
--    Message-ID or any other payload field from this function. The OUT columns change, so the
--    function is dropped and created again (CREATE OR REPLACE cannot change a return type).
-- 2. send_audit.events accepts a 'notice_sent' event. outbox_notice_mark_sent appends it, in the
--    same transaction as the queued -> sent update (a failing append rolls the mark back). The
--    detail is the notice id only: no recipient, subject, body or credential.
--
-- GRANT CHANGES: none net. EXECUTE on outbox_notice_pending(integer) is re-granted to
-- context_approval only (PUBLIC revoked; dispatcher, mcp, writer and bots have none).
-- outbox_notice_mark_sent(uuid) keeps its grants (CREATE OR REPLACE).

SET LOCAL ROLE context_outbox_owner;

ALTER TABLE send_audit.events DROP CONSTRAINT events_event_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_event_check
  CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked', 'unknown', 'failed',
                   'cancelled', 'expired', 'kill_switch', 'policy_denied',
                   'approval_requested', 'approval_consumed', 'approval_gate', 'passkey_enrol_token', 'passkey_enrolled', 'passkey_revoked',
                   'notice_sent'));

DROP FUNCTION outbox.outbox_notice_pending(integer);
CREATE FUNCTION outbox.outbox_notice_pending(p_limit integer DEFAULT 10)
RETURNS TABLE (id uuid, draft_id uuid, channel text, hash_prefix text, target jsonb, queued_at timestamptz, item_state text,
               subject text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  -- Only the target (who) and the subject are returned. Never the message text, the raw message or the
  -- draft's Message-ID.
  SELECT n.id, n.draft_id, n.channel, n.hash_prefix, i.target, n.queued_at, i.state,
         i.payload ->> 'subject'
  FROM outbox.send_notices n JOIN outbox.items i ON i.id = n.draft_id
  WHERE n.state = 'queued' ORDER BY n.queued_at LIMIT GREATEST(1, LEAST(COALESCE(p_limit, 10), 50))
$$;
REVOKE ALL ON FUNCTION outbox.outbox_notice_pending(integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_notice_pending(integer) TO context_approval;

CREATE OR REPLACE FUNCTION outbox.outbox_notice_mark_sent(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  n outbox.send_notices%ROWTYPE;
  i outbox.items%ROWTYPE;
BEGIN
  UPDATE outbox.send_notices q SET state = 'sent', sent_at = pg_catalog.now()
  WHERE q.id = p_id AND q.state = 'queued' RETURNING q.* INTO n;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  SELECT it.* INTO i FROM outbox.items it WHERE it.id = n.draft_id;
  PERFORM send_audit.audit_append(n.draft_id, 'approval_service', 'approval_service', 'notice_sent', NULL, NULL,
                                  n.channel, i.risk_class, i.content_sha256,
                                  pg_catalog.jsonb_build_object('notice', n.id::text));
  RETURN true;
END
$$;

RESET ROLE;
