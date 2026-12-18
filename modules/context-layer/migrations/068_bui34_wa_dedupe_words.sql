-- BUI-34 (Security Reviewer 34-r0, 17 Dec 2026):
--   1. WhatsApp duplicate_body / anti-broadcast scoping (MF4, Q5 option b):
--      - Adds outbox.limits row wa_duplicate_window_minutes = 10.
--      - Adds outbox.result_codes row ('broadcast_body', 'failed').
--      - Replaces outbox.outbox_wa_refuse_duplicate(uuid) (same signature,
--        owner, SECURITY DEFINER, search_path, context_dispatcher-only grant as
--        031): serialises on an advisory lock of the folded body hash, refuses
--        folded bodies (24+ chars) sent to the SAME chat within
--        wa_duplicate_window_minutes as 'duplicate_body', and refuses when the
--        same folded body already went to 2+ distinct OTHER chats within 24 h
--        (so this send would be the 3rd distinct chat) as 'broadcast_body'.
--   2. Owner-words position reuse & DB backstop (MF5, MF6, Q7, Q9, Q10):
--      - Drops unique index outbox.approvals_owner_words_once and replaces it
--        with non-unique lookup index outbox.approvals_owner_words_pos.
--      - Adds owner-only helper outbox._owner_words_reuse_ok(bigint, uuid, text)
--        verifying proven pre-send failure (state='failed', allow-listed
--        pre-send result_code, never entered 'unknown' in send_audit.events,
--        sent_at IS NULL), same channel/target/folded body/ref_document_id/
--        words_sha256, within 60 minutes of the first approval, once per
--        position. Cancelled, expired, approved, sending, sent, unknown and
--        non-allow-listed failed codes never allow reuse.
--      - Adds BEFORE INSERT trigger approvals_owner_words_pos_guard on
--        outbox.approvals (owner-only function) taking the 'outbox.owner_words'
--        advisory lock and enforcing the position rule (fresh position, same
--        declared batch of 1..3, or single valid reuse) at the database layer.
--      - Recreates outbox.outbox_approve_owner_words (067 body, same signature,
--        returns and grants) allowing one valid reuse per position (recording
--        reuse_of in approvals.owner_words and in the 'approved' audit event).
--   3. All-or-nothing batch owner-words approval (MF7, MF8, Q8, Q10):
--      - Adds outbox.outbox_approve_owner_words_batch(uuid[], text[], text,
--        jsonb, text) (context_mcp only, PUBLIC revoked): actor
--        primary-bot-drafter only, 1..3 distinct drafts, locks rows FOR UPDATE in
--        id order, supports idempotent replay of the exact same set & words
--        (code 'replay', no new approvals), runs all 067 checks per draft,
--        counts all N drafts against r_daily_cap, approves all or none (with
--        fail_index and policy_denied audit on failure), zero hold, and records
--        batch_size, batch_index and batch ids in approvals.owner_words plus
--        ash_pos, words_sha256, batch_size and batch_index in audit.
--
-- Forward-only; 067 and earlier are not edited. Existing approvals rows are
-- untouched and append-only triggers remain intact.
--
-- NEW GRANTS:
--   context_mcp : EXECUTE outbox.outbox_approve_owner_words_batch(uuid[], text[], text, jsonb, text)
-- Existing grants on outbox_wa_refuse_duplicate (context_dispatcher) and
-- outbox_approve_owner_words (context_mcp) are preserved. Owner-only helpers
-- have no grants.

SET LOCAL ROLE context_outbox_owner;
ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

-- 1. WhatsApp duplicate_body (same chat, 10 min) + anti-broadcast (3rd distinct chat in 24 h) ----------
INSERT INTO outbox.limits (name, value)
VALUES ('wa_duplicate_window_minutes', 10)
ON CONFLICT (name) DO NOTHING;

INSERT INTO outbox.result_codes (code, kind)
VALUES ('broadcast_body', 'failed')
ON CONFLICT (code, kind) DO NOTHING;

