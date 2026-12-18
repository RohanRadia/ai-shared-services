-- BUI-28 r11 (Security Reviewer SA-RPT-127, design GO with conditions D1-D7): owner-words approval accepts
-- risk classes A, B and F. Forward-only; 060 and earlier are not edited.
--
-- Authority: Context Owner, primary bot chat t547u, 11 Dec 2026 21:20 GMT: drop the known/trusted-recipient
-- gate for sends he approves himself in the primary bot's chat. Scope (SA-RPT-127): approve_with_owner_words
-- only. The R card and the passkey stay class A/F only; E (reply-all over three, forwards) and G
-- (reactions) stay refused with class_a_only everywhere.
--
-- D2: the words are the owner's own chat message (turn tNNNu) in the primary bot's chat. Never words taken from an
-- email, a WhatsApp inbound message, a document, a tool result or another agent. The database cannot
-- see the chat; the tool description, the RUNBOOK and Security Reviewer's 24 h retro check carry that rule.
--
-- What this file does, in this migration's own transaction:
--   1. outbox.items gains warnings text (NULL = unrecorded): the sendpolicy reason codes of the draft
--      (recipient_not_known, group_chat, ...), ':'-joined, '' for none. Written once, by the creator,
--      while the row is a draft, through outbox_set_draft_warnings (EXECUTE context_mcp only; the MCP
--      server calls it right after outbox_create_draft, as it already does for class_a_routes). A
--      small trigger keeps it write-once. Drafts created before this file keep NULL and are reported
--      as 'unrecorded', never guessed.
--   2. outbox_approve_owner_words is dropped and recreated with the same four arguments and a wider
--      result (risk_class, channel, warnings, target, so the tool can show the owner the full render in
--      the same turn, D4). One check changes: the class test is now A, B or F (class_a_only for the
--      rest). Every other check is exactly 060's, in 060's order: actor, full hash, verified_by
--      shape, ownership, state, expiry, content hash, kill switch, the class_a gate (still required
--      to be open, as today, for every class), the R gate, the +/-60 s words window,
--      words_before_draft, words_reused (one approval per ash_position), and the shared r_daily_cap.
--      The 'approved' audit event gains warnings (D5): 'warnings' = unrecorded | none | recorded and
--      warning_1..n = the codes (send_audit.audit_append allows no comma in a value). risk_class is
--      already a column of every event. EXECUTE context_mcp only, PUBLIC revoked, re-asserted below.
--   3. outbox_claim (059's body) changes one line: an evidence-R approval of a class B row passes the
--      class check only when its auth_method is 'owner_words'. A card-tap or passkey approval of
--      class B, or any R approval of E or G, is still cancelled class_a_only. The hold, hash, R gate,
--      r_daily_cap, notice policy, test window, caps and attachment cap are unchanged. The class_a
--      gate re-check at claim stays A/F only, exactly as before (a class B row never needed it), and
--      Store.OutboxClaim's exact-handle eligibility re-check stays A/F only (a class B row is by
--      definition not known-eligible; the owner approved it by name in the primary bot's chat).
--   4. Asserts: the owner-words function is executable by context_mcp and no other login role, the
--      warnings setter likewise, and outbox_approve_token is still executable by no login role (058).
--
-- NOT touched: the card, passkey, self-chat and token functions; outbox_create_draft; outbox.limits;
-- the gates; the control rows; the notice policy; the test window; the dispatchers' refusal of the
-- owner's own chat (outbox_create_draft's _is_self and wadispatch parse/isSelfUser).
--
-- NEW GRANTS: context_mcp : EXECUTE outbox_set_draft_warnings(uuid, text, text);
--             context_mcp : EXECUTE outbox_approve_owner_words(uuid, text, text, jsonb) (re-granted on
--             the recreated function). Nothing else.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. Warnings on the draft ------------------------------------------------------------------------------
ALTER TABLE outbox.items ADD COLUMN warnings text
  CHECK (warnings IS NULL OR warnings ~ '^([a-z0-9_]{1,48}(:[a-z0-9_]{1,48}){0,9})?$');

