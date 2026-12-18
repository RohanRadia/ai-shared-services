-- Round 76 (SA-RPT-83): an SMTP 250 for a real Option R post-send notice is "accepted for
-- submission, delivery unconfirmed", never "sent". Forward-only; 036 to 043 are not edited.
--
-- Why: round 74 showed that Apple's submission server can answer 250 at the end of DATA and
-- bounce the message later (550 5.7.1 [CS101]). The notice mailer marked the queue row 'sent'
-- on that 250, which claimed an inbox delivery nobody observed. The self-test already records
-- the same outcome as unconfirmed / smtp_accepted (043); this file does the same for the real
-- notice queue.
--
-- 038's gate is unchanged: outbox_claim refuses an R row (notice_unsent) while any
-- send_notices row is 'queued'. An 'unconfirmed' row is not 'queued', so a notice that the
-- submission server accepted unblocks the next R send exactly as 'sent' did, without
-- pretending it was delivered. A definite SMTP refusal leaves the row 'queued' (still blocks).
--
-- What this changes
--   1. outbox.send_notices.state may also be 'unconfirmed'; the update guard allows
--      queued -> unconfirmed as well as queued -> sent (no other move, no column rewrite).
--      sent_at is the submission time for both.
--   2. send_audit.events accepts 'notice_unconfirmed' (detail: notice id and code
--      smtp_accepted only; no recipient, subject, body or credential).
--   3. New outbox_notice_mark_unconfirmed(uuid): queued -> unconfirmed and the audit event in
--      one transaction (a failing append rolls the mark back).
--
-- GRANT CHANGES: GRANT EXECUTE outbox_notice_mark_unconfirmed(uuid) TO context_approval only
-- (PUBLIC revoked). REVOKE EXECUTE outbox_notice_mark_sent(uuid) FROM context_approval, so no
-- login role can record a notice as delivered any more. No table privilege, no dispatcher,
-- mcp, writer, ops or bot grant.

SET LOCAL ROLE context_outbox_owner;

-- 1. Queue state ------------------------------------------------------------------------------
ALTER TABLE outbox.send_notices DROP CONSTRAINT send_notices_state_check;
ALTER TABLE outbox.send_notices ADD CONSTRAINT send_notices_state_check
  CHECK (state IN ('queued', 'sent', 'unconfirmed'));

CREATE OR REPLACE FUNCTION outbox.send_notices_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF OLD.state <> 'queued' OR NEW.state NOT IN ('sent', 'unconfirmed') OR NEW.id <> OLD.id OR NEW.draft_id <> OLD.draft_id
     OR NEW.channel <> OLD.channel OR NEW.hash_prefix <> OLD.hash_prefix OR NEW.queued_at <> OLD.queued_at THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  RETURN NEW;
END
$$;

-- 2. Audit vocabulary ---------------------------------------------------------------------------
ALTER TABLE send_audit.events DROP CONSTRAINT events_event_check;
ALTER TABLE send_audit.events ADD CONSTRAINT events_event_check
  CHECK (event IN ('created', 'approved', 'rejected', 'claimed', 'provider_ack', 'linked', 'unknown', 'failed',
                   'cancelled', 'expired', 'kill_switch', 'policy_denied',
                   'approval_requested', 'approval_consumed', 'approval_gate', 'passkey_enrol_token', 'passkey_enrolled', 'passkey_revoked',
                   'notice_sent', 'notice_selftest_claimed', 'notice_selftest_sent', 'notice_selftest_failed',
                   'notice_selftest_retry_allowed', 'notice_selftest_unconfirmed', 'notice_unconfirmed'));

-- 3. Mark a notice accepted for submission (SMTP 250), delivery unconfirmed -----------------------
CREATE FUNCTION outbox.outbox_notice_mark_unconfirmed(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  n outbox.send_notices%ROWTYPE;
  i outbox.items%ROWTYPE;
BEGIN
  UPDATE outbox.send_notices q SET state = 'unconfirmed', sent_at = pg_catalog.now()
  WHERE q.id = p_id AND q.state = 'queued' RETURNING q.* INTO n;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  SELECT it.* INTO i FROM outbox.items it WHERE it.id = n.draft_id;
  PERFORM send_audit.audit_append(n.draft_id, 'approval_service', 'approval_service', 'notice_unconfirmed', NULL, NULL,
                                  n.channel, i.risk_class, i.content_sha256,
                                  pg_catalog.jsonb_build_object('notice', n.id::text, 'code', 'smtp_accepted'));
  RETURN true;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_notice_mark_unconfirmed(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_notice_mark_unconfirmed(uuid) TO context_approval;

REVOKE EXECUTE ON FUNCTION outbox.outbox_notice_mark_sent(uuid) FROM context_approval;

RESET ROLE;
