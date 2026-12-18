-- Round 94: one SELECT-only SECURITY DEFINER function so context_retention
-- can read the three test-window slot item states (slot, state, result_code,
-- consumed_at, timestamps, hash) without table privilege on outbox.items
-- and without bodies, recipients, raw MIME, Message-ID or secrets.
-- EXECUTE is granted to context_retention only. No other grant or IAM change.
-- This file is not applied in Round 94; it ships in a PR for later approval.

SET LOCAL ROLE context_outbox_owner;

CREATE FUNCTION outbox.outbox_item_state()
RETURNS TABLE (
  slot smallint,
  state text,
  result_code text,
  consumed_at timestamptz,
  created_at timestamptz,
  bound_at timestamptz,
  approved_at timestamptz,
  claimed_at timestamptz,
  sent_at timestamptz,
  terminal_at timestamptz,
  lease_until timestamptz,
  hash text
)
LANGUAGE plpgsql
VOLATILE
SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  RAISE LOG 'outbox.outbox_item_state session_user=% at=%', session_user, pg_catalog.clock_timestamp();
  RETURN QUERY
    SELECT t.slot,
           i.state,
           i.result_code,
           t.consumed_at,
           i.created_at,
           t.bound_at,
           i.approved_at,
           i.claimed_at,
           i.sent_at,
           i.terminal_at,
           i.lease_until,
           i.content_sha256
      FROM outbox.test_window_slots t
      LEFT JOIN outbox.items i ON i.id = t.draft_id
     ORDER BY t.slot;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_item_state() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_item_state() TO context_retention;

RESET ROLE;
