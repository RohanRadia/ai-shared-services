-- MS-03: the mail dispatcher's database surface. NOTHING in this file sends a
-- message, enables a channel, creates a role or creates a secret. Both channels
-- stay disabled (outbox.control is not touched).
--
-- 1. outbox.result_codes: new codes channel_disabled and class_a_not_eligible (failed). The dispatcher
--    re-checks the kill switch immediately before the provider call; a row that
--    was claimed and then found disabled is failed with this code and no provider
--    call is made.
-- 2. outbox.outbox_email_reconcile_list: the email rows the dispatcher must still
--    reconcile with the Sent folder (state sent or unknown, no landed copy yet,
--    claimed in the last 72 hours). Dispatcher only.
-- 3. The de-duplication join, contingency half (v2 section 10.3, FF-DD-ML-7).
--    The normal join is by Message-ID (outbox_link_raw / outbox_link_document,
--    025). If the server rewrites the Message-ID, the Sent copy still carries the
--    private header X-Context-Outbox: <draft id>, and the writer links by that
--    (outbox_link_raw_by_ref); if that is stripped too, a heuristic join on
--    (from, recipients, subject, body hash, time) links only when exactly one row
--    fits, and flags it for review (audit detail review = true). The processor
--    side joins by the raw item id the writer recorded (outbox_link_document_by_raw).
--    None of these changes a state or reads a body: they set raw_item_id /
--    document_id / link_method and write one `linked` audit row, once.
--
-- 4. AC13 (Security Reviewer 53-r1 / SA-RPT-30 R53-F1, claim-time half). outbox_claim now
--    repeats the class A gate check: a class A row that is approved while the
--    gate is open is cancelled (policy_denied, class_a_gate_closed) at claim time
--    if the owner has closed the gate since, and nothing is claimed. Eligibility
--    (a removed or tombstoned card, outbound history) lives in tables this schema
--    owner cannot read, so the second half is the Go claim wrapper
--    (store.OutboxClaim): after a class A claim it re-asks the exact-handle
--    eligibility for every recipient and, if any is not eligible now, calls
--    outbox_claim_refuse_class_a, which moves the row sending -> failed
--    (policy_denied, class_a_not_eligible, an allow-listed code) BEFORE any
--    provider call. The 51-r1 transition table is not changed (sending -> failed
--    is already legal). A refusal is not a send failure and does not count toward
--    the channel's consecutive-error trip. A claim with no eligibility checker for a class A email row is refused
--    the same way (fail closed).
--
-- NEW GRANTS (every one in this file). Functions are in schema outbox.
--   context_dispatcher : EXECUTE outbox_email_reconcile_list, outbox_claim_refuse_class_a
--   context_writer     : EXECUTE outbox_link_raw_by_ref, outbox_link_raw_heuristic
--   context_processor  : EXECUTE outbox_link_document_by_raw
--   Nobody gets a table privilege.

SET LOCAL ROLE context_outbox_owner;

INSERT INTO outbox.result_codes (code, kind) VALUES ('channel_disabled', 'failed'), ('class_a_not_eligible', 'failed');

CREATE FUNCTION outbox.outbox_email_reconcile_list(p_limit integer DEFAULT 20)
RETURNS TABLE (id uuid, state text, provider_id text, raw_mime bytea, claimed_at timestamptz, sent_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT i.id, i.state, i.provider_id, i.raw_mime, i.claimed_at, i.sent_at
  FROM outbox.items i
  WHERE i.channel = 'email' AND i.state IN ('sent', 'unknown') AND i.provider_id IS NOT NULL
    AND i.raw_item_id IS NULL AND i.claimed_at > pg_catalog.now() - interval '72 hours'
  ORDER BY i.claimed_at
  LIMIT GREATEST(1, LEAST(COALESCE(p_limit, 20), 100))
$$;

-- By private header. Only an email row, only when the copy is from the same From
-- the row was sent as. The first link wins; later calls change nothing.
CREATE FUNCTION outbox.outbox_link_raw_by_ref(p_draft_id uuid, p_raw_item_id uuid, p_from text, p_method text DEFAULT 'sent_folder')
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  IF p_method NOT IN ('echo', 'sent_folder') THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.id = p_draft_id AND i.channel = 'email' AND i.state IN ('sending', 'sent', 'unknown') FOR UPDATE;
  IF NOT FOUND OR p_from IS NULL OR pg_catalog.lower(p_from) <> pg_catalog.lower(COALESCE(v.target ->> 'from', '')) THEN
    RETURN false;
  END IF;
  IF v.raw_item_id IS NOT NULL THEN
    RETURN true;
  END IF;
  UPDATE outbox.items i
  SET raw_item_id = p_raw_item_id, linked_at = COALESCE(i.linked_at, pg_catalog.now()),
      link_method = COALESCE(i.link_method, p_method)
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'ingest', outbox._caller_class(), 'linked', v.state, v.state, v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('side', 'raw', 'method', p_method, 'via', 'ref'));
  RETURN true;
