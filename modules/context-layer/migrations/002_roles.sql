-- Least-privilege login roles. Passwords for Cloud SQL are set by Terraform
-- (google_sql_user) before this file runs. The passwords below are created
-- only when the migrating user is the local compose superuser "context".
--
-- Future migrations run as context_migrator and must GRANT each new table to
-- the role that uses it. There are no schema-wide default privileges: a
-- forgotten GRANT fails closed.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_migrator') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_migrator LOGIN PASSWORD 'context_migrator';
    ELSE
      CREATE ROLE context_migrator LOGIN;
    END IF;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_writer') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_writer LOGIN PASSWORD 'context_writer';
    ELSE
      CREATE ROLE context_writer LOGIN;
    END IF;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_processor') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_processor LOGIN PASSWORD 'context_processor';
    ELSE
      CREATE ROLE context_processor LOGIN;
    END IF;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_mcp') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_mcp LOGIN PASSWORD 'context_mcp';
    ELSE
      CREATE ROLE context_mcp LOGIN;
    END IF;
  END IF;
END $$;

-- Cloud SQL's API creates every user as a member of cloudsqlsuperuser and
-- sets CREATEROLE and CREATEDB. Clear only the attributes that are actually
-- set, so an executor that lacks REPLICATION or BYPASSRLS is not asked to
-- grant the negative form of an attribute it does not hold.
-- Assumes the executor has ADMIN OPTION on these roles (Cloud SQL's postgres
-- user does). If that option is missing, this raises and names the role.
-- It does not continue.
DO $$
DECLARE
  r record;
  attrs text;
BEGIN
  FOR r IN
    SELECT rolname, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls
    FROM pg_roles
    WHERE rolname IN ('context_writer', 'context_processor', 'context_mcp')
  LOOP
    attrs := '';
    IF r.rolcreaterole THEN
      attrs := attrs || ' NOCREATEROLE';
    END IF;
    IF r.rolcreatedb THEN
      attrs := attrs || ' NOCREATEDB';
    END IF;
    IF r.rolreplication THEN
      attrs := attrs || ' NOREPLICATION';
    END IF;
    IF r.rolbypassrls THEN
      attrs := attrs || ' NOBYPASSRLS';
    END IF;
    IF attrs = '' THEN
      CONTINUE;
    END IF;
    BEGIN
      EXECUTE format('ALTER ROLE %I%s', r.rolname, attrs);
    EXCEPTION
      WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'cannot alter role %: ADMIN OPTION on it is required', r.rolname;
    END;
  END LOOP;
END $$;

-- REVOKE only removes a grant the executor can administer. A warning-only
-- no-op (the grant was made by a superuser this role cannot impersonate)
-- is turned into an error that names the role.
DO $$
DECLARE
  r text;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser') THEN
    RETURN;
  END IF;
  FOREACH r IN ARRAY ARRAY['context_writer', 'context_processor', 'context_mcp']
  LOOP
    IF NOT pg_has_role(r, 'cloudsqlsuperuser', 'MEMBER') THEN
      CONTINUE;
    END IF;
    BEGIN
      EXECUTE format('REVOKE cloudsqlsuperuser FROM %I', r);
    EXCEPTION
      WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from %: ADMIN OPTION on cloudsqlsuperuser is required', r;
    END;
    IF pg_has_role(r, 'cloudsqlsuperuser', 'MEMBER') THEN
      RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from %: the executing role cannot drop a grant it did not make', r;
    END IF;
  END LOOP;
END $$;

-- The migrator owns the existing objects, so later DDL does not need
-- GRANT postgres (PG16 will not let postgres grant itself away) or
-- cloudsqlsuperuser. CREATE on the schema is what a new table needs.
GRANT CREATE ON SCHEMA public TO context_migrator;

-- Cloud SQL's postgres is not a superuser and does not own context_migrator,
-- so ALTER ... OWNER TO context_migrator fails until postgres can SET ROLE
-- to it. GRANT context_migrator TO the current user is the documented
-- workaround. A superuser, or a session that can already SET ROLE, skips it.
-- If ADMIN OPTION is missing, this raises and names the role.
DO $$
DECLARE
  exec_name text := current_user;
  exec_super boolean;