CREATE OR REPLACE FUNCTION outbox.outbox_wa_refuse_duplicate(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
  v_body text;
  v_chat text;
  v_other_chats integer;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND OR v.channel <> 'whatsapp' OR v.state <> 'sending' OR v.sent_at IS NOT NULL
     OR v.kind NOT IN ('message', 'reply') THEN
    RETURN false;
  END IF;
  v_body := pg_catalog.btrim(pg_catalog.lower(pg_catalog.regexp_replace(COALESCE(v.payload ->> 'text', ''), '\s+', ' ', 'g')));
  IF pg_catalog.length(v_body) < 24 THEN
    RETURN false;
  END IF;
  -- Serialise concurrent duplicate and anti-broadcast checks for this folded body.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.wa_dedupe:' || v_body, 0));
  v_chat := COALESCE(v.target ->> 'chat_jid', '');

  -- (a) Same chat within wa_duplicate_window_minutes (10 min): refuse as duplicate_body.
  IF EXISTS (
    SELECT 1 FROM outbox.items o
    WHERE o.id <> v.id AND o.channel = 'whatsapp' AND o.kind IN ('message', 'reply')
      AND o.state IN ('sending', 'sent', 'unknown')
      AND o.claimed_at > pg_catalog.now() - pg_catalog.make_interval(mins => outbox._limit('wa_duplicate_window_minutes'))
      AND COALESCE(o.target ->> 'chat_jid', '') = v_chat
      AND pg_catalog.btrim(pg_catalog.lower(pg_catalog.regexp_replace(COALESCE(o.payload ->> 'text', ''), '\s+', ' ', 'g'))) = v_body
  ) THEN
    PERFORM outbox._move(v.id, 'failed', 'policy_denied', 'dispatcher', 'dispatcher', 'duplicate_body');
    RETURN true;
  END IF;

  -- (b) Anti-broadcast (34-r0 Q5 option b): already sent/sending/unknown to 2+ distinct
  -- other chats within 24 h (this send would be the 3rd distinct chat): refuse as broadcast_body.
  SELECT pg_catalog.count(DISTINCT COALESCE(o.target ->> 'chat_jid', '')) INTO v_other_chats
  FROM outbox.items o
  WHERE o.id <> v.id AND o.channel = 'whatsapp' AND o.kind IN ('message', 'reply')
    AND o.state IN ('sending', 'sent', 'unknown')
    AND o.claimed_at > pg_catalog.now() - interval '24 hours'
    AND COALESCE(o.target ->> 'chat_jid', '') <> v_chat
    AND pg_catalog.btrim(pg_catalog.lower(pg_catalog.regexp_replace(COALESCE(o.payload ->> 'text', ''), '\s+', ' ', 'g'))) = v_body;
  IF v_other_chats >= 2 THEN
    PERFORM outbox._move(v.id, 'failed', 'policy_denied', 'dispatcher', 'dispatcher', 'broadcast_body');
    RETURN true;
  END IF;

  RETURN false;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_wa_refuse_duplicate(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_wa_refuse_duplicate(uuid) TO context_dispatcher;

-- 2. Owner-words position index, reuse verifier, and DB-level backstop trigger -------------------------
DROP INDEX outbox.approvals_owner_words_once;
CREATE INDEX approvals_owner_words_pos ON outbox.approvals
  ((owner_words ->> 'ash_position'))
  WHERE auth_method = 'owner_words';

-- Owner-only helper: returns the prior draft_id when ash_position p_pos may be
-- reused once to approve p_draft_id with words hash p_words_sha256, else NULL.
-- Reuse requires EVERY earlier draft approved at p_pos to have failed strictly
-- before any provider call (allow-listed pre-send result_code, sent_at IS NULL,
-- never entered 'unknown' in send_audit.events), no prior reuse at p_pos, exact
-- match on channel, target, folded body (or email payload), ref_document_id and
-- words_sha256 against the first approval at p_pos, and now() within 60 minutes
-- of that first approval.
CREATE FUNCTION outbox._owner_words_reuse_ok(p_pos bigint, p_draft_id uuid, p_words_sha256 text)
RETURNS uuid
LANGUAGE plpgsql STABLE
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_new outbox.items%ROWTYPE;
  v_first_appr outbox.approvals%ROWTYPE;
  v_prior outbox.items%ROWTYPE;
  v_pos_text text := p_pos::text;
  v_total integer;
  v_bad integer;
  v_first_words_sha text;
  v_new_body text;
  v_prior_body text;
BEGIN
  IF p_pos IS NULL OR p_draft_id IS NULL OR p_words_sha256 IS NULL THEN
    RETURN NULL;
  END IF;
  SELECT i.* INTO v_new FROM outbox.items i WHERE i.id = p_draft_id;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;

  SELECT pg_catalog.count(*) INTO v_total
  FROM outbox.approvals a
  WHERE a.auth_method = 'owner_words'
    AND a.owner_words ->> 'ash_position' = v_pos_text;
  IF v_total = 0 THEN
    RETURN NULL;
  END IF;

  -- At most one reuse per position.
  IF EXISTS (
    SELECT 1 FROM outbox.approvals a
    WHERE a.auth_method = 'owner_words'
      AND a.owner_words ->> 'ash_position' = v_pos_text
      AND a.owner_words ? 'reuse_of'
  ) THEN
    RETURN NULL;
  END IF;

  -- Every earlier draft approved at this position must be proven never dispatched:
  -- state='failed', sent_at IS NULL, pre-send allow-listed result_code, and never
  -- entered 'unknown' in send_audit.events.
  SELECT pg_catalog.count(*) INTO v_bad
  FROM outbox.approvals a
  LEFT JOIN outbox.items i ON i.id = a.draft_id
  WHERE a.auth_method = 'owner_words'
    AND a.owner_words ->> 'ash_position' = v_pos_text
    AND (
      i.id IS NULL
      OR i.state <> 'failed'
      OR i.sent_at IS NOT NULL
      OR i.result_code IS NULL
      OR i.result_code NOT IN (
        'duplicate_body', 'broadcast_body', 'render_failed',
        'message_too_large', 'policy_blocked', 'not_allowlisted', 'channel_disabled'
      )
      OR EXISTS (
        SELECT 1 FROM send_audit.events e
        WHERE e.draft_id = i.id
          AND (e.event = 'unknown' OR e.to_state = 'unknown' OR e.from_state = 'unknown')
      )
    );
  IF v_bad > 0 THEN
    RETURN NULL;
  END IF;

  -- Compare against the first approval at this position.
  SELECT a.* INTO v_first_appr
  FROM outbox.approvals a
  WHERE a.auth_method = 'owner_words'
    AND a.owner_words ->> 'ash_position' = v_pos_text
  ORDER BY a.approved_at ASC, a.id ASC
  LIMIT 1;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;

  SELECT i.* INTO v_prior FROM outbox.items i WHERE i.id = v_first_appr.draft_id;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;

  -- Must be a distinct re-draft, within 60 minutes of the first approval.
  IF v_new.id = v_prior.id THEN
    RETURN NULL;
  END IF;
  IF pg_catalog.now() > v_first_appr.approved_at + interval '60 minutes' THEN
    RETURN NULL;
  END IF;

  -- Exact words hash must match the first approval at this position (34-r0 Q10).
  v_first_words_sha := pg_catalog.encode(
    pg_catalog.sha256(pg_catalog.convert_to(COALESCE(v_first_appr.owner_words ->> 'exact_words', ''), 'UTF8')),
    'hex'
  );
  IF v_first_words_sha <> p_words_sha256 THEN
    RETURN NULL;
  END IF;

  -- Same channel, kind, ref_document_id, target and body.
  IF v_new.channel <> v_prior.channel
     OR v_new.kind <> v_prior.kind
     OR v_new.ref_document_id IS DISTINCT FROM v_prior.ref_document_id THEN
    RETURN NULL;
  END IF;

  IF v_new.channel = 'whatsapp' THEN
    IF COALESCE(v_new.target ->> 'chat_jid', '') = ''
       OR COALESCE(v_new.target ->> 'chat_jid', '') <> COALESCE(v_prior.target ->> 'chat_jid', '') THEN
      RETURN NULL;
    END IF;
    v_new_body := pg_catalog.btrim(pg_catalog.lower(pg_catalog.regexp_replace(COALESCE(v_new.payload ->> 'text', ''), '\s+', ' ', 'g')));
    v_prior_body := pg_catalog.btrim(pg_catalog.lower(pg_catalog.regexp_replace(COALESCE(v_prior.payload ->> 'text', ''), '\s+', ' ', 'g')));
    IF v_new_body <> v_prior_body THEN
      RETURN NULL;
    END IF;
  ELSE
    IF v_new.target IS DISTINCT FROM v_prior.target
       OR v_new.payload IS DISTINCT FROM v_prior.payload THEN
      RETURN NULL;
    END IF;
  END IF;

  RETURN v_prior.id;
END
$$;
REVOKE ALL ON FUNCTION outbox._owner_words_reuse_ok(bigint, uuid, text) FROM PUBLIC;

-- Database-level backstop trigger on outbox.approvals (34-r0 MF6 / Q7).
-- Takes the same 'outbox.owner_words' advisory lock and rejects any direct or
-- indirect insert that violates the per-position rule (fresh position, declared
-- batch of 1..3, or single valid pre-send-failure reuse).
CREATE FUNCTION outbox.approvals_owner_words_pos_guard() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v_pos_text text;
  v_pos bigint;
  v_cnt integer;
  v_words_sha text;
  v_bsize_text text;
  v_bidx_text text;
  v_bsize integer;
  v_bidx integer;
  v_batch jsonb;
  v_reuse_of uuid;
  v_allowed uuid;
BEGIN
  IF NEW.auth_method <> 'owner_words' THEN
    RETURN NEW;
  END IF;

  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.owner_words', 0));

  v_pos_text := NEW.owner_words ->> 'ash_position';
  IF v_pos_text IS NULL OR v_pos_text !~ '^[1-9][0-9]{0,18}$' THEN
    RAISE EXCEPTION 'words_reused';
  END IF;
  v_pos := v_pos_text::bigint;

  v_words_sha := pg_catalog.encode(
    pg_catalog.sha256(pg_catalog.convert_to(COALESCE(NEW.owner_words ->> 'exact_words', ''), 'UTF8')),
    'hex'
  );

  SELECT pg_catalog.count(*) INTO v_cnt
  FROM outbox.approvals a
  WHERE a.auth_method = 'owner_words'
    AND a.owner_words ->> 'ash_position' = v_pos_text;

  -- (i) Fresh position: no prior approval at this position.
  IF v_cnt = 0 THEN
    IF NEW.owner_words ? 'reuse_of' THEN
      RAISE EXCEPTION 'words_reused';
    END IF;
    IF NEW.owner_words ? 'batch_size' OR NEW.owner_words ? 'batch_index' OR NEW.owner_words ? 'batch' THEN
      v_bsize_text := NEW.owner_words ->> 'batch_size';
      v_bidx_text := NEW.owner_words ->> 'batch_index';
      v_batch := NEW.owner_words -> 'batch';
      IF v_bsize_text IS NULL OR v_bsize_text !~ '^[1-3]$'
         OR v_bidx_text IS NULL OR v_bidx_text !~ '^[1-3]$'
         OR v_batch IS NULL OR pg_catalog.jsonb_typeof(v_batch) <> 'array' THEN
        RAISE EXCEPTION 'words_reused';
      END IF;
      v_bsize := v_bsize_text::integer;
      v_bidx := v_bidx_text::integer;
      IF v_bidx < 1 OR v_bidx > v_bsize
         OR pg_catalog.jsonb_array_length(v_batch) <> v_bsize
         OR v_batch ->> (v_bidx - 1) IS DISTINCT FROM NEW.draft_id::text THEN
        RAISE EXCEPTION 'words_reused';
      END IF;
    END IF;
    RETURN NEW;
  END IF;

  -- (iii) Reuse: owner_words carries reuse_of and _owner_words_reuse_ok holds.
  IF NEW.owner_words ? 'reuse_of' THEN
    BEGIN
      v_reuse_of := (NEW.owner_words ->> 'reuse_of')::uuid;
    EXCEPTION WHEN others THEN
      RAISE EXCEPTION 'words_reused';
    END;
    IF v_reuse_of IS NULL THEN
      RAISE EXCEPTION 'words_reused';
    END IF;
    IF NEW.owner_words ? 'batch_size' THEN
      IF (NEW.owner_words ->> 'batch_size') IS DISTINCT FROM '1'
         OR (NEW.owner_words ->> 'batch_index') IS DISTINCT FROM '1'
         OR pg_catalog.jsonb_typeof(NEW.owner_words -> 'batch') <> 'array'
         OR pg_catalog.jsonb_array_length(NEW.owner_words -> 'batch') <> 1
         OR (NEW.owner_words -> 'batch' ->> 0) IS DISTINCT FROM NEW.draft_id::text THEN
        RAISE EXCEPTION 'words_reused';
      END IF;
    END IF;
    v_allowed := outbox._owner_words_reuse_ok(v_pos, NEW.draft_id, v_words_sha);
    IF v_allowed IS NULL OR v_allowed <> v_reuse_of THEN
      RAISE EXCEPTION 'words_reused';
    END IF;
    RETURN NEW;
  END IF;

  -- (ii) Subsequent row of the same declared batch (2..3 drafts).
  IF NEW.owner_words ? 'batch_size' THEN
    v_bsize_text := NEW.owner_words ->> 'batch_size';
    v_bidx_text := NEW.owner_words ->> 'batch_index';
    v_batch := NEW.owner_words -> 'batch';
    IF v_bsize_text IS NULL OR v_bsize_text !~ '^[2-3]$'
       OR v_bidx_text IS NULL OR v_bidx_text !~ '^[1-3]$'
       OR v_batch IS NULL OR pg_catalog.jsonb_typeof(v_batch) <> 'array' THEN
      RAISE EXCEPTION 'words_reused';
    END IF;
    v_bsize := v_bsize_text::integer;
    v_bidx := v_bidx_text::integer;
    IF v_bidx < 1 OR v_bidx > v_bsize
       OR pg_catalog.jsonb_array_length(v_batch) <> v_bsize
       OR v_batch ->> (v_bidx - 1) IS DISTINCT FROM NEW.draft_id::text
       OR v_cnt >= v_bsize THEN
      RAISE EXCEPTION 'words_reused';
    END IF;
    -- Every existing row at this position must belong to the exact same batch and words.
    IF EXISTS (
      SELECT 1 FROM outbox.approvals a
      WHERE a.auth_method = 'owner_words'
        AND a.owner_words ->> 'ash_position' = v_pos_text
        AND (
          a.owner_words ? 'reuse_of'
          OR a.owner_words -> 'batch' IS DISTINCT FROM v_batch
          OR a.owner_words ->> 'batch_size' IS DISTINCT FROM v_bsize_text
          OR a.owner_words ->> 'batch_index' = v_bidx_text
          OR a.draft_id = NEW.draft_id
          OR pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(COALESCE(a.owner_words ->> 'exact_words', ''), 'UTF8')), 'hex') <> v_words_sha
        )
    ) THEN
      RAISE EXCEPTION 'words_reused';
    END IF;
    RETURN NEW;
  END IF;

  RAISE EXCEPTION 'words_reused';
