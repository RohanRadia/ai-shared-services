-- One-shot acknowledgement of the reviewed historical IMAP quarantine rows
-- (c-16b / Security Reviewer §14.18). Run as context_migrator or ops after migrate
-- 014 has been applied. Never run as context_writer. Does not touch
-- checkpoints and is not --reset-checkpoint.
--
-- Covers skipped UIDs 15414, 118126, 119450 and PARSE 119409.
-- 15414 and 118126 are backfilled by 014 if they were missing; this
-- statement is still idempotent (acknowledged_at IS NULL guard).
--
-- After this runs, degraded_detail is cleared only if no unacknowledged
-- ingest_quarantine rows remain for email.

BEGIN;

UPDATE ingest_quarantine
SET acknowledged_at = now(),
    acknowledged_by = 'ops',
    ack_reason = 'INBOX UID 15414: skipped at 2026-11-23 08:57:05Z under the pre-SA-448 abort-the-pass behaviour; no POISN row was written at the time. Reviewed and accepted as a historical skip under Security Reviewer §14.14, §14.16 and §14.17.'
WHERE source = 'email'
  AND item_id = 'b6d63f570568'
  AND uid = 15414
  AND acknowledged_at IS NULL;

UPDATE ingest_quarantine
SET acknowledged_at = now(),
    acknowledged_by = 'ops',
    ack_reason = 'INBOX UID 118126: skipped at 2026-11-23 10:51:17Z on the pre-c-13 worker; no POISN row was written at the time. Reviewed and accepted as a historical skip under Security Reviewer §14.14, §14.16 and §14.17.'
WHERE source = 'email'
  AND item_id = 'f69ede0290e7'
  AND uid = 118126
  AND acknowledged_at IS NULL;

UPDATE ingest_quarantine
SET acknowledged_at = now(),
    acknowledged_by = 'ops',
    ack_reason = 'INBOX UID 119450: listed-but-not-returned; POISN row 1121f5635e4b written at 2026-11-23 12:39:01Z after a durable skip (SA-448 proven live). Reviewed and accepted under Security Reviewer §14.14, §14.16 and §14.17.'
WHERE source = 'email'
  AND item_id = '1121f5635e4b'
  AND uid = 119450
  AND acknowledged_at IS NULL;

UPDATE ingest_quarantine
SET acknowledged_at = now(),
    acknowledged_by = 'ops',
    ack_reason = 'INBOX UID 119409: PARSE (unknown charset) row 80b4ddd1e9c4 first_seen 2026-11-23 11:38:35Z. Reviewed and accepted under Security Reviewer §14.16 (and recorded in §14.14 / §14.17). Left unacked this would keep observe red after the three skipped UIDs are acknowledged.'
WHERE source = 'email'
  AND item_id = '80b4ddd1e9c4'
  AND uid = 119409
  AND acknowledged_at IS NULL;

-- Assertion (Security Reviewer §14.19 must-fix): in this same transaction, exactly the
-- four reviewed rows must exist for source email and all must now be
-- acknowledged. Anything else raises, which rolls the whole transaction back
-- (no ack, no degraded_detail clear).
DO $$
DECLARE
    n_present integer;
    n_acked   integer;
BEGIN
    SELECT count(*),
           count(*) FILTER (WHERE acknowledged_at IS NOT NULL)
      INTO n_present, n_acked
      FROM ingest_quarantine
     WHERE source = 'email'
       AND ((item_id = 'b6d63f570568' AND uid = 15414)
         OR (item_id = 'f69ede0290e7' AND uid = 118126)
         OR (item_id = '1121f5635e4b' AND uid = 119450)
         OR (item_id = '80b4ddd1e9c4' AND uid = 119409));
    IF n_present <> 4 OR n_acked <> 4 THEN
        RAISE EXCEPTION 'ack assertion failed: % of 4 reviewed rows present, % acknowledged; rolling back',
            n_present, n_acked;
    END IF;
END
$$;

-- Clear the email degrade only when nothing unacknowledged remains.
-- The checkpoint poison / skipped list is not modified.
UPDATE source_health
SET degraded_detail = NULL,
    status = CASE WHEN status = 'degraded' THEN 'ok' ELSE status END,
    updated_at = now()
WHERE source = 'email'
  AND NOT EXISTS (
      SELECT 1
      FROM ingest_quarantine q
      WHERE q.source = 'email'
        AND q.acknowledged_at IS NULL
  );

COMMIT;
