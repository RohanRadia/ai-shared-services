-- MS-11c delta (Architect 69-r1): a raw email row that an outbox item still points
-- at (outbox.items.raw_item_id: the Sent copy linked to a sent draft) is never
-- hard-deleted by the 2-year deleted-mail purge or by person erasure.
-- context_retention has no table privilege on outbox.items and gets none: it
-- may only ask this one question. Nothing here sends anything; it creates no
-- role, secret or table, and 038 is reserved for another PR.
--
-- NEW GRANT (the only one in this file)
--   context_retention : EXECUTE outbox.outbox_raw_items_referenced(uuid[])
--
-- The function returns the subset of the given raw item ids that some outbox
-- item references. The caller treats an error or a missing function as "every
-- row is referenced" (fail closed).

SET LOCAL ROLE context_outbox_owner;

CREATE FUNCTION outbox.outbox_raw_items_referenced(p_ids uuid[]) RETURNS uuid[]
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, outbox, pg_temp
AS $$
  SELECT COALESCE(array_agg(DISTINCT i.raw_item_id), '{}'::uuid[])
  FROM outbox.items i
  WHERE i.raw_item_id = ANY (p_ids)
$$;
REVOKE ALL ON FUNCTION outbox.outbox_raw_items_referenced(uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION outbox.outbox_raw_items_referenced(uuid[]) TO context_retention;

RESET ROLE;