END
$$;

-- Heuristic. The caller passes the landed copy's From, sorted lower-case To+Cc,
-- exact Subject, the whitespace-collapsed body hash and the Date header. Exactly
-- one unlinked sent/unknown row must fit; two or none links nothing. The link is
-- flagged for review.
CREATE FUNCTION outbox.outbox_link_raw_heuristic(p_raw_item_id uuid, p_from text, p_recipients text[], p_subject text,
                                                 p_body_sha text, p_date timestamptz)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
  v_n integer;
BEGIN
  IF p_from IS NULL OR p_recipients IS NULL OR p_subject IS NULL OR p_body_sha IS NULL OR p_date IS NULL
     OR p_body_sha !~ '^[0-9a-f]{64}$' THEN
    RETURN false;
  END IF;
  SELECT pg_catalog.count(*) INTO v_n FROM outbox.items i
  WHERE i.channel = 'email' AND i.state IN ('sent', 'unknown') AND i.raw_item_id IS NULL AND i.claimed_at IS NOT NULL
    AND pg_catalog.lower(COALESCE(i.target ->> 'from', '')) = pg_catalog.lower(p_from)
    AND (i.payload ->> 'subject') = p_subject
    AND pg_catalog.abs(extract(epoch FROM (i.claimed_at - p_date))) <= 600
    AND p_recipients = (SELECT pg_catalog.array_agg(pg_catalog.lower(r.addr) ORDER BY pg_catalog.lower(r.addr))
                        FROM pg_catalog.jsonb_array_elements_text(
                               CASE WHEN pg_catalog.jsonb_typeof(i.target -> 'to') = 'array' THEN i.target -> 'to' ELSE '[]'::jsonb END
                            || CASE WHEN pg_catalog.jsonb_typeof(i.target -> 'cc') = 'array' THEN i.target -> 'cc' ELSE '[]'::jsonb END) r (addr))
    AND p_body_sha = pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(
          pg_catalog.regexp_replace(pg_catalog.btrim(COALESCE(i.payload ->> 'body_text', ''), E' \t\r\n\f\v'),
                                    E'[ \t\r\n\f\v]+', ' ', 'g'), 'UTF8')), 'hex');
  IF v_n <> 1 THEN
    RETURN false;
  END IF;
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.channel = 'email' AND i.state IN ('sent', 'unknown') AND i.raw_item_id IS NULL AND i.claimed_at IS NOT NULL
    AND pg_catalog.lower(COALESCE(i.target ->> 'from', '')) = pg_catalog.lower(p_from)
    AND (i.payload ->> 'subject') = p_subject
    AND pg_catalog.abs(extract(epoch FROM (i.claimed_at - p_date))) <= 600
    AND p_recipients = (SELECT pg_catalog.array_agg(pg_catalog.lower(r.addr) ORDER BY pg_catalog.lower(r.addr))
                        FROM pg_catalog.jsonb_array_elements_text(
                               CASE WHEN pg_catalog.jsonb_typeof(i.target -> 'to') = 'array' THEN i.target -> 'to' ELSE '[]'::jsonb END
                            || CASE WHEN pg_catalog.jsonb_typeof(i.target -> 'cc') = 'array' THEN i.target -> 'cc' ELSE '[]'::jsonb END) r (addr))
    AND p_body_sha = pg_catalog.encode(pg_catalog.sha256(pg_catalog.convert_to(
          pg_catalog.regexp_replace(pg_catalog.btrim(COALESCE(i.payload ->> 'body_text', ''), E' \t\r\n\f\v'),
                                    E'[ \t\r\n\f\v]+', ' ', 'g'), 'UTF8')), 'hex')
  FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  UPDATE outbox.items i
  SET raw_item_id = p_raw_item_id, linked_at = pg_catalog.now(), link_method = 'heuristic'
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'ingest', outbox._caller_class(), 'linked', v.state, v.state, v.channel,
                                  v.risk_class, v.content_sha256,
                                  pg_catalog.jsonb_build_object('side', 'raw', 'method', 'heuristic', 'review', true));
  RETURN true;
END
$$;

