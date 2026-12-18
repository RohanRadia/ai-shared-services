-- Option C brief 05 (SA-316): calendar and contact deletions.
--
-- A card or event removed upstream must leave the corpus, but context_writer
-- and context_processor have no DELETE on any table (006_landed_notify.sql,
-- SA-311, SA-319). Rather than widen those grants, one narrow function does
-- the delete. It is SECURITY DEFINER and owned by context_retention, the only
-- role that may delete corpus rows; the writer may only EXECUTE it. It acts on
-- exactly one (source, source_id), only for the calendar and contacts sources,
-- and leaves an id-and-time tombstone.
--
-- Expand-only: nothing here is read by a revision that predates it.

CREATE TABLE tombstones (
    id          uuid PRIMARY KEY,           -- the raw_items id that was deleted
    source      text NOT NULL,
    deleted_at  timestamptz NOT NULL DEFAULT now()
);

GRANT SELECT, INSERT ON tombstones TO context_retention;
GRANT SELECT ON tombstones TO context_migrator;

CREATE FUNCTION tombstone_source_item(p_source text, p_source_id text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE
  v_raw uuid;
  v_doc uuid;
BEGIN
  IF p_source IS NULL OR p_source NOT IN ('calendar', 'contacts') THEN
    RAISE EXCEPTION 'tombstone: source not allowed';
  END IF;
  SELECT id INTO v_raw FROM raw_items
    WHERE source = p_source AND source_id = p_source_id;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  SELECT id INTO v_doc FROM documents WHERE raw_item_id = v_raw;
  DELETE FROM raw_items WHERE id = v_raw; -- the document cascades
  INSERT INTO tombstones (id, source) VALUES (v_raw, p_source);
  IF v_doc IS NOT NULL THEN
    -- Id and time only: no summary, so nothing of the card outlives it.
    INSERT INTO change_log (entity, entity_id, source, op) VALUES ('document', v_doc, p_source, 'delete');
  END IF;
  RETURN true;
END
$$;

-- The function must run as context_retention. Cloud SQL's postgres is not a
-- superuser, so ALTER ... OWNER needs the executing role to be able to SET ROLE
-- to the new owner (see 002_roles.sql). A superuser skips the grant.
DO $$
DECLARE
  exec_name text := current_user;
  exec_super boolean;
BEGIN
  SELECT rolsuper INTO exec_super FROM pg_roles WHERE rolname = exec_name;
  IF NOT exec_super AND exec_name <> 'context_retention'
     AND NOT pg_has_role(exec_name, 'context_retention', 'SET') THEN
    BEGIN
      EXECUTE format('GRANT context_retention TO %I', exec_name);
    EXCEPTION
      WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'cannot grant context_retention to %: ADMIN OPTION on context_retention is required', exec_name;
    END;
  END IF;
END $$;

-- ALTER ... OWNER also requires the new owner to hold CREATE on the schema the
-- function lives in. context_retention must not keep that privilege
-- (AssertLimitedRoles), so it is granted only for the ALTER and revoked right
-- after. The executing role can issue this grant only if it has CREATE WITH
-- GRANT OPTION on public (or owns the schema). 002 grants CREATE without
-- GRANT OPTION; Cloud SQL's postgres must grant CREATE WITH GRANT OPTION to
-- context_migrator once before 011 (see docs/SETUP.md).
GRANT CREATE ON SCHEMA public TO context_retention;
ALTER FUNCTION tombstone_source_item(text, text) OWNER TO context_retention;
REVOKE ALL ON FUNCTION tombstone_source_item(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tombstone_source_item(text, text) TO context_migrator, context_writer;
REVOKE CREATE ON SCHEMA public FROM context_retention;

-- SA-412: the membership above exists only so ALTER ... OWNER can run. Drop it
-- again so the migrator does not keep SET ROLE to the only role that may
-- delete corpus rows. Nothing after this line needs it.
REVOKE context_retention FROM CURRENT_USER;
