-- BUI-29 (Security Reviewer GO): cut the EMAIL send hold from 120 s to 30 s while keeping WhatsApp
-- (and any non-email channel) at 120 s, enforce a 30 s DB-level floor for every R approval,
-- and add a row-locked dispatch re-check immediately before any provider send.
-- Authority: Context Owner ("Change the safety hold to 30 seconds.").
-- Forward-only; 064 and earlier are not edited.
--
-- What this file does, in this migration's own transaction:
--   1. Adds outbox.limits row ('r_hold_seconds_email', 30); leaves 'r_hold_seconds' = 120
--      untouched for WhatsApp (and any non-email channel).
--   2. Adds owner-only helper outbox._hold_seconds(p_channel text) RETURNS integer: returns
--      r_hold_seconds_email for channel 'email', else r_hold_seconds, and raises
--      'hold_below_floor' if the value is NULL or < 30.
--   3. Adds BEFORE INSERT trigger hold_floor_guard on outbox.approvals (owner-only function
--      outbox.approvals_hold_floor_guard()): raises 'hold_below_floor' for any evidence_type = 'R'
--      insert where hold_until IS NULL, approved_at IS NULL, or
--      hold_until < approved_at + interval '30 seconds'.
--   4. Recreates outbox.outbox_approve_owner_words (from 064, same 5-arg signature, return
--      columns, SECURITY DEFINER, search_path, words_at 24 h logic, and context_mcp-only grant)
--      and outbox.outbox_approve_card_tap (from 055, same 3-arg signature, return columns,
--      SECURITY DEFINER, search_path, and context_approval-only grant), changing only the hold
--      computation (pg_catalog.now() + make_interval(secs => outbox._hold_seconds(v.channel)))
--      and the audit 'hold' value to the channel's hold seconds.
--   5. Adds outbox.outbox_dispatch_check(p_draft_id uuid) RETURNS text (SECURITY DEFINER, owned
--      by context_outbox_owner): locks outbox.items FOR UPDATE and returns the current state
--      ('sending' means go ahead) or 'not_found'. Granted to context_dispatcher only.
--   6. Asserts: r_hold_seconds_email = 30, r_hold_seconds = 120, grants unchanged on both
--      approval functions, outbox_dispatch_check executable by context_dispatcher only,
--      owner-only helpers not executable by any login role or PUBLIC, and 058 intact
--      (outbox_approve_token executable by no login role).
--
-- NOT touched: outbox_claim, outbox_create_draft, outbox_cancel, passkey/self-chat/token
-- functions, already-spent test-window hooks (048/049/052/053/054/056), r_daily_cap, gates,
-- control rows, notice policy, test window, or any table schema/constraint.
--
-- NEW GRANTS: context_dispatcher : EXECUTE outbox_dispatch_check(uuid).
--             Existing grants on outbox_approve_owner_words (context_mcp) and
--             outbox_approve_card_tap (context_approval) are unchanged. Nothing else.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Split email hold limit (30 s) from WhatsApp/default hold limit (120 s) ----------------------------
INSERT INTO outbox.limits (name, value) VALUES ('r_hold_seconds_email', 30);

-- 2. Channel-aware hold helper with 30 s floor guard (owner-only) --------------------------------------
CREATE FUNCTION outbox._hold_seconds(p_channel text) RETURNS integer
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_secs integer;
BEGIN
  IF p_channel = 'email' THEN
    v_secs := outbox._limit('r_hold_seconds_email');
  ELSE
    v_secs := outbox._limit('r_hold_seconds');
  END IF;
  IF v_secs IS NULL OR v_secs < 30 THEN
    RAISE EXCEPTION 'hold_below_floor';
  END IF;
  RETURN v_secs;
END
$$;
REVOKE ALL ON FUNCTION outbox._hold_seconds(text) FROM PUBLIC;