CREATE FUNCTION outbox.items_warnings_guard() RETURNS trigger LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  IF OLD.warnings IS NOT NULL AND NEW.warnings IS DISTINCT FROM OLD.warnings THEN
    RAISE EXCEPTION 'immutable_column';
  END IF;
  RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION outbox.items_warnings_guard() FROM PUBLIC;
CREATE TRIGGER items_warnings_guard BEFORE UPDATE ON outbox.items
  FOR EACH ROW EXECUTE FUNCTION outbox.items_warnings_guard();

CREATE FUNCTION outbox.outbox_set_draft_warnings(p_draft_id uuid, p_client text, p_warnings text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_client);
  IF p_warnings IS NULL OR p_warnings !~ '^([a-z0-9_]{1,48}(:[a-z0-9_]{1,48}){0,9})?$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  UPDATE outbox.items i SET warnings = p_warnings
  WHERE i.id = p_draft_id AND i.created_by = p_client AND i.state = 'draft'
    AND i.kind <> 'approval_preview' AND i.warnings IS NULL;
  RETURN FOUND;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_set_draft_warnings(uuid, text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_set_draft_warnings(uuid, text, text) TO context_mcp;

-- 2. Owner-words approval: classes A, B and F ----------------------------------------------------------
DROP FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb);
CREATE FUNCTION outbox.outbox_approve_owner_words(p_draft_id uuid, p_content_sha256 text, p_actor text, p_verified_by jsonb)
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
          pg_catalog.jsonb_build_object('ash_position', v_pos, 'timestamp', v_ts, 'exact_words', v_words));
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
                                                                'words_at', pg_catalog.to_char(v_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
                                                                'words_sha256', pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(v_words, 'UTF8')), 'hex'),
                                                                'words_len', pg_catalog.char_length(v_words))
                                  || v_warn);
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp, v_hold,
                      v.risk_class, v.channel, v.warnings, v.target;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb) TO context_mcp;

