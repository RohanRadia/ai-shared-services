-- Round 86 (t422u): a migrator-only, flag-gated enable of the two send channels (email and
-- whatsapp) for the Round 84 test window. Forward-only; 046 and earlier are not edited.
--
-- This is the 045/046-style alternative to the owner running `context outbox-control enable`
-- on a terminal. The owner CLI and outbox.outbox_control_enable are unchanged: that function
-- stays EXECUTE context_owner only, and context_migrator gets no EXECUTE on it.
--
-- NOTHING in this file sends a message, enables a channel, opens or closes the class A gate,
-- opens the R gate, inserts an approval, widens the allowlist, or changes outbox.limits
-- (r_daily_cap 5, r_hold_seconds 120 stay), the post-send notice or outbox_control_disable.
-- Applying it only adds one function and one record table. A channel is enabled only by an
-- explicit call of outbox_control_enable_allowlist, which the migrate job makes only when
-- CHANNEL_ENABLE_ALLOWLIST is exactly "true" with a valid CHANNEL_ENABLE_ALLOWLIST_VERIFIED_BY
-- (cmd/context/channel_allowlist.go, off by default and unset in Terraform).
--
-- outbox_control_enable_allowlist(actor, verified_by): context_migrator (and context_owner)
-- only, session user checked (a bootstrap or superuser session is not_permitted). It names the
-- two channels itself, 'email' and 'whatsapp', and takes no channel argument; it never reads or
-- writes any other outbox.control row. Each channel that is off is enabled exactly as
-- outbox_control_enable does (consecutive_errors 0, tripped_code NULL), with reason
-- t422u_test_window, a row in outbox.channel_enable_opens (actor, verified_by) and one
-- kill_switch audit event (codes only, via migrate_hook). Only while the test window is
-- enforced and the allowlist is not empty, and only after the audit chain verifies against the
-- recorded tip (anchor_missing / chain_verify_failure raise, as for outbox_control_enable).
-- Both already on is ok with already_enabled and changes nothing.
--
-- Every send still needs everything it needed before: the per-message R card tap bound to the
-- hash, the 120 s hold, the post-send notice, the caps, the class A gate and eligibility, the
-- test-window allowlist and slots, and the dispatcher flags, credentials and egress, none of
-- which this file touches. Disable (outbox_control_disable, trips) is unchanged and still turns
-- a channel off at any time.
--
-- NEW GRANTS (every one in this file; a function in schema outbox, no table privilege):
--   context_migrator : EXECUTE outbox_control_enable_allowlist
--   context_owner    : EXECUTE outbox_control_enable_allowlist

SET LOCAL ROLE context_outbox_owner;
-- Belt and braces (025, 036, 041, 046): no new function is executable by PUBLIC.
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. The record of each enable (immutable, like outbox.class_a_gate_opens) -----------------------
CREATE TABLE outbox.channel_enable_opens (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  channel     text NOT NULL CHECK (channel IN ('email', 'whatsapp')),
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  reason      text NOT NULL CHECK (reason ~ '^[a-z0-9_]{1,40}$'),
  opened_at   timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER channel_enable_opens_no_update BEFORE UPDATE OR DELETE ON outbox.channel_enable_opens
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER channel_enable_opens_no_truncate BEFORE TRUNCATE ON outbox.channel_enable_opens
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();

-- 2. The enable ------------------------------------------------------------------------------------
-- ok=true reasons: opened (at least one channel was enabled now), already_enabled (both were on;
-- nothing changes). ok=false reasons (nothing changes): window_not_enforced, allowlist_empty,
-- no_row.
CREATE FUNCTION outbox.outbox_control_enable_allowlist(p_actor text, p_verified_by text)
RETURNS TABLE (ok boolean, reason text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v_channels constant text[] := ARRAY['email', 'whatsapp'];
  v_channel text;
  v_rows integer;
  v_off text[];
  v_ok boolean;
  v_tip_id bigint;
  v_tip_hash text;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF session_user NOT IN ('context_migrator', 'context_owner') THEN
    RAISE EXCEPTION 'not_permitted';
  END IF;
  IF p_verified_by IS NULL OR pg_catalog.char_length(pg_catalog.btrim(p_verified_by)) NOT BETWEEN 3 AND 200
     OR p_verified_by ~ '[\r\n]' THEN
    RAISE EXCEPTION 'verified_by_required';
  END IF;
  -- Lock exactly the two rows, in a fixed order; no other channel is read.
  SELECT pg_catalog.count(*) INTO v_rows FROM (
    SELECT 1 FROM outbox.control c WHERE c.channel = ANY (v_channels) ORDER BY c.channel FOR UPDATE
  ) l;
  IF v_rows <> 2 THEN
    RETURN QUERY SELECT false, 'no_row'::text;
    RETURN;
  END IF;
  SELECT pg_catalog.array_agg(c.channel ORDER BY c.channel) INTO v_off
  FROM outbox.control c WHERE c.channel = ANY (v_channels) AND NOT c.enabled;
  IF v_off IS NULL THEN
    RETURN QUERY SELECT true, 'already_enabled'::text;
    RETURN;
  END IF;
  -- Only for the test window: never while it is not enforced or the allowlist is empty.
  IF NOT outbox._test_window_enforced() THEN
    RETURN QUERY SELECT false, 'window_not_enforced'::text;
    RETURN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM outbox.test_allowlist) THEN
    RETURN QUERY SELECT false, 'allowlist_empty'::text;
    RETURN;
  END IF;
  -- As strict as outbox_control_enable: the audit chain verifies against the recorded tip.
  SELECT a.tip_id, a.tip_hash INTO v_tip_id, v_tip_hash FROM send_audit.tip_anchor a WHERE a.singleton;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'anchor_missing';
  END IF;
  SELECT v.ok INTO v_ok FROM send_audit.audit_verify(v_tip_id, v_tip_hash) v;
  IF NOT v_ok THEN
    RAISE EXCEPTION 'chain_verify_failure';
  END IF;
  FOREACH v_channel IN ARRAY v_off LOOP
    UPDATE outbox.control c
    SET enabled = true, reason = 't422u_test_window', changed_by = p_actor, changed_at = pg_catalog.now(),
        consecutive_errors = 0, tripped_code = NULL
    WHERE c.channel = v_channel AND NOT c.enabled;
    INSERT INTO outbox.channel_enable_opens (channel, actor, verified_by, reason)
    VALUES (v_channel, p_actor, pg_catalog.btrim(p_verified_by), 't422u_test_window');
    PERFORM send_audit.audit_append(NULL, p_actor, outbox._caller_class(), 'kill_switch', NULL, NULL, v_channel, NULL, NULL,
                                    pg_catalog.jsonb_build_object('enabled', true, 'reason', 't422u_test_window',
                                                                  'via', 'migrate_hook'));
  END LOOP;
  RETURN QUERY SELECT true, 'opened'::text;
END
$$;

-- 3. Grants ----------------------------------------------------------------------------------------
REVOKE ALL ON FUNCTION outbox.outbox_control_enable_allowlist(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_control_enable_allowlist(text, text) TO context_migrator, context_owner;

RESET ROLE;
