-- BUI-28 (SA-RPT-117 s5 Q3 / s7): END the Round 84 / t422u test window. Forward-only; 057 and
-- earlier are not edited.
--
-- Authority (recorded as verified_by in outbox.test_window_ends, below): Context Owner, primary bot chat
-- question card, 11 Dec 2026 08:53 GMT, answering Security Reviewer's s7 question ("anything approved on the
-- card may go to anyone the system already trusts: 90-day correspondents, contacts, owner-confirmed
-- addresses; bots never get approve rights"): "Yes, remove the test-only limit".
--
-- What this file does, in this migration's own transaction:
--   0. Revokes EXECUTE on outbox_approve_token (the token approval path) from context_mcp and
--      PUBLIC, asserts no login role can run it, and fails (approve_token_row_live) if an
--      owner_token row is approved and unexpired (BUI28-M3; see step 0 below).
--   1. Creates outbox.test_window_ends (append-only: id, verified_by with the same CHECK as
--      outbox.test_window_approvals, actor, ended_at), guarded like every 046 table: UPDATE, DELETE
--      and TRUNCATE are refused for everyone by outbox.test_window_immutable(). No login role gets
--      any privilege on it (the outbox schema's no-table-privilege model, 025).
--   2. If outbox.test_window is enforced (or its row is missing, which 046 reads as enforced):
--      sets enforced = false, changed_at = now(), records one test_window_ends row and appends one
--      approval_gate audit event (gate test_window, enforced false; codes only, no address).
--      046's guard refuses every UPDATE, so the UPDATE runs as the table owner
--      (context_outbox_owner) between ALTER TABLE ... DISABLE TRIGGER test_window_no_update and
--      ENABLE TRIGGER, inside this transaction: the disabled state is never visible to another
--      session, and a failure rolls everything back with the trigger enabled. The file then
--      asserts both 046 guards are enabled again. A missing row is inserted as enforced = false
--      (INSERT is not guarded; nothing else inserts there).
--   3. If the window is already not enforced: writes nothing (no end row, no audit event). The
--      migration is still valid and is recorded as applied.
--
-- After this file outbox._test_window_enforced() is false, so outbox_claim (055) skips
-- _test_window_check and the slot consumption, and the dispatchers' Go checks
-- (internal/testwindow) pass every recipient. Every other claim rule is unchanged and still
-- applies: the kill switch (outbox.control), the content-hash re-check, the class A gate for class
-- A and F, the approval for this exact digest (R: class A or F only, R gate open, r_daily_cap),
-- the 120 s R hold, the post-send notice row (059 makes it conditional), the send caps, the class F daily cap, and the
-- dispatchers' claim-time class A eligibility re-check (ClassAEligibleIdentity: owner-confirmed,
-- 90-day outbound to that exact handle, or, email only, a CardDAV card).
--
-- NOT touched: outbox.limits, the class A gate row, the outbox.control rows (email/whatsapp
-- enabled flags), the allowlist, the slots, the R/P approval and request functions, the self-chat
-- revocation, outbox_claim, every function and every grant except the outbox_approve_token
-- revoke (step 0, BUI28-M3). No new function, grant, env var, Terraform,
-- GCE metadata key or secret (so the alert-bridge deny-list is unchanged).
--
-- ORDER (operational, deliberately not encoded in SQL: a SQL check on channel state would brick
-- migrate): 047's outbox_control_enable_allowlist works only while the window is enforced. Apply
-- 058 only AFTER the separate, reviewed 047 WhatsApp enable run (SA-RPT-117 s5 Q2) has happened,
-- or after it has been decided not to run it. After 058 the 047 hook returns window_not_enforced
-- and writes nothing (as do the 048/052-056 hooks); re-enabling a channel after a trip or a
-- disable is the owner CLI only (`context outbox-control enable`, context_owner at a terminal).
-- 046's outbox_class_a_gate_open_allowlist likewise refuses (window_not_enforced) while the gate
-- is closed; a closed gate is reopened only with `context outbox-control class-a-open`.
--
-- Residuals (Security Reviewer SA-RPT-117 R1-R4, ruled in SA-RPT-118 / review 114-r2):
--   R1 No post-send "sent as you" notice email since #106 (Round 106c, t336u); accepted by the owner
--      (SA-RPT-108). Real sends now have no detective mail: the card, the 120 s hold, the 5 a day
--      cap, the kill switch and the audit chain remain. BUI28-M4 (the claim kept queueing a notice
--      and then refused every card send while it stayed queued) is fixed by migration 059, applied
--      in the same migrate: outbox.notice_policy (required = false, t336u) and the stale row retired.
--   R2 The class A gate stays open with reason test_allowlist_open. It was opened assuming the
--      window limited recipients; from here it is the real gate for every class-A-eligible
--      recipient. Kept open per the owner's 08:53 answer. 058 does not change it.
--   R3 Ruled NOT a blocker (SA-RPT-118 s5.3): the device-id spike and the phone-only decision
--      (SA-RPT-43 C-1 / R61-F2) protect self-chat approval, which stays revoked in SQL (046) and
--      off (SELFCHAT_APPROVAL_ENABLED); they are a hard precondition only for ever re-granting
--      outbox_approve_selfchat. WhatsApp to class-A-eligible recipients is approved by the R card
--      only (RUNBOOK "Enabling a send channel" step 5).
--   R4 Class F (attachment) email still needs every recipient class-A eligible and Route A staging
--      with the owner's ADC (`context attach-stage`); otherwise policy_blocked, and a plain email
--      to an ineligible address is class B, which no path can approve.
--   M3 FIXED HERE (step 0): the token approval path (outbox_approve_token, approval path
--      owner_token, via ctx-approve and an owner-approver registry entry) was blocked only by the
--      window (test_slot_needs_r). 058 revokes EXECUTE from context_mcp and PUBLIC before it ends
--      the window, asserts that no login role can run it, and refuses to apply (writing nothing)
--      while a token-approved row is still claimable; the MCP server also loads any entry
--      holding an approve tool as default-deny and refuses approve_draft for every client. The R
--      card is the only approval path while P is off.
--
-- NEW GRANTS: none. REVOKED: EXECUTE on outbox.outbox_approve_token(uuid, text, text) from
-- context_mcp and PUBLIC. NEW OBJECTS: table outbox.test_window_ends and its two guard triggers.