-- 3. DB-level 30 s floor trigger on outbox.approvals for every R insert path ---------------------------
CREATE FUNCTION outbox.approvals_hold_floor_guard() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF NEW.evidence_type = 'R'
     AND (NEW.hold_until IS NULL OR NEW.approved_at IS NULL
          OR NEW.hold_until < NEW.approved_at + interval '30 seconds') THEN
    RAISE EXCEPTION 'hold_below_floor';
  END IF;
  RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION outbox.approvals_hold_floor_guard() FROM PUBLIC;
CREATE TRIGGER hold_floor_guard BEFORE INSERT ON outbox.approvals
  FOR EACH ROW EXECUTE FUNCTION outbox.approvals_hold_floor_guard();

-- 4a. outbox_approve_owner_words (from 064): channel-aware hold via _hold_seconds ----------------------
CREATE OR REPLACE FUNCTION outbox.outbox_approve_owner_words(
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
  v_hold_secs integer;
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
  v_hold_secs := outbox._hold_seconds(v.channel);
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => v_hold_secs);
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
                                                                'hold', v_hold_secs,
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

-- 4b. outbox_approve_card_tap (from 055): channel-aware hold via _hold_seconds -------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_approve_card_tap(p_request_id uuid, p_nonce_hash text, p_content_hash text)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz, hold_until timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  r outbox.approval_requests%ROWTYPE;
  v outbox.items%ROWTYPE;
  v_code text;
  v_exp timestamptz;
  v_hold_secs integer;
  v_hold timestamptz;