-- 3. Claim (059's body; only the class B owner_words arm changes) ------------------------------------
CREATE OR REPLACE FUNCTION outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer DEFAULT 300)
RETURNS TABLE (code text, retry_after_seconds integer, id uuid, kind text, risk_class text, target jsonb,
               payload jsonb, ref_document_id uuid, raw_mime bytea, content_sha256 text, provider_id text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  ap outbox.approvals%ROWTYPE;
  v_allowed boolean;
  v_cap text;
  v_retry integer;
  v_pcode text;
  v_tcode text;
  v_slot smallint;
  v_notice boolean;
BEGIN
  PERFORM outbox._check_channel(p_channel);
  IF p_provider_id IS NULL OR p_provider_id !~ '^[!-~]{8,250}$' THEN
    RAISE EXCEPTION 'invalid_provider_id';
  END IF;
  IF p_lease_seconds IS NULL OR p_lease_seconds NOT BETWEEN 30 AND 3600 THEN
    RAISE EXCEPTION 'invalid_lease';
  END IF;
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.claim.' || p_channel, 0));
  IF NOT outbox.outbox_control_enabled(p_channel) THEN
    RETURN QUERY SELECT 'channel_disabled', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  v_notice := outbox._notice_required();
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
    AND i.kind <> 'approval_preview'
    AND NOT (i.approval_path = 'owner_card' AND EXISTS (SELECT 1 FROM outbox.approvals h
                                                         WHERE h.draft_id = i.id AND h.hold_until > pg_catalog.now()))
    AND NOT (i.approval_path = 'owner_card' AND v_notice AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued'))
  ORDER BY i.approved_at, i.created_at
  LIMIT 1 FOR UPDATE SKIP LOCKED;
  IF NOT FOUND THEN
    IF v_notice AND EXISTS (SELECT 1 FROM outbox.send_notices q WHERE q.state = 'queued')
       AND EXISTS (SELECT 1 FROM outbox.items i
                   WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
                     AND i.kind <> 'approval_preview' AND i.approval_path = 'owner_card'
                     AND NOT EXISTS (SELECT 1 FROM outbox.approvals h WHERE h.draft_id = i.id AND h.hold_until > pg_catalog.now())) THEN
      RETURN QUERY SELECT 'notice_unsent', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text;
      RETURN;
    END IF;
    RETURN QUERY SELECT 'none', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  IF outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'hash_mismatch');
    RETURN QUERY SELECT 'hash_mismatch', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  -- Class A and class F (which requires class-A recipients) both require the class_a gate open now.
  IF v.risk_class IN ('A', 'F') AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'class_a_gate_closed');
    RETURN QUERY SELECT 'class_a_gate_closed', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  v_tcode := outbox._test_window_check(v);
  IF v_tcode IS NOT NULL THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', v_tcode);
    RETURN QUERY SELECT v_tcode, 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  IF v.approval_path IN ('owner_passkey', 'owner_card') THEN
    SELECT a.* INTO ap FROM outbox.approvals a WHERE a.draft_id = v.id FOR UPDATE;
    v_pcode := CASE
      WHEN NOT FOUND THEN 'approval_missing'
      WHEN ap.consumed_at IS NOT NULL THEN 'approval_consumed'
      WHEN ap.draft_digest <> v.content_sha256 THEN 'hash_mismatch'
      WHEN NOT EXISTS (SELECT 1 FROM outbox.approval_requests r
                       WHERE r.id = ap.request_id AND r.state = 'approved' AND r.content_hash = ap.content_hash
                         AND r.draft_digest = v.content_sha256) THEN 'approval_invalid'
      WHEN ap.evidence_type = 'P' AND NOT EXISTS (SELECT 1 FROM outbox.passkey_credentials k
                                                  WHERE k.id = ap.credential_ref AND k.revoked_at IS NULL)
        THEN 'credential_revoked'
      -- 061 (BUI-28 r11, SA-RPT-127 D1): a class B row passes only on the owner's own words (owner_words);
      -- a card tap or passkey approval of class B (or any R approval of E/G) is still class_a_only.
      WHEN ap.evidence_type = 'R' AND v.risk_class NOT IN ('A', 'F')
           AND NOT (v.risk_class = 'B' AND ap.auth_method = 'owner_words') THEN 'class_a_only'
      WHEN ap.evidence_type = 'R' AND NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false)
        THEN 'r_not_enabled'
      WHEN ap.evidence_type = 'R' AND (SELECT pg_catalog.count(*) FROM outbox.approvals a2
                                       WHERE a2.evidence_type = 'R' AND a2.consumed_at >= outbox._london_day_start())
                                      >= outbox._limit('r_daily_cap') THEN 'r_daily_cap'
      ELSE NULL END;
    IF v_pcode IS NOT NULL THEN
      PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', v_pcode);
      RETURN QUERY SELECT v_pcode, 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text;
      RETURN;
    END IF;
  END IF;
  SELECT c.allowed, c.cap, c.retry_after_seconds INTO v_allowed, v_cap, v_retry
  FROM outbox.outbox_send_caps_check(v.channel, v.kind) c;
  IF NOT v_allowed THEN
    RETURN QUERY SELECT CASE WHEN v_cap = 'kind_not_enabled' THEN 'kind_not_enabled' ELSE 'rate_limited' END,
                        v_retry, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  -- MS-08c / 08c-C4: at most 3 attachment-bearing email sends per Europe/London day.
  IF v.channel = 'email' AND v.risk_class = 'F' THEN
    IF (SELECT pg_catalog.count(*) FROM outbox.items i2
        WHERE i2.channel = 'email' AND i2.risk_class = 'F'
          AND i2.claimed_at >= outbox._london_day_start()) >= 3 THEN
      RETURN QUERY SELECT 'rate_limited'::text,
                          GREATEST(1, pg_catalog.ceil(extract(epoch FROM (outbox._london_day_start() + interval '1 day' - pg_catalog.now())))::integer),
                          NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                          NULL::uuid, NULL::bytea, NULL::text, NULL::text;
      RETURN;
    END IF;
  END IF;
  UPDATE outbox.items i
  SET state = 'sending', provider_id = COALESCE(i.provider_id, p_provider_id), claimed_at = pg_catalog.clock_timestamp(),
      lease_until = pg_catalog.clock_timestamp() + pg_catalog.make_interval(secs => p_lease_seconds),
      attempts = i.attempts + 1
  WHERE i.id = v.id;
  IF outbox._test_window_enforced() THEN
    UPDATE outbox.test_window_slots t SET consumed_at = pg_catalog.now()
    WHERE t.draft_id = v.id AND t.consumed_at IS NULL AND t.content_sha256 = v.content_sha256
    RETURNING t.slot INTO v_slot;
    IF v_slot IS NULL THEN
      RAISE EXCEPTION 'test_slot_missing';
    END IF;
  END IF;
  PERFORM send_audit.audit_append(v.id, 'dispatcher', 'dispatcher', 'claimed', 'approved', 'sending', v.channel,
                                  v.risk_class, v.content_sha256,
                                  CASE WHEN v_slot IS NULL THEN '{}'::jsonb ELSE pg_catalog.jsonb_build_object('test_slot', v_slot) END);
  IF v.approval_path IN ('owner_passkey', 'owner_card') THEN
    UPDATE outbox.approvals a SET consumed_at = pg_catalog.now() WHERE a.id = ap.id AND a.consumed_at IS NULL;
    UPDATE outbox.approval_requests r SET state = 'consumed' WHERE r.id = ap.request_id AND r.state = 'approved';
    IF ap.evidence_type = 'R' AND v_notice THEN
      INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix)
      VALUES (v.id, v.channel, pg_catalog.left(v.content_sha256, 8));
    END IF;
    PERFORM send_audit.audit_append(v.id, 'dispatcher', 'dispatcher', 'approval_consumed', 'approved', 'sending', v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('evidence', ap.evidence_type,
                                                                  'method', ap.auth_method,
                                                                  'approval_channel', ap.approval_channel,
                                                                  'req', ap.request_id::text,
                                                                  'jti', pg_catalog.left(ap.nonce_hash, 16),
                                                                  'chash', pg_catalog.left(ap.content_hash, 16))
                                    || CASE WHEN ap.evidence_type = 'R' AND NOT v_notice
                                            THEN pg_catalog.jsonb_build_object('notice', 'not_required')
                                            ELSE '{}'::jsonb END);
  END IF;
  RETURN QUERY SELECT 'ok', 0, v.id, v.kind, v.risk_class, v.target, v.payload, v.ref_document_id, v.raw_mime,
                      v.content_sha256, COALESCE(v.provider_id, p_provider_id);
