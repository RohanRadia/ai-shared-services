-- MS-02 follow-ups from Architect 53-r1 / Security Reviewer 53-r1 (R53-F1, R53-F3, S2) and
-- ADR-0013. NOTHING in this file can send a message; it creates no role and no
-- secret. 028 is not edited (027 and 028 are on main).
--
-- 1. R53-F1 (approve-time half). outbox_approve_token refuses with
--    owner_approval_required while the class_a gate is closed and the draft is
--    class A, so closing the gate covers drafts that already exist. The refusal
--    is audited (policy_denied, code and reason only). The claim-time half is
--    MS-03 (outbox_claim must repeat it).
-- 2. R53-F3. outbox.items.class_a_routes holds, for a class A draft, one short
--    reason code per recipient (owner_confirmed, outbound_history,
--    email_in_contacts), joined with ':' in recipient order. Codes only, never
--    an address. Written once by outbox_set_class_a_routes (creator only, while
--    the row is a draft); read by the approver through outbox_class_a_routes_get.
-- 3. S2. outbox_audit_list_draft filters by draft in SQL, so a filtered page is
--    not short.
--
-- NEW GRANTS (every one in this file). Functions are in schema outbox.
--   context_mcp : EXECUTE outbox_set_class_a_routes, outbox_class_a_routes_get,
--                 outbox_audit_list_draft
--   (outbox_approve_token keeps its existing grant.) Nobody gets a table privilege.

SET LOCAL ROLE context_outbox_owner;

ALTER TABLE outbox.items ADD COLUMN class_a_routes text
  CHECK (class_a_routes IS NULL OR class_a_routes ~ '^[a-z_]+(:[a-z_]+){0,9}$');

CREATE FUNCTION outbox.outbox_set_class_a_routes(p_draft_id uuid, p_client text, p_routes text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
BEGIN
  PERFORM outbox._check_actor(p_client);
  IF p_routes IS NULL OR p_routes !~ '^[a-z_]+(:[a-z_]+){0,9}$' THEN
    RAISE EXCEPTION 'invalid_request';
  END IF;
  UPDATE outbox.items i SET class_a_routes = p_routes
  WHERE i.id = p_draft_id AND i.created_by = p_client AND i.state = 'draft'
    AND i.risk_class = 'A' AND i.class_a_routes IS NULL;
  RETURN FOUND;
END
$$;

CREATE FUNCTION outbox.outbox_class_a_routes_get(p_draft_id uuid, p_actor text)
RETURNS text LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT i.class_a_routes FROM outbox.items i
  WHERE i.id = p_draft_id AND EXISTS (SELECT 1 FROM outbox.approver_names a WHERE a.name = p_actor)
$$;

CREATE FUNCTION outbox.outbox_audit_list_draft(p_draft_id uuid, p_after_id bigint DEFAULT 0, p_limit integer DEFAULT 100)
RETURNS TABLE (id bigint, at timestamptz, draft_id uuid, actor text, actor_class text, event text, from_state text,
               to_state text, channel text, risk_class text, content_sha256 text, detail jsonb)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT e.id, e.at, e.draft_id, e.actor, e.actor_class, e.event, e.from_state, e.to_state, e.channel, e.risk_class,
         e.content_sha256, e.detail
  FROM send_audit.events e
  WHERE e.draft_id = p_draft_id AND e.id > COALESCE(p_after_id, 0)
  ORDER BY e.id
  LIMIT LEAST(GREATEST(COALESCE(p_limit, 100), 1), 500)
$$;

-- Same signature and owner as 025: the grant to context_mcp stays. The gate is
-- checked only for an approver that is not the creator and a draft that is
-- still awaiting approval, so every other refusal keeps its own code.
CREATE OR REPLACE FUNCTION outbox.outbox_approve_token(p_draft_id uuid, p_content_sha256 text, p_actor text)
RETURNS TABLE (ok boolean, code text, state text, approved_expires_at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
DECLARE
  v outbox.items%ROWTYPE;
  v_open boolean;
BEGIN
  PERFORM outbox._check_actor(p_actor);
  SELECT i.* INTO v FROM outbox.items i WHERE i.id = p_draft_id;
  IF FOUND AND v.risk_class = 'A' AND v.state = 'draft' AND v.created_by <> p_actor
     AND EXISTS (SELECT 1 FROM outbox.approver_names a WHERE a.name = p_actor) THEN
    SELECT g.open INTO v_open FROM outbox.policy_gates g WHERE g.gate = 'class_a';
    IF NOT COALESCE(v_open, false) THEN
      PERFORM send_audit.audit_append(v.id, p_actor, 'client', 'policy_denied', v.state, NULL, v.channel,
                                      v.risk_class, v.content_sha256,
                                      pg_catalog.jsonb_build_object('code', 'owner_approval_required',
                                                                    'reason', 'class_a_gate_closed'));
      RETURN QUERY SELECT false, 'owner_approval_required'::text, v.state, NULL::timestamptz;
      RETURN;
    END IF;
  END IF;
  RETURN QUERY SELECT a.ok, a.code, a.state, a.approved_expires_at
  FROM outbox._approve(p_draft_id, p_content_sha256, p_actor, 'client', 'owner_token', true) a;
END
$$;

REVOKE ALL ON FUNCTION outbox.outbox_set_class_a_routes(uuid, text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_class_a_routes_get(uuid, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION outbox.outbox_audit_list_draft(uuid, bigint, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_set_class_a_routes(uuid, text, text),
                          outbox.outbox_class_a_routes_get(uuid, text),
                          outbox.outbox_audit_list_draft(uuid, bigint, integer) TO context_mcp;

RESET ROLE;
