-- BUI-28 r6 (Security Reviewer SA-RPT-122): in-chat owner approval. Forward-only; 059 and earlier are not
-- edited (058's revoke of outbox_approve_token stays exactly as it is, and is re-asserted below).
--
-- Authority (SA-RPT-122 "Authority", verified by Security Reviewer in primary bot transcript 00000000): Context Owner,
-- pos 2500, 11 Dec 2026 12:14:10 GMT, in reply to a question card that spelled out the bot-approval
-- residual: "Just ask me here man, stop making this so complicated." primary bot (pos 2502) told him: "I
-- show you the message, you say yes, and it goes out." Scope: primary bot only, class A/F, per message.
--
-- The flow: primary bot (MCP client primary-bot-drafter) drafts, shows the owner the full rendered draft in the primary bot's
-- chat, the owner says yes to that draft, and primary bot calls approve_with_owner_words with the draft id, the
-- full content hash and verified_by {ash_position, timestamp, exact_words}. This file adds the one
-- SQL function that tool calls.
--
-- What this file does, in this migration's own transaction:
--   1. outbox.approvals gains owner_words jsonb (NULL for every other method). auth_method may be
--      'owner_words', approval_channel may be 'ash_chat', and the combination check gains exactly
--      one arm: evidence R, owner_words, ash_chat, no credential, hold_until set, owner_words set.
--      approvals_guard (036) already freezes every column but consumed_at, so the stored words are
--      immutable. A unique index refuses the same primary bot message (position + timestamp) twice: one
--      yes approves one draft.
--   2. outbox.outbox_approve_owner_words(p_draft_id, p_content_sha256, p_actor, p_verified_by):
--      SECURITY DEFINER, search_path pinned, EXECUTE context_mcp only (PUBLIC revoked). Checks, in
--      order (codes; a refusal after the draft is found is audited policy_denied, codes only):
--        - p_actor is exactly 'primary-bot-drafter' (defence in depth under the MCP registry rule
--          and the handler check; the MCP actor is the registry entry name) else not_permitted;
--        - p_content_sha256 is 64 lower-case hex (a prefix is refused) else invalid_argument;
--        - p_verified_by is an object with exactly ash_position (integer 1..2^53-1), timestamp
--          (ISO-8601 with a zone, at most 40 characters) and exact_words (1..500 characters, not
--          blank, no control character but newline and tab, no bidi/zero-width/line-separator)
--          else verified_by_invalid;
--        - the draft exists, is not an approval preview and was created by p_actor, else not_found
--          (another client's draft looks missing);
--        - state draft (already_terminal / not_draft), not expired (draft_expired);
--        - the full hash equals items.content_sha256 and the recomputed content_digest (the
--          outbox_approve_token / _approve comparison) else hash_mismatch;
--        - the channel's kill switch row is enabled (channel_disabled);
--        - class A or F only (class_a_only); the class_a gate is open (class_a_gate_closed);
--        - the R method gate is open (r_not_enabled): owner words are R evidence (below), and the
--          claim cancels an R row while that gate is closed, so it is refused here first;
--        - the owner's words are not dated in the future (more than 60 seconds ahead: verified_by_invalid)
--          or before the draft existed (more than 60 seconds before created_at: words_before_draft);
--          a yes to "this draft" cannot predate it;
--        - the same primary bot message was not used before (words_reused);
--        - the shared daily cap (r_daily_cap, below).
--      Then, like 048's pre-approve: supersedes any pending request for the draft, writes an
--      approval_requests row (method R, state approved, random nonce/link hashes) and the approval
--      (evidence R, auth_method owner_words, approval_channel ash_chat, hold_until = now() +
--      r_hold_seconds (120), owner_words = the validated verified_by), moves the item to approved
--      (approved_by owner_words, approval_path owner_card, approved TTL as for the card) and
--      appends one 'approved' audit event.
--   3. Asserts: context_mcp can execute the new function and no other non-superuser login role
--      can; nothing but the owner holds a grant on it; outbox_approve_token is still executable by
--      no login role (058 intact).
--
-- Why evidence R and approval_path owner_card (no change to outbox_claim): 059's claim treats an
-- owner_card row exactly as the card: it skips the row while approvals.hold_until is in the future
-- (so cancel_draft during the 120 s hold voids it), requires the approval row for this digest,
-- re-checks the class A gate, the R gate, class A/F and r_daily_cap on consumption, and follows
-- outbox.notice_policy (seeded not required by 059: no notice is queued or waited for). Evidence R
-- is the owner-accepted non-cryptographic class (the card tap is R too); auth_method and
-- approval_channel say which R it was. outbox_approval_orphans' checks hold for these rows (a
-- request, an approval, an 'approved' event naming the request).
--
-- The shared daily cap. outbox.limits r_daily_cap (5) is unchanged. Before this file the card
-- counted only evidence-R approvals approved today and the claim only evidence-R consumptions.
-- This function counts EVERY approval made today (Europe/London day): every outbox.approvals row
-- (card tap, passkey, pre-approve hooks and owner words alike) plus every item approved today on
-- the token or self-chat paths (which have no approvals row), and refuses at r_daily_cap. Owner
-- words are evidence R, so they count toward the card's own check and the claim's. The function
-- serialises on its own advisory lock; a card tap racing it is the existing 055 behaviour.
--
-- What is stored where. approvals.owner_words keeps verified_by verbatim (transcript position,
-- timestamp as given, the owner's exact words). send_audit.audit_append accepts only short codes,
-- numbers and booleans in detail (025), so the 'approved' event carries ash_pos, words_at (the
-- timestamp normalised to UTC, second precision), words_sha256 (SHA-256 of the exact words as
-- UTF-8) and words_len: the chain is tamper-evident over the words, and Security Reviewer's 24 h retro
-- hashes the words at that transcript position and compares. No message body, subject or
-- recipient address is written by this function anywhere but where the draft already holds it.
--
-- NOT touched: outbox_claim, the card and passkey functions, outbox.limits, the gates, the control
-- rows, the notice policy, the test window, outbox_approve_token (still revoked).
--
-- NEW GRANTS: context_mcp : EXECUTE outbox_approve_owner_words(uuid, text, text, jsonb). Nothing else.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. The approval row --------------------------------------------------------------------------------
ALTER TABLE outbox.approvals ADD COLUMN owner_words jsonb;

ALTER TABLE outbox.approvals DROP CONSTRAINT approvals_auth_method_check;
ALTER TABLE outbox.approvals DROP CONSTRAINT approvals_approval_channel_check;
ALTER TABLE outbox.approvals DROP CONSTRAINT approvals_evidence_combo_check;
ALTER TABLE outbox.approvals
  ADD CONSTRAINT approvals_auth_method_check
    CHECK (auth_method IN ('webauthn', 'card_tap', 't422u_preapprove', 'ms08c_test', 'ms08c_cloud_test', 'owner_words')),
  ADD CONSTRAINT approvals_approval_channel_check
    CHECK (approval_channel IN ('grok_app_link', 'migrate_hook', 'ash_chat')),
  ADD CONSTRAINT approvals_evidence_combo_check
    CHECK (
      (evidence_type = 'P' AND auth_method = 'webauthn' AND approval_channel = 'grok_app_link'
       AND credential_ref IS NOT NULL AND hold_until IS NULL)
      OR (evidence_type = 'R' AND auth_method = 'card_tap' AND approval_channel = 'grok_app_link'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 't422u_preapprove' AND approval_channel = 'migrate_hook'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 'ms08c_test' AND approval_channel = 'migrate_hook'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 'ms08c_cloud_test' AND approval_channel = 'migrate_hook'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
      OR (evidence_type = 'R' AND auth_method = 'owner_words' AND approval_channel = 'ash_chat'
          AND credential_ref IS NULL AND hold_until IS NOT NULL)
    ),
  ADD CONSTRAINT approvals_owner_words_check
    CHECK ((auth_method = 'owner_words') = (owner_words IS NOT NULL)
           AND (owner_words IS NULL OR (pg_catalog.jsonb_typeof(owner_words) = 'object'
                                        AND owner_words ?& ARRAY['ash_position', 'timestamp', 'exact_words'])));

-- One owner message approves one draft.
CREATE UNIQUE INDEX approvals_owner_words_once ON outbox.approvals
  ((owner_words ->> 'ash_position'))
  WHERE auth_method = 'owner_words';

-- 2. The function --------------------------------------------------------------------------------------
CREATE FUNCTION outbox.outbox_approve_owner_words(p_draft_id uuid, p_content_sha256 text, p_actor text, p_verified_by jsonb)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz, hold_until timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_code text;
  v_posj jsonb;
  v_pos bigint;
  v_ts text;
  v_at timestamptz;
  v_words text;
  v_used bigint;
  v_req uuid;
  v_nonce text;
  v_link text;
  v_hold timestamptz;
  v_exp timestamptz;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_actor <> 'primary-bot-drafter' THEN
    RETURN QUERY SELECT false, 'not_permitted'::text, NULL::text, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  IF p_draft_id IS NULL OR p_content_sha256 IS NULL OR p_content_sha256 !~ '^[0-9a-f]{64}$' THEN
    RETURN QUERY SELECT false, 'invalid_argument'::text, NULL::text, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;

  -- verified_by: exactly three keys, each well formed.
  IF p_verified_by IS NULL OR pg_catalog.jsonb_typeof(p_verified_by) <> 'object'
     OR (SELECT pg_catalog.array_agg(k ORDER BY k) FROM pg_catalog.jsonb_object_keys(p_verified_by) k)
        IS DISTINCT FROM ARRAY['ash_position', 'exact_words', 'timestamp']
     OR pg_catalog.jsonb_typeof(p_verified_by -> 'ash_position') <> 'number'
     OR pg_catalog.jsonb_typeof(p_verified_by -> 'timestamp') <> 'string'
     OR pg_catalog.jsonb_typeof(p_verified_by -> 'exact_words') <> 'string' THEN
    v_code := 'verified_by_invalid';
  ELSE
    v_posj := p_verified_by -> 'ash_position';
    IF (v_posj #>> '{}')::numeric <> pg_catalog.trunc((v_posj #>> '{}')::numeric)
       OR (v_posj #>> '{}')::numeric < 1 OR (v_posj #>> '{}')::numeric > 9007199254740991 THEN
      v_code := 'verified_by_invalid';
    ELSE
      v_pos := (v_posj #>> '{}')::numeric::bigint;
    END IF;
    v_ts := p_verified_by ->> 'timestamp';
    IF v_code IS NULL AND (pg_catalog.char_length(v_ts) > 40
        OR v_ts !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}(:?[0-9]{2})?)$') THEN
      v_code := 'verified_by_invalid';
    END IF;
    IF v_code IS NULL THEN
      BEGIN
        v_at := v_ts::timestamptz;
      EXCEPTION WHEN others THEN
        v_code := 'verified_by_invalid';
      END;
    END IF;
    v_words := p_verified_by ->> 'exact_words';
    IF v_code IS NULL AND (pg_catalog.char_length(v_words) > 500 OR pg_catalog.btrim(v_words, E' \n\t') = ''
        OR v_words ~ '[\u0001-\u0008\u000b-\u001f\u007f-\u009f\u200b-\u200f\u2028-\u202e\u2060-\u2069\ufeff]') THEN
      v_code := 'verified_by_invalid';
    END IF;
  END IF;
  IF v_code IS NOT NULL THEN
    RETURN QUERY SELECT false, v_code, NULL::text, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;

  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.owner_words', 0));
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id FOR UPDATE;
  IF NOT FOUND OR v.created_by <> p_actor OR v.kind = 'approval_preview' THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::text, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;

  SELECT pg_catalog.count(*) INTO v_used FROM outbox.approvals a WHERE a.approved_at >= outbox._london_day_start();
  v_used := v_used + (SELECT pg_catalog.count(*) FROM outbox.items i
                      WHERE i.approval_path IN ('owner_token', 'owner_selfchat')
                        AND i.approved_at >= outbox._london_day_start());

  IF v.state IN ('sent', 'failed', 'cancelled', 'expired') THEN
    v_code := 'already_terminal';
  ELSIF v.state <> 'draft' THEN
    v_code := 'not_draft';
  ELSIF v.expires_at <= pg_catalog.now() THEN
    v_code := 'draft_expired';
  ELSIF v.content_sha256 <> p_content_sha256
        OR outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    v_code := 'hash_mismatch';
  ELSIF NOT outbox.outbox_control_enabled(v.channel) THEN
    v_code := 'channel_disabled';
  ELSIF v.risk_class NOT IN ('A', 'F') THEN
    v_code := 'class_a_only';
  ELSIF NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    v_code := 'class_a_gate_closed';
  ELSIF NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
    v_code := 'r_not_enabled';
  ELSIF v_at > pg_catalog.now() + interval '60 seconds' THEN
    v_code := 'verified_by_invalid';
  ELSIF v_at < v.created_at - interval '60 seconds' THEN
    v_code := 'words_before_draft';
  ELSIF EXISTS (SELECT 1 FROM outbox.approvals a
                WHERE a.auth_method = 'owner_words'
                  AND a.owner_words ->> 'ash_position' = v_pos::text) THEN
    v_code := 'words_reused';
  ELSIF v_used >= outbox._limit('r_daily_cap') THEN
    v_code := 'r_daily_cap';
  END IF;
  IF v_code IS NOT NULL THEN
    PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', v_code, 'evidence', 'R', 'method', 'owner_words',
                                                                  'step', 'approve'));
    RETURN QUERY SELECT false, v_code, v.state, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;

  UPDATE outbox.approval_requests r SET state = 'superseded', decided_at = pg_catalog.now()
  WHERE r.draft_id = v.id AND r.state = 'pending';
  v_nonce := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.gen_random_uuid()::text || pg_catalog.clock_timestamp()::text, 'UTF8')), 'hex');
  v_link := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.gen_random_uuid()::text || pg_catalog.clock_timestamp()::text, 'UTF8')), 'hex');
  INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash,
                                        method, requested_by, expires_at, state, decided_at)
  VALUES (v.id, v.content_sha256, v.content_sha256, v_nonce, v_link, 'R', p_actor,
          pg_catalog.now() + interval '15 minutes', 'approved', pg_catalog.now())
  RETURNING outbox.approval_requests.id INTO v_req;
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => outbox._limit('r_hold_seconds'));
  INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
                                evidence_type, auth_method, approval_channel, sign_count, hold_until, owner_words)
  VALUES (v_req, v.id, v.content_sha256, v.content_sha256, v_nonce, NULL, 'R', 'owner_words', 'ash_chat', 0, v_hold,
          pg_catalog.jsonb_build_object('ash_position', v_pos, 'timestamp', v_ts, 'exact_words', v_words));
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 'owner_words', approval_path = 'owner_card',
      approved_at = pg_catalog.now(), approved_expires_at = v_exp
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'approved', 'draft', 'approved', v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R', 'method', 'owner_words',
                                                                'approval_channel', 'ash_chat', 'req', v_req::text,
                                                                'chash', pg_catalog.left(v.content_sha256, 16),
                                                                'hold', outbox._limit('r_hold_seconds'),
                                                                'ash_pos', v_pos,
                                                                'words_at', pg_catalog.to_char(v_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
                                                                'words_sha256', pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(v_words, 'UTF8')), 'hex'),
                                                                'words_len', pg_catalog.char_length(v_words)));
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp, v_hold;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb) TO context_mcp;

-- 3. Assertions ----------------------------------------------------------------------------------------
DO $$
DECLARE
  v_fn constant regprocedure := 'outbox.outbox_approve_owner_words(uuid, text, text, jsonb)'::regprocedure;
  v_tok constant regprocedure := 'outbox.outbox_approve_token(uuid, text, text)'::regprocedure;
  v_bad text;
BEGIN
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_mcp'
    AND pg_catalog.has_function_privilege(r.oid, v_fn, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'owner_words_too_wide: %', v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_mcp', v_fn, 'EXECUTE') THEN
    RAISE EXCEPTION 'owner_words_not_granted';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(p.proacl) a
             WHERE p.oid = v_fn AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
               AND a.grantee <> 'context_mcp'::regrole) THEN
    RAISE EXCEPTION 'owner_words_extra_grant';
  END IF;
  -- 058 intact: no login role may run the token path.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper
    AND pg_catalog.has_function_privilege(r.oid, v_tok, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'approve_token_still_executable: %', v_bad;
  END IF;
END
$$;

RESET ROLE;
