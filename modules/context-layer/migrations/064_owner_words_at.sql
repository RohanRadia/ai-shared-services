-- BUI-28 r13 follow-up (Security Reviewer ruling after draft 3a4850b6): add words_at (when the owner actually
-- spoke) to outbox_approve_owner_words and replace the +/-60 s verified_by.timestamp window and
-- words_before_draft check with a 24-hour window on words_at. Forward-only; 060-063 are not edited.
--
-- What this file does, in this migration's own transaction:
--   1. Drops the 4-argument outbox.outbox_approve_owner_words(uuid, text, text, jsonb) and
--      recreates it with a fifth argument p_words_at text, based on 061's body (same checks and
--      order otherwise).
--      - p_words_at is required: NULL or blank refuses with words_at_required; malformed,
--        unparsable, longer than 40 characters or missing a timezone refuses with words_at_invalid.
--      - Replaces the two +/-60 s verified_by.timestamp checks (v_at > now() + 60 s and
--        v_at < draft created_at - 60 s) with checks on words_at against call time:
--        v_words_at > now() -> words_at_future, and v_words_at < now() - 24 hours -> words_at_too_old.
--        words_at equal to now() and exactly 24 h old are accepted.
--      - verified_by.timestamp has no time-window check any more; verified_by stays required and
--        well formed (ash_position, timestamp format, exact_words) and records when primary bot verified
--        the words.
--      - approvals.owner_words stores "words_at" (the validated RFC3339 string as passed) next to
--        ash_position, timestamp and exact_words.
--      - The 'approved' audit event keeps 'words_at' (now the new words_at in UTC) and adds
--        'verified_at' (the verified_by timestamp in UTC).
--      - EXECUTE granted to context_mcp only, PUBLIC revoked.
--   2. Asserts: the new 5-argument function is executable by context_mcp and no other login role,
--      the old 4-argument overload is gone, and outbox_approve_token is still executable by no
--      login role (058).
--
-- NOT touched: outbox_claim, outbox_create_draft, the card/passkey/self-chat/token functions,
-- outbox.limits, the gates, the control rows, the notice policy, the test window, or any table
-- schema/constraint.
--
-- NEW GRANTS: context_mcp : EXECUTE outbox_approve_owner_words(uuid, text, text, jsonb, text)
--             (replacing the dropped 4-argument overload). Nothing else.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Owner-words approval: add p_words_at and 24-hour window -----------------------------------------
DROP FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb);
CREATE FUNCTION outbox.outbox_approve_owner_words(
  p_draft_id uuid, p_content_sha256 text, p_actor text, p_verified_by jsonb, p_words_at text)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz, hold_until timestamptz,
               risk_class text, channel text, warnings text, target jsonb)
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
  v_words_at timestamptz;
  v_words text;
  v_used bigint;
  v_req uuid;
  v_nonce text;
  v_link text;
  v_hold timestamptz;
  v_exp timestamptz;
  v_warn jsonb;
  v_i integer := 0;
  v_w text;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_actor <> 'primary-bot-drafter' THEN
    RETURN QUERY SELECT false, 'not_permitted'::text, NULL::text, NULL::timestamptz, NULL::timestamptz,
                        NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;
  IF p_draft_id IS NULL OR p_content_sha256 IS NULL OR p_content_sha256 !~ '^[0-9a-f]{64}$' THEN
    RETURN QUERY SELECT false, 'invalid_argument'::text, NULL::text, NULL::timestamptz, NULL::timestamptz,
                        NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  -- verified_by: exactly three keys, each well formed (when primary bot verified the words).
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

  -- p_words_at: required RFC3339 / ISO-8601 with timezone (the true time the owner spoke).
  IF v_code IS NULL THEN
    IF p_words_at IS NULL OR pg_catalog.btrim(p_words_at, E' \t\r\n') = '' THEN
      v_code := 'words_at_required';
    ELSIF pg_catalog.char_length(p_words_at) > 40
          OR p_words_at !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}(:?[0-9]{2})?)$' THEN
      v_code := 'words_at_invalid';
    ELSE
      BEGIN
        v_words_at := p_words_at::timestamptz;
      EXCEPTION WHEN others THEN
        v_code := 'words_at_invalid';
      END;
    END IF;
  END IF;

  IF v_code IS NOT NULL THEN
    RETURN QUERY SELECT false, v_code, NULL::text, NULL::timestamptz, NULL::timestamptz,
                        NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.owner_words', 0));
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id FOR UPDATE;
  IF NOT FOUND OR v.created_by <> p_actor OR v.kind = 'approval_preview' THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::text, NULL::timestamptz, NULL::timestamptz,
                        NULL::text, NULL::text, NULL::text, NULL::jsonb;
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
  ELSIF v.risk_class NOT IN ('A', 'B', 'F') THEN
    -- 061 (SA-RPT-127 D1): A, B and F; E and G (and anything else) stay class_a_only.
    v_code := 'class_a_only';
  ELSIF NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    v_code := 'class_a_gate_closed';
  ELSIF NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
    v_code := 'r_not_enabled';
  ELSIF v_words_at > pg_catalog.now() THEN
    -- 064: words_at must not be in the future; equal to now() is accepted.
    v_code := 'words_at_future';
  ELSIF v_words_at < pg_catalog.now() - interval '24 hours' THEN
    -- 064: words_at must be within 24 hours of call time; exactly 24 h old is accepted.
    v_code := 'words_at_too_old';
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
    RETURN QUERY SELECT false, v_code, v.state, NULL::timestamptz, NULL::timestamptz,
                        v.risk_class, v.channel, NULL::text, NULL::jsonb;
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
          pg_catalog.jsonb_build_object('ash_position', v_pos, 'timestamp', v_ts, 'exact_words', v_words,
                                        'words_at', p_words_at));
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  -- D5: the draft's warnings as audit detail. A draft created before 061 (or whose warnings were
  -- never recorded) says 'unrecorded'; nothing is guessed. Codes go in separate keys because the
  -- audit detail value pattern has no comma and a 64-character limit.
  IF v.warnings IS NULL THEN
    v_warn := pg_catalog.jsonb_build_object('warnings', 'unrecorded');
  ELSIF v.warnings = '' THEN
    v_warn := pg_catalog.jsonb_build_object('warnings', 'none');
  ELSE
    v_warn := pg_catalog.jsonb_build_object('warnings', 'recorded');
    FOREACH v_w IN ARRAY pg_catalog.string_to_array(v.warnings, ':') LOOP
      v_i := v_i + 1;
      v_warn := v_warn || pg_catalog.jsonb_build_object('warning_' || v_i::text, v_w);
    END LOOP;
  END IF;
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
                                                                'words_at', pg_catalog.to_char(v_words_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
                                                                'verified_at', pg_catalog.to_char(v_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
                                                                'words_sha256', pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(v_words, 'UTF8')), 'hex'),
                                                                'words_len', pg_catalog.char_length(v_words))
                                  || v_warn);
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp, v_hold,
                      v.risk_class, v.channel, v.warnings, v.target;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text) TO context_mcp;

-- 2. Assertions ----------------------------------------------------------------------------------------
DO $$
DECLARE
  v_fn constant regprocedure := 'outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text)'::regprocedure;
  v_tok constant regprocedure := 'outbox.outbox_approve_token(uuid, text, text)'::regprocedure;
  v_bad text;
BEGIN
  IF pg_catalog.to_regprocedure('outbox.outbox_approve_owner_words(uuid, text, text, jsonb)') IS NOT NULL THEN
    RAISE EXCEPTION 'owner_words_old_overload_present';
  END IF;
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_mcp'
    AND pg_catalog.has_function_privilege(r.oid, v_fn, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'owner_words_too_wide: % %', v_fn, v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_mcp', v_fn, 'EXECUTE') THEN
    RAISE EXCEPTION 'owner_words_not_granted: %', v_fn;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(p.proacl) a
             WHERE p.oid = v_fn AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
               AND a.grantee <> 'context_mcp'::regrole) THEN
    RAISE EXCEPTION 'owner_words_extra_grant: %', v_fn;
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