-- Processor side for every join kind: the document finished for a raw item that
-- the writer already linked to an outbox row.
CREATE FUNCTION outbox.outbox_link_document_by_raw(p_raw_item_id uuid, p_document_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.raw_item_id = p_raw_item_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  IF v.document_id IS NOT NULL THEN
    RETURN true;
  END IF;
  UPDATE outbox.items i
  SET document_id = p_document_id, linked_at = COALESCE(i.linked_at, pg_catalog.now())
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'ingest', outbox._caller_class(), 'linked', v.state, v.state, v.channel,
                                  v.risk_class, v.content_sha256, '{"side": "document"}'::jsonb);
  RETURN true;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_email_reconcile_list(integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_link_raw_by_ref(uuid, uuid, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_link_raw_heuristic(uuid, text, text[], text, text, timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_link_document_by_raw(uuid, uuid) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION outbox.outbox_email_reconcile_list(integer) TO context_dispatcher;
GRANT EXECUTE ON FUNCTION outbox.outbox_link_raw_by_ref(uuid, uuid, text, text),
                          outbox.outbox_link_raw_heuristic(uuid, text, text[], text, text, timestamptz) TO context_writer;
GRANT EXECUTE ON FUNCTION outbox.outbox_link_document_by_raw(uuid, uuid) TO context_processor;

-- AC13, SQL half. Same signature, owner and grant as 025.
CREATE OR REPLACE FUNCTION outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer DEFAULT 300)
RETURNS TABLE (code text, retry_after_seconds integer, id uuid, kind text, risk_class text, target jsonb,
               payload jsonb, ref_document_id uuid, raw_mime bytea, content_sha256 text, provider_id text)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
#variable_conflict use_column
DECLARE
  v outbox.items%ROWTYPE;
  v_allowed boolean;
  v_cap text;
  v_retry integer;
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
  SELECT i.* INTO v FROM outbox.items i
  WHERE i.channel = p_channel AND i.state = 'approved' AND i.approved_expires_at > pg_catalog.now()
    AND i.kind <> 'approval_preview'
  ORDER BY i.approved_at, i.created_at
  LIMIT 1 FOR UPDATE SKIP LOCKED;
  IF NOT FOUND THEN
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
  -- AC13: class A is available only while the owner-opened gate is open, now,
  -- not only when the draft was approved. A missing row counts as closed.
  IF v.risk_class = 'A' AND NOT COALESCE((SELECT g.open FROM outbox.policy_gates g WHERE g.gate = 'class_a'), false) THEN
    PERFORM outbox._move(v.id, 'cancelled', 'policy_denied', 'dispatcher', 'dispatcher', 'class_a_gate_closed');
    RETURN QUERY SELECT 'class_a_gate_closed', 0, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  SELECT c.allowed, c.cap, c.retry_after_seconds INTO v_allowed, v_cap, v_retry
  FROM outbox.outbox_send_caps_check(v.channel, v.kind) c;
  IF NOT v_allowed THEN
    RETURN QUERY SELECT CASE WHEN v_cap = 'kind_not_enabled' THEN 'kind_not_enabled' ELSE 'rate_limited' END,
                        v_retry, NULL::uuid, NULL::text, NULL::text, NULL::jsonb, NULL::jsonb,
                        NULL::uuid, NULL::bytea, NULL::text, NULL::text;
    RETURN;
  END IF;
  UPDATE outbox.items i
  SET state = 'sending', provider_id = p_provider_id, claimed_at = pg_catalog.clock_timestamp(),
      lease_until = pg_catalog.clock_timestamp() + pg_catalog.make_interval(secs => p_lease_seconds),
      attempts = i.attempts + 1
  WHERE i.id = v.id;
  PERFORM send_audit.audit_append(v.id, 'dispatcher', 'dispatcher', 'claimed', 'approved', 'sending', v.channel,
                                  v.risk_class, v.content_sha256, '{}'::jsonb);
  RETURN QUERY SELECT 'ok', 0, v.id, v.kind, v.risk_class, v.target, v.payload, v.ref_document_id, v.raw_mime,
                      v.content_sha256, p_provider_id;
END
$$;

-- AC13, eligibility half: a row just claimed (sending, no provider call made yet)
-- is failed (policy_denied, class_a_not_eligible) because a recipient is no
-- longer eligible. Only a class A row in sending with no stored MIME and no ack;
-- it is not a send failure and does not touch the channel's error count (it does
-- not call _count_error). Nothing else can use this to end a row.
CREATE FUNCTION outbox.outbox_claim_refuse_class_a(p_id uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
BEGIN
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_id FOR UPDATE;
  IF NOT FOUND OR v.state <> 'sending' OR v.risk_class <> 'A' OR v.raw_mime IS NOT NULL OR v.sent_at IS NOT NULL THEN
    RETURN false;
  END IF;
  PERFORM outbox._move(v.id, 'failed', 'policy_denied', 'dispatcher', 'dispatcher', 'class_a_not_eligible');
  RETURN true;
END
$$;
REVOKE ALL ON FUNCTION outbox.outbox_claim_refuse_class_a(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_claim_refuse_class_a(uuid) TO context_dispatcher;

RESET ROLE;