BEGIN
  IF p_request_id IS NULL OR p_nonce_hash IS NULL OR p_content_hash IS NULL THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT q.* INTO r FROM outbox.approval_requests q WHERE q.id = p_request_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN QUERY SELECT false, 'not_found'::text, NULL::text, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = r.draft_id FOR UPDATE;
  v_code := outbox._approve_common_check(r, v, p_nonce_hash, p_content_hash);
  IF v_code IS NULL THEN
    IF r.method <> 'R' THEN
      v_code := 'wrong_method';
    ELSIF NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
      v_code := 'r_not_enabled';
    ELSIF v.risk_class NOT IN ('A', 'F') THEN
      v_code := 'class_a_only';
    ELSIF (SELECT pg_catalog.count(*) FROM outbox.approvals a
           WHERE a.evidence_type = 'R' AND a.approved_at >= outbox._london_day_start()) >= outbox._limit('r_daily_cap') THEN
      v_code := 'r_daily_cap';
    END IF;
  END IF;
  IF v_code IS NOT NULL THEN
    IF v_code = 'request_expired' THEN
      UPDATE outbox.approval_requests q SET state = 'expired', decided_at = pg_catalog.now() WHERE q.id = r.id;
    END IF;
    PERFORM send_audit.audit_append(v.id, 'approval_service', outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', v_code, 'evidence', 'R', 'step', 'approve',
                                                                  'req', r.id::text));
    RETURN QUERY SELECT false, v_code, v.state, NULL::timestamptz, NULL::timestamptz;
    RETURN;
  END IF;
  v_hold_secs := outbox._hold_seconds(v.channel);
  v_hold := pg_catalog.now() + pg_catalog.make_interval(secs => v_hold_secs);
  INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
                                evidence_type, auth_method, approval_channel, sign_count, hold_until)
  VALUES (r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'card_tap', 'grok_app_link', 0, v_hold);
  UPDATE outbox.approval_requests q SET state = 'approved', decided_at = pg_catalog.now() WHERE q.id = r.id;
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
  UPDATE outbox.items i
  SET state = 'approved', approved_by = 'card_tap', approval_path = 'owner_card',
      approved_at = pg_catalog.now(), approved_expires_at = v_exp
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'card_tap', outbox._caller_class(), 'approved', 'draft', 'approved', v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('path', 'owner_card', 'evidence', 'R', 'method', 'card_tap',
                                                                'approval_channel', 'grok_app_link', 'req', r.id::text,
                                                                'jti', pg_catalog.left(r.nonce_hash, 16),
                                                                'chash', pg_catalog.left(r.content_hash, 16),
                                                                'hold', v_hold_secs));
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp, v_hold;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_approve_card_tap(uuid, text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_approve_card_tap(uuid, text, text) TO context_approval;

-- 5. Row-locked pre-send re-check for the dispatchers (context_dispatcher only) ------------------------
CREATE FUNCTION outbox.outbox_dispatch_check(p_draft_id uuid) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_state text;
BEGIN
  IF p_draft_id IS NULL THEN
    RETURN 'not_found';
  END IF;
  SELECT i.state INTO v_state FROM outbox.items i WHERE i.id = p_draft_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN 'not_found';
  END IF;
  RETURN v_state;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_dispatch_check(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_dispatch_check(uuid) TO context_dispatcher;

-- 6. Assertions ----------------------------------------------------------------------------------------
DO $$
DECLARE
  v_ow    constant regprocedure := 'outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text)'::regprocedure;
  v_tap   constant regprocedure := 'outbox.outbox_approve_card_tap(uuid, text, text)'::regprocedure;
  v_chk   constant regprocedure := 'outbox.outbox_dispatch_check(uuid)'::regprocedure;
  v_tok   constant regprocedure := 'outbox.outbox_approve_token(uuid, text, text)'::regprocedure;
  v_hs    constant regprocedure := 'outbox._hold_seconds(text)'::regprocedure;
  v_fg    constant regprocedure := 'outbox.approvals_hold_floor_guard()'::regprocedure;
  v_bad   text;
BEGIN
  IF COALESCE((SELECT l.value FROM outbox.limits l WHERE l.name = 'r_hold_seconds_email'), -1) <> 30 THEN
    RAISE EXCEPTION 'r_hold_seconds_email_not_30';
  END IF;
  IF COALESCE((SELECT l.value FROM outbox.limits l WHERE l.name = 'r_hold_seconds'), -1) <> 120 THEN
    RAISE EXCEPTION 'r_hold_seconds_not_120';
  END IF;

  -- outbox_approve_owner_words: context_mcp only.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_mcp'
    AND pg_catalog.has_function_privilege(r.oid, v_ow, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'owner_words_too_wide: %', v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_mcp', v_ow, 'EXECUTE') THEN
    RAISE EXCEPTION 'owner_words_not_granted';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) a
             WHERE p.oid = v_ow AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
               AND a.grantee <> 'context_mcp'::regrole) THEN
    RAISE EXCEPTION 'owner_words_extra_grant';
  END IF;

  -- outbox_approve_card_tap: context_approval only.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_approval'
    AND pg_catalog.has_function_privilege(r.oid, v_tap, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'card_tap_too_wide: %', v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_approval', v_tap, 'EXECUTE') THEN
    RAISE EXCEPTION 'card_tap_not_granted';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) a
             WHERE p.oid = v_tap AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
               AND a.grantee <> 'context_approval'::regrole) THEN
    RAISE EXCEPTION 'card_tap_extra_grant';
  END IF;

  -- outbox_dispatch_check: context_dispatcher only.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_dispatcher'
    AND pg_catalog.has_function_privilege(r.oid, v_chk, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'dispatch_check_too_wide: %', v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_dispatcher', v_chk, 'EXECUTE') THEN
    RAISE EXCEPTION 'dispatch_check_not_granted';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) a
             WHERE p.oid = v_chk AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
               AND a.grantee <> 'context_dispatcher'::regrole) THEN
    RAISE EXCEPTION 'dispatch_check_extra_grant';
  END IF;

  -- Owner-only helpers: no login role and no PUBLIC.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper
    AND (pg_catalog.has_function_privilege(r.oid, v_hs, 'EXECUTE')
         OR pg_catalog.has_function_privilege(r.oid, v_fg, 'EXECUTE'));
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'helper_too_wide: %', v_bad;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) a
             WHERE p.oid IN (v_hs, v_fg) AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner) THEN
    RAISE EXCEPTION 'helper_extra_grant';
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