END
$$;
REVOKE ALL ON FUNCTION outbox.approvals_owner_words_pos_guard() FROM PUBLIC;

CREATE TRIGGER approvals_owner_words_pos_guard
  BEFORE INSERT ON outbox.approvals
  FOR EACH ROW EXECUTE FUNCTION outbox.approvals_owner_words_pos_guard();

-- 3. Single owner-words approval (067 body + single pre-send-failure reuse) ----------------------------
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
  v_words_sha text;
  v_reuse_of uuid;
  v_used bigint;
  v_req uuid;
  v_nonce text;
  v_link text;
  v_hold_secs integer;
  v_hold timestamptz;
  v_exp timestamptz;
  v_warn jsonb;
  v_ow jsonb;
  v_audit jsonb;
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

  v_words_sha := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(v_words, 'UTF8')), 'hex');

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
    v_code := 'class_a_only';
  ELSIF NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    v_code := 'class_a_gate_closed';
  ELSIF NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
    v_code := 'r_not_enabled';
  ELSIF v_words_at > pg_catalog.now() THEN
    v_code := 'words_at_future';
  ELSIF v_words_at < pg_catalog.now() - interval '24 hours' THEN
    v_code := 'words_at_too_old';
  END IF;

  IF v_code IS NULL THEN
    IF EXISTS (SELECT 1 FROM outbox.approvals a
               WHERE a.auth_method = 'owner_words'
                 AND a.owner_words ->> 'ash_position' = v_pos::text) THEN
      v_reuse_of := outbox._owner_words_reuse_ok(v_pos, v.id, v_words_sha);
      IF v_reuse_of IS NULL THEN
        v_code := 'words_reused';
      END IF;
    END IF;
  END IF;

  IF v_code IS NULL AND v_used >= outbox._limit('r_daily_cap') THEN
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
  v_hold_secs := 0;
  v_hold := pg_catalog.now();
  v_ow := pg_catalog.jsonb_build_object('ash_position', v_pos, 'timestamp', v_ts, 'exact_words', v_words,
                                        'words_at', p_words_at);
  IF v_reuse_of IS NOT NULL THEN
    v_ow := v_ow || pg_catalog.jsonb_build_object('reuse_of', v_reuse_of::text);
  END IF;
  INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
                                evidence_type, auth_method, approval_channel, sign_count, hold_until, owner_words)
  VALUES (v_req, v.id, v.content_sha256, v.content_sha256, v_nonce, NULL, 'R', 'owner_words', 'ash_chat', 0, v_hold, v_ow);
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));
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
  v_audit := pg_catalog.jsonb_build_object(
    'path', 'owner_card', 'evidence', 'R', 'method', 'owner_words',
    'approval_channel', 'ash_chat', 'req', v_req::text,
    'chash', pg_catalog.left(v.content_sha256, 16),
    'hold', v_hold_secs,
    'ash_pos', v_pos,
    'words_at', pg_catalog.to_char(v_words_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
    'verified_at', pg_catalog.to_char(v_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
    'words_sha256', v_words_sha,
    'words_len', pg_catalog.char_length(v_words)
  ) || v_warn;
  IF v_reuse_of IS NOT NULL THEN
    v_audit := v_audit || pg_catalog.jsonb_build_object('reuse_of', v_reuse_of::text);
  END IF;
  PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'approved', 'draft', 'approved', v.channel,
                                  v.risk_class, v.content_sha256, v_audit);
  RETURN QUERY SELECT true, 'ok'::text, 'approved'::text, v_exp, v_hold,
                      v.risk_class, v.channel, v.warnings, v.target;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text) TO context_mcp;