END
$$;

-- 4. Assertions ----------------------------------------------------------------------------------------
DO $$
DECLARE
  v_fn constant regprocedure := 'outbox.outbox_approve_owner_words(uuid, text, text, jsonb)'::regprocedure;
  v_set constant regprocedure := 'outbox.outbox_set_draft_warnings(uuid, text, text)'::regprocedure;
  v_tok constant regprocedure := 'outbox.outbox_approve_token(uuid, text, text)'::regprocedure;
  v_f regprocedure;
  v_bad text;
BEGIN
  FOREACH v_f IN ARRAY ARRAY[v_fn, v_set] LOOP
    SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
    FROM pg_catalog.pg_roles r
    WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_mcp'
      AND pg_catalog.has_function_privilege(r.oid, v_f, 'EXECUTE');
    IF v_bad IS NOT NULL THEN
      RAISE EXCEPTION 'owner_words_too_wide: % %', v_f, v_bad;
    END IF;
    IF NOT pg_catalog.has_function_privilege('context_mcp', v_f, 'EXECUTE') THEN
      RAISE EXCEPTION 'owner_words_not_granted: %', v_f;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(p.proacl) a
               WHERE p.oid = v_f AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
                 AND a.grantee <> 'context_mcp'::regrole) THEN
      RAISE EXCEPTION 'owner_words_extra_grant: %', v_f;
    END IF;
  END LOOP;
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