SET LOCAL ROLE context_outbox_owner;

-- 0. BUI28-M3 (SA-RPT-118 s5.2): the token approval path is switched off in the database BEFORE
-- the window ends, in this same transaction. outbox_approve_token (025, replaced in 029; approval
-- path owner_token) skips the R card, the 120 s hold, r_daily_cap and the notice gate, and before
-- this file only the window kept such a row from being claimed (test_slot_needs_r). 025 granted
-- EXECUTE to context_mcp alone (PUBLIC was revoked there and by default privileges; no later
-- migration grants it), so both are revoked here. The function is kept (no DROP: the old audit
-- rows name its path) and nobody but its NOLOGIN owner can run it. reject_draft
-- (outbox_reject) is unchanged. The assertion below fails the migration if any login role
-- (other than a superuser, which bypasses every privilege anyway) can still execute it, through
-- a direct grant, PUBLIC or an inherited membership.
REVOKE EXECUTE ON FUNCTION outbox.outbox_approve_token(uuid, text, text) FROM PUBLIC, context_mcp;

DO $$
DECLARE
  v_fn constant regprocedure := 'outbox.outbox_approve_token(uuid, text, text)'::regprocedure;
  v_bad text;
BEGIN
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper
    AND pg_catalog.has_function_privilege(r.oid, v_fn, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'approve_token_still_executable: %', v_bad;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(p.proacl) a
             WHERE p.oid = v_fn AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner) THEN
    RAISE EXCEPTION 'approve_token_still_granted';
  END IF;
  -- A token-approved row that is still claimable would be sendable the moment the window ends
  -- (only test_slot_needs_r stopped it). None should exist (no owner-approver token has been
  -- issued); if one does, the migration stops (SA-RPT-118 s6 stop rule) and writes nothing.
  IF EXISTS (SELECT 1 FROM outbox.items i
             WHERE i.approval_path = 'owner_token' AND i.state = 'approved'
               AND i.approved_expires_at > pg_catalog.now()) THEN
    RAISE EXCEPTION 'approve_token_row_live';
  END IF;
END
$$;

-- 1. The record of the end (immutable, like outbox.class_a_gate_opens) ---------------------------
CREATE TABLE outbox.test_window_ends (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  verified_by text NOT NULL CHECK (pg_catalog.char_length(pg_catalog.btrim(verified_by)) BETWEEN 3 AND 200
                                   AND verified_by !~ '[\r\n]'),
  actor       text NOT NULL CHECK (actor ~ '^[a-z0-9_.:-]{1,64}$'),
  ended_at    timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER test_window_ends_no_update BEFORE UPDATE OR DELETE ON outbox.test_window_ends
  FOR EACH ROW EXECUTE FUNCTION outbox.test_window_immutable();
CREATE TRIGGER test_window_ends_no_truncate BEFORE TRUNCATE ON outbox.test_window_ends
  FOR EACH STATEMENT EXECUTE FUNCTION outbox.test_window_immutable();
REVOKE ALL ON TABLE outbox.test_window_ends FROM PUBLIC;

-- 2. End the window (once; a no-op when it is already not enforced) ------------------------------
DO $$
DECLARE
  v_enforced boolean;
  v_found boolean;
BEGIN
  SELECT w.enforced INTO v_enforced FROM outbox.test_window w WHERE w.singleton FOR UPDATE;
  v_found := FOUND;
  IF v_found AND NOT v_enforced THEN
    RETURN;
  END IF;
  IF v_found THEN
    ALTER TABLE outbox.test_window DISABLE TRIGGER test_window_no_update;
    UPDATE outbox.test_window w SET enforced = false, changed_at = pg_catalog.now() WHERE w.singleton AND w.enforced;
    ALTER TABLE outbox.test_window ENABLE TRIGGER test_window_no_update;
  ELSE
    INSERT INTO outbox.test_window (singleton, enforced) VALUES (true, false);
  END IF;
  INSERT INTO outbox.test_window_ends (verified_by, actor)
  VALUES ('Context Owner, primary bot chat question card 11 Dec 2026 08:53 GMT: Yes, remove the test-only limit (BUI-28, SA-RPT-117 s7)',
          'migration');
  PERFORM send_audit.audit_append(NULL, 'migration', outbox._caller_class(), 'approval_gate', NULL, NULL, NULL, NULL, NULL,
                                  pg_catalog.jsonb_build_object('gate', 'test_window', 'enforced', false,
                                                                'reason', 'bui28_window_end', 'via', 'migration'));
END
$$;

-- The 046 guards are enabled again (fail the migration otherwise), and the window reads as ended.
DO $$
BEGIN
  IF (SELECT pg_catalog.count(*) FROM pg_catalog.pg_trigger t
      WHERE t.tgrelid = 'outbox.test_window'::regclass
        AND t.tgname IN ('test_window_no_update', 'test_window_no_truncate') AND t.tgenabled = 'O') <> 2 THEN
    RAISE EXCEPTION 'test_window_guard_disabled';
  END IF;
  IF outbox._test_window_enforced() THEN
    RAISE EXCEPTION 'test_window_still_enforced';
  END IF;
END
$$;

RESET ROLE;