BEGIN
  SELECT rolsuper INTO exec_super FROM pg_roles WHERE rolname = exec_name;
  IF exec_super OR exec_name = 'context_migrator' THEN
    RETURN;
  END IF;
  IF pg_has_role(exec_name, 'context_migrator', 'SET') THEN
    RETURN;
  END IF;
  BEGIN
    EXECUTE format('GRANT context_migrator TO %I', exec_name);
  EXCEPTION
    WHEN insufficient_privilege THEN
      IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser')
         AND pg_has_role(exec_name, 'cloudsqlsuperuser', 'SET') THEN
        EXECUTE 'SET ROLE cloudsqlsuperuser';
        BEGIN
          EXECUTE format('GRANT context_migrator TO %I', exec_name);
        EXCEPTION
          WHEN insufficient_privilege THEN
            EXECUTE 'RESET ROLE';
            RAISE EXCEPTION 'cannot grant context_migrator to %: ADMIN OPTION on context_migrator is required', exec_name;
        END;
        EXECUTE 'RESET ROLE';
      ELSE
        RAISE EXCEPTION 'cannot grant context_migrator to %: ADMIN OPTION on context_migrator is required', exec_name;
      END IF;
  END;
  IF NOT pg_has_role(exec_name, 'context_migrator', 'SET') THEN
    RAISE EXCEPTION 'cannot grant context_migrator to %: SET ROLE is still denied', exec_name;
  END IF;
END $$;

DO $$
DECLARE
  r record;
BEGIN
  -- Tables first. ALTER TABLE OWNER also moves identity sequences that are
  -- linked to those tables. ALTER SEQUENCE on a linked sequence fails.
  FOR r IN
    SELECT c.relname
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind IN ('r', 'p', 'v', 'm')
  LOOP
    EXECUTE format('ALTER TABLE public.%I OWNER TO context_migrator', r.relname);
  END LOOP;
  FOR r IN
    SELECT c.relname
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'public'
      AND c.relkind = 'S'
      AND NOT EXISTS (
        SELECT 1
        FROM pg_depend d
        WHERE d.classid = 'pg_class'::regclass
          AND d.objid = c.oid
          AND d.refclassid = 'pg_class'::regclass
          AND d.deptype IN ('a', 'i')
      )
  LOOP
    EXECUTE format('ALTER SEQUENCE public.%I OWNER TO context_migrator', r.relname);
  END LOOP;
END $$;

GRANT CONNECT ON DATABASE context TO context_migrator, context_writer, context_processor, context_mcp;
GRANT USAGE ON SCHEMA public TO context_migrator, context_writer, context_processor, context_mcp;

-- Bookkeeping. Limited roles only need to see that a version was applied.
GRANT SELECT ON schema_migrations TO context_writer, context_processor, context_mcp;
GRANT SELECT, INSERT ON schema_migrations TO context_migrator;

-- Writer: ingest and the WhatsApp bridge. Landing, checkpoints, health.
GRANT SELECT, INSERT, UPDATE ON raw_items TO context_writer;
GRANT SELECT, INSERT, UPDATE ON checkpoints TO context_writer;
GRANT SELECT, INSERT, UPDATE ON source_health TO context_writer;

-- Processor: read landing rows, write normalised documents and people.
GRANT SELECT, UPDATE ON raw_items TO context_processor;
GRANT SELECT, INSERT, DELETE ON people TO context_processor;
GRANT SELECT, INSERT, UPDATE ON identities TO context_processor;
GRANT SELECT, INSERT, UPDATE ON documents TO context_processor;
GRANT SELECT, INSERT ON change_log TO context_processor;
GRANT USAGE, SELECT ON SEQUENCE change_log_id_seq TO context_processor;

-- MCP and the health job: read the corpus, write tasks only.
GRANT SELECT ON documents, people, identities, source_health, change_log TO context_mcp;
GRANT SELECT, INSERT, UPDATE ON tasks TO context_mcp;
GRANT SELECT, INSERT ON task_events TO context_mcp;
GRANT INSERT ON change_log TO context_mcp;
GRANT USAGE, SELECT ON SEQUENCE change_log_id_seq TO context_mcp;