-- 4. Batch owner-words approval (1..3 drafts, all-or-nothing, idempotent replay) -----------------------
CREATE FUNCTION outbox.outbox_approve_owner_words_batch(
  p_draft_ids uuid[], p_content_sha256s text[], p_actor text, p_verified_by jsonb, p_words_at text)
RETURNS TABLE (ok boolean, code text, fail_index integer, draft_id uuid, state text,
               approved_expires_at timestamptz, hold_until timestamptz,
               risk_class text, channel text, warnings text, target jsonb)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_appr outbox.approvals%ROWTYPE;
  v_n integer;
  v_distinct integer;
  v_idx integer;
  v_code text;
  v_posj jsonb;
  v_pos bigint;
  v_ts text;
  v_at timestamptz;
  v_words_at timestamptz;
  v_words text;
  v_words_sha text;
  v_batch_json jsonb;
  v_prior_cnt integer;
  v_replay_ok boolean;
  v_reuse_of uuid;
  v_used bigint;
  v_cap integer;
  v_cap_idx integer;
  v_req uuid;
  v_nonce text;
  v_link text;
  v_hold_secs integer;
  v_hold timestamptz;
  v_exp timestamptz;
  v_warn jsonb;
  v_ow jsonb;
  v_audit jsonb;
  v_wi integer;
  v_w text;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  IF p_actor <> 'primary-bot-drafter' THEN
    RETURN QUERY SELECT false, 'not_permitted'::text, NULL::integer, NULL::uuid, NULL::text,
                        NULL::timestamptz, NULL::timestamptz, NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  IF p_draft_ids IS NULL OR p_content_sha256s IS NULL
     OR pg_catalog.array_ndims(p_draft_ids) IS DISTINCT FROM 1
     OR pg_catalog.array_ndims(p_content_sha256s) IS DISTINCT FROM 1 THEN
    RETURN QUERY SELECT false, 'invalid_argument'::text, NULL::integer, NULL::uuid, NULL::text,
                        NULL::timestamptz, NULL::timestamptz, NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  v_n := pg_catalog.cardinality(p_draft_ids);
  IF v_n < 1 OR v_n > 3 OR pg_catalog.cardinality(p_content_sha256s) <> v_n THEN
    RETURN QUERY SELECT false, 'invalid_argument'::text, NULL::integer, NULL::uuid, NULL::text,
                        NULL::timestamptz, NULL::timestamptz, NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  SELECT pg_catalog.count(DISTINCT u.x) INTO v_distinct
  FROM pg_catalog.unnest(p_draft_ids) AS u(x)
  WHERE u.x IS NOT NULL;
  IF v_distinct <> v_n THEN
    RETURN QUERY SELECT false, 'invalid_argument'::text, NULL::integer, NULL::uuid, NULL::text,
                        NULL::timestamptz, NULL::timestamptz, NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  FOR v_idx IN 1..v_n LOOP
    IF p_content_sha256s[v_idx] IS NULL OR p_content_sha256s[v_idx] !~ '^[0-9a-f]{64}$' THEN
      RETURN QUERY SELECT false, 'invalid_argument'::text, v_idx, NULL::uuid, NULL::text,
                          NULL::timestamptz, NULL::timestamptz, NULL::text, NULL::text, NULL::text, NULL::jsonb;
      RETURN;
    END IF;
  END LOOP;

  -- verified_by: exactly three keys, each well formed (same validation as 067).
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
    RETURN QUERY SELECT false, v_code, NULL::integer, NULL::uuid, NULL::text,
                        NULL::timestamptz, NULL::timestamptz, NULL::text, NULL::text, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  v_words_sha := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(v_words, 'UTF8')), 'hex');
  SELECT pg_catalog.jsonb_agg(u.x::text ORDER BY u.ord) INTO v_batch_json
  FROM pg_catalog.unnest(p_draft_ids) WITH ORDINALITY AS u(x, ord);

  -- Advisory lock + lock all requested items FOR UPDATE in id order.
  PERFORM pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended('outbox.owner_words', 0));
  PERFORM i.id FROM outbox.items i WHERE i.id = ANY(p_draft_ids) ORDER BY i.id FOR UPDATE;

  -- Check idempotent replay of an identical declared batch at v_pos (same set, hashes, words).
  SELECT pg_catalog.count(*) INTO v_prior_cnt
  FROM outbox.approvals a
  WHERE a.auth_method = 'owner_words'
    AND a.owner_words ->> 'ash_position' = v_pos::text;

  IF v_prior_cnt = v_n AND NOT EXISTS (
    SELECT 1 FROM outbox.approvals a
    WHERE a.auth_method = 'owner_words'
      AND a.owner_words ->> 'ash_position' = v_pos::text
      AND (
        a.owner_words ? 'reuse_of'
        OR a.owner_words -> 'batch' IS DISTINCT FROM v_batch_json
        OR a.owner_words ->> 'batch_size' IS DISTINCT FROM v_n::text
        OR pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(COALESCE(a.owner_words ->> 'exact_words', ''), 'UTF8')), 'hex') <> v_words_sha
      )
  ) THEN
    v_replay_ok := true;
    FOR v_idx IN 1..v_n LOOP
      SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_ids[v_idx];
      IF NOT FOUND OR v.created_by <> p_actor OR v.kind = 'approval_preview'
         OR v.content_sha256 <> p_content_sha256s[v_idx]
         OR outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
        v_replay_ok := false;
        EXIT;
      END IF;
    END LOOP;
    IF v_replay_ok THEN
      FOR v_idx IN 1..v_n LOOP
        SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_ids[v_idx];
        SELECT a.* INTO v_appr
        FROM outbox.approvals a
        WHERE a.auth_method = 'owner_words'
          AND a.owner_words ->> 'ash_position' = v_pos::text
          AND a.draft_id = v.id
        ORDER BY a.approved_at DESC, a.id DESC
        LIMIT 1;
        RETURN QUERY SELECT true, 'replay'::text, NULL::integer, v.id, v.state,
                            v.approved_expires_at, v_appr.hold_until,
                            v.risk_class, v.channel, v.warnings, v.target;
      END LOOP;
      RETURN;
    END IF;
  END IF;

  -- Pass 1: run every 067 check for each draft in declared order. Any failure approves none.
  FOR v_idx IN 1..v_n LOOP
    SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_ids[v_idx];
    IF NOT FOUND OR v.created_by <> p_actor OR v.kind = 'approval_preview' THEN
      RETURN QUERY SELECT false, 'not_found'::text, v_idx, NULL::uuid, NULL::text,
                          NULL::timestamptz, NULL::timestamptz, NULL::text, NULL::text, NULL::text, NULL::jsonb;
      RETURN;
    END IF;
    v_code := NULL;
    IF v.state IN ('sent', 'failed', 'cancelled', 'expired') THEN
      v_code := 'already_terminal';
    ELSIF v.state <> 'draft' THEN
      v_code := 'not_draft';
    ELSIF v.expires_at <= pg_catalog.now() THEN
      v_code := 'draft_expired';
    ELSIF v.content_sha256 <> p_content_sha256s[v_idx]
          OR outbox.content_digest(v.target, v.payload, v.ref_document_id) <> v.content_sha256 THEN
      v_code := 'hash_mismatch';
    ELSIF NOT outbox.outbox_control_enabled(v.channel) THEN
      v_code := 'channel_disabled';
    ELSIF v.risk_class NOT IN ('A', 'B', 'F') THEN
      v_code := 'class_a_only';
    ELSIF NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
      v_code := 'class_a_gate_closed';
    ELSIF NOT COALESCE((SELECT g.enabled FROM outbox.approval_method_gates g WHERE g.method = 'R'), false) THEN
      v_code := 'r_not_enabled';
    ELSIF v_words_at > pg_catalog.now() THEN
      v_code := 'words_at_future';
    ELSIF v_words_at < pg_catalog.now() - interval '24 hours' THEN
      v_code := 'words_at_too_old';
    END IF;
    IF v_code IS NOT NULL THEN
      PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                      v.risk_class, v.content_sha256,
                                      pg_catalog.jsonb_build_object('code', v_code, 'evidence', 'R', 'method', 'owner_words',
                                                                    'step', 'approve', 'batch_size', v_n, 'batch_index', v_idx));
      RETURN QUERY SELECT false, v_code, v_idx, v.id, v.state,
                          NULL::timestamptz, NULL::timestamptz, v.risk_class, v.channel, NULL::text, NULL::jsonb;
      RETURN;
    END IF;
  END LOOP;

  -- Position rule checked once for the set.
  IF v_prior_cnt > 0 THEN
    IF v_n = 1 THEN
      v_reuse_of := outbox._owner_words_reuse_ok(v_pos, p_draft_ids[1], v_words_sha);
    END IF;
    IF v_reuse_of IS NULL THEN
      SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_ids[1];
      PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                      v.risk_class, v.content_sha256,
                                      pg_catalog.jsonb_build_object('code', 'words_reused', 'evidence', 'R', 'method', 'owner_words',
                                                                    'step', 'approve', 'batch_size', v_n, 'batch_index', 1));
      RETURN QUERY SELECT false, 'words_reused'::text, 1::integer, v.id, v.state,
                          NULL::timestamptz, NULL::timestamptz, v.risk_class, v.channel, NULL::text, NULL::jsonb;
      RETURN;
    END IF;
  END IF;

  -- Daily cap counts all N drafts together.
  SELECT pg_catalog.count(*) INTO v_used FROM outbox.approvals a WHERE a.approved_at >= outbox._london_day_start();
  v_used := v_used + (SELECT pg_catalog.count(*) FROM outbox.items i
                      WHERE i.approval_path IN ('owner_token', 'owner_selfchat')
                        AND i.approved_at >= outbox._london_day_start());
  v_cap := outbox._limit('r_daily_cap');
  IF v_used + v_n > v_cap THEN
    v_cap_idx := GREATEST(1, LEAST(v_n, (v_cap - v_used + 1)::integer));
    SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_ids[v_cap_idx];
    PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'policy_denied', v.state, NULL, v.channel,
                                    v.risk_class, v.content_sha256,
                                    pg_catalog.jsonb_build_object('code', 'r_daily_cap', 'evidence', 'R', 'method', 'owner_words',
                                                                  'step', 'approve', 'batch_size', v_n, 'batch_index', v_cap_idx));
    RETURN QUERY SELECT false, 'r_daily_cap'::text, v_cap_idx, v.id, v.state,
                        NULL::timestamptz, NULL::timestamptz, v.risk_class, v.channel, NULL::text, NULL::jsonb;
    RETURN;
  END IF;

  -- Pass 2: all checks passed; approve every draft in order with zero hold.
  v_hold_secs := 0;
  v_hold := pg_catalog.now();
  v_exp := pg_catalog.now() + pg_catalog.make_interval(mins => outbox._limit('approved_ttl_minutes'));

  FOR v_idx IN 1..v_n LOOP
    SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_ids[v_idx];
    UPDATE outbox.approval_requests r SET state = 'superseded', decided_at = pg_catalog.now()
    WHERE r.draft_id = v.id AND r.state = 'pending';
    v_nonce := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.gen_random_uuid()::text || pg_catalog.clock_timestamp()::text, 'UTF8')), 'hex');
    v_link := pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.gen_random_uuid()::text || pg_catalog.clock_timestamp()::text, 'UTF8')), 'hex');
    INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash,
                                          method, requested_by, expires_at, state, decided_at)
    VALUES (v.id, v.content_sha256, v.content_sha256, v_nonce, v_link, 'R', p_actor,
            pg_catalog.now() + interval '15 minutes', 'approved', pg_catalog.now())
    RETURNING outbox.approval_requests.id INTO v_req;

    v_ow := pg_catalog.jsonb_build_object(
      'ash_position', v_pos,
      'timestamp', v_ts,
      'exact_words', v_words,
      'words_at', p_words_at,
      'batch_size', v_n,
      'batch_index', v_idx,
      'batch', v_batch_json
    );
    IF v_reuse_of IS NOT NULL THEN
      v_ow := v_ow || pg_catalog.jsonb_build_object('reuse_of', v_reuse_of::text);
    END IF;
    INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
                                  evidence_type, auth_method, approval_channel, sign_count, hold_until, owner_words)
    VALUES (v_req, v.id, v.content_sha256, v.content_sha256, v_nonce, NULL, 'R', 'owner_words', 'ash_chat', 0, v_hold, v_ow);

    IF v.warnings IS NULL THEN
      v_warn := pg_catalog.jsonb_build_object('warnings', 'unrecorded');
    ELSIF v.warnings = '' THEN
      v_warn := pg_catalog.jsonb_build_object('warnings', 'none');
    ELSE
      v_warn := pg_catalog.jsonb_build_object('warnings', 'recorded');
      v_wi := 0;
      FOREACH v_w IN ARRAY pg_catalog.string_to_array(v.warnings, ':') LOOP
        v_wi := v_wi + 1;
        v_warn := v_warn || pg_catalog.jsonb_build_object('warning_' || v_wi::text, v_w);
      END LOOP;
    END IF;

    UPDATE outbox.items i
    SET state = 'approved', approved_by = 'owner_words', approval_path = 'owner_card',
        approved_at = pg_catalog.now(), approved_expires_at = v_exp
    WHERE i.id = v.id;

    v_audit := pg_catalog.jsonb_build_object(
      'path', 'owner_card', 'evidence', 'R', 'method', 'owner_words',
      'approval_channel', 'ash_chat', 'req', v_req::text,
      'chash', pg_catalog.left(v.content_sha256, 16),
      'hold', v_hold_secs,
      'ash_pos', v_pos,
      'words_at', pg_catalog.to_char(v_words_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
      'verified_at', pg_catalog.to_char(v_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
      'words_sha256', v_words_sha,
      'words_len', pg_catalog.char_length(v_words),
      'batch_size', v_n,
      'batch_index', v_idx
    ) || v_warn;
    IF v_reuse_of IS NOT NULL THEN
      v_audit := v_audit || pg_catalog.jsonb_build_object('reuse_of', v_reuse_of::text);
    END IF;
    PERFORM send_audit.audit_append(v.id, p_actor, outbox._caller_class(), 'approved', 'draft', 'approved', v.channel,
                                    v.risk_class, v.content_sha256, v_audit);

    RETURN QUERY SELECT true, 'ok'::text, NULL::integer, v.id, 'approved'::text,
                        v_exp, v_hold, v.risk_class, v.channel, v.warnings, v.target;
  END LOOP;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_approve_owner_words_batch(uuid[], text[], text, jsonb, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words_batch(uuid[], text[], text, jsonb, text) TO context_mcp;

-- 5. Assertions ----------------------------------------------------------------------------------------
DO $$
DECLARE
  v_dup   constant regprocedure := 'outbox.outbox_wa_refuse_duplicate(uuid)'::regprocedure;
  v_ow    constant regprocedure := 'outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text)'::regprocedure;
  v_owb   constant regprocedure := 'outbox.outbox_approve_owner_words_batch(uuid[], text[], text, jsonb, text)'::regprocedure;
  v_rok   constant regprocedure := 'outbox._owner_words_reuse_ok(bigint, uuid, text)'::regprocedure;
  v_pg    constant regprocedure := 'outbox.approvals_owner_words_pos_guard()'::regprocedure;
  v_tok   constant regprocedure := 'outbox.outbox_approve_token(uuid, text, text)'::regprocedure;
  v_bad   text;
BEGIN
  -- Limits and result_codes.
  IF COALESCE((SELECT l.value FROM outbox.limits l WHERE l.name = 'wa_duplicate_window_minutes'), -1) <> 10 THEN
    RAISE EXCEPTION 'wa_duplicate_window_minutes_not_10';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM outbox.result_codes r WHERE r.code = 'broadcast_body' AND r.kind = 'failed') THEN
    RAISE EXCEPTION 'broadcast_body_result_code_missing';
  END IF;

  -- Old unique index is gone; new non-unique lookup index and backstop trigger exist.
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'outbox' AND c.relname = 'approvals_owner_words_once') THEN
    RAISE EXCEPTION 'approvals_owner_words_once_still_exists';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
                 WHERE n.nspname = 'outbox' AND c.relname = 'approvals_owner_words_pos' AND c.relkind = 'i') THEN
    RAISE EXCEPTION 'approvals_owner_words_pos_missing';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_trigger t
                 WHERE t.tgrelid = 'outbox.approvals'::regclass
                   AND t.tgname = 'approvals_owner_words_pos_guard'
                   AND t.tgenabled = 'O') THEN
    RAISE EXCEPTION 'approvals_owner_words_pos_guard_missing';
  END IF;

  -- outbox_wa_refuse_duplicate: context_dispatcher only.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_dispatcher'
    AND pg_catalog.has_function_privilege(r.oid, v_dup, 'EXECUTE');
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'wa_refuse_duplicate_too_wide: %', v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_dispatcher', v_dup, 'EXECUTE') THEN
    RAISE EXCEPTION 'wa_refuse_duplicate_not_granted';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) a
             WHERE p.oid = v_dup AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
               AND a.grantee <> 'context_dispatcher'::regrole) THEN
    RAISE EXCEPTION 'wa_refuse_duplicate_extra_grant';
  END IF;

  -- outbox_approve_owner_words and outbox_approve_owner_words_batch: context_mcp only.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper AND r.rolname <> 'context_mcp'
    AND (pg_catalog.has_function_privilege(r.oid, v_ow, 'EXECUTE')
         OR pg_catalog.has_function_privilege(r.oid, v_owb, 'EXECUTE'));
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'owner_words_too_wide: %', v_bad;
  END IF;
  IF NOT pg_catalog.has_function_privilege('context_mcp', v_ow, 'EXECUTE')
     OR NOT pg_catalog.has_function_privilege('context_mcp', v_owb, 'EXECUTE') THEN
    RAISE EXCEPTION 'owner_words_not_granted';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) a
             WHERE p.oid IN (v_ow, v_owb) AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
               AND a.grantee <> 'context_mcp'::regrole) THEN
    RAISE EXCEPTION 'owner_words_extra_grant';
  END IF;

  -- Owner-only helpers: no login role and no PUBLIC.
  SELECT pg_catalog.string_agg(r.rolname, ',' ORDER BY r.rolname) INTO v_bad
  FROM pg_catalog.pg_roles r
  WHERE r.rolcanlogin AND NOT r.rolsuper
    AND (pg_catalog.has_function_privilege(r.oid, v_rok, 'EXECUTE')
         OR pg_catalog.has_function_privilege(r.oid, v_pg, 'EXECUTE'));
  IF v_bad IS NOT NULL THEN
    RAISE EXCEPTION 'helper_too_wide: %', v_bad;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_catalog.pg_proc p, pg_catalog.aclexplode(COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))) a
             WHERE p.oid IN (v_rok, v_pg) AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner) THEN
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
