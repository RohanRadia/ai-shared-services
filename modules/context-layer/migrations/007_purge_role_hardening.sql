-- Purge and retention privileges.
-- context_retention may delete personal data (context purge, context retention).
-- context_mcp, which also serves the health job, must not. Neither the health
-- job nor MCP deletes anything.
--
-- Cloud SQL: Terraform creates the user and its password first. The password
-- below exists only for the local compose superuser "context".
-- Expand-only: nothing here is read by a revision that predates it.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_retention') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_retention LOGIN PASSWORD 'context_retention';
    ELSE
      CREATE ROLE context_retention LOGIN;
    END IF;
  END IF;
END $$;

-- Same hardening as 002_roles.sql for the other limited roles: Cloud SQL's API
-- creates a user with CREATEROLE, CREATEDB and cloudsqlsuperuser membership.
DO $$
DECLARE
  r record;
  attrs text;
BEGIN
  FOR r IN
    SELECT rolname, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls
    FROM pg_roles WHERE rolname = 'context_retention'
  LOOP
    attrs := '';
    IF r.rolcreaterole THEN attrs := attrs || ' NOCREATEROLE'; END IF;
    IF r.rolcreatedb THEN attrs := attrs || ' NOCREATEDB'; END IF;
    IF r.rolreplication THEN attrs := attrs || ' NOREPLICATION'; END IF;
    IF r.rolbypassrls THEN attrs := attrs || ' NOBYPASSRLS'; END IF;
    IF attrs <> '' THEN
      BEGIN
        EXECUTE format('ALTER ROLE %I%s', r.rolname, attrs);
      EXCEPTION
        WHEN insufficient_privilege THEN
          RAISE EXCEPTION 'cannot alter role %: ADMIN OPTION on it is required', r.rolname;
      END;
    END IF;
  END LOOP;
END $$;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser')
     AND pg_has_role('context_retention', 'cloudsqlsuperuser', 'MEMBER') THEN
    BEGIN
      EXECUTE 'REVOKE cloudsqlsuperuser FROM context_retention';
    EXCEPTION
      WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_retention: ADMIN OPTION on cloudsqlsuperuser is required';
    END;
    IF pg_has_role('context_retention', 'cloudsqlsuperuser', 'MEMBER') THEN
      RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_retention: the executing role cannot drop a grant it did not make';
    END IF;
  END IF;
END $$;

GRANT CONNECT ON DATABASE context TO context_retention;
GRANT USAGE ON SCHEMA public TO context_retention;
-- migrations.Ensure reads this to confirm the schema is current.
GRANT SELECT ON schema_migrations TO context_retention;
GRANT SELECT, DELETE ON raw_items, documents, identities, people TO context_retention;
-- Purge clears task_events.document_id so evidence does not outlive a document.
GRANT SELECT, UPDATE ON task_events TO context_retention;
GRANT SELECT, DELETE, INSERT ON change_log TO context_retention;
GRANT USAGE, SELECT ON SEQUENCE change_log_id_seq TO context_retention;

-- Fail closed if the read role was granted DELETE by an earlier experiment.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_mcp') THEN
    REVOKE DELETE ON ALL TABLES IN SCHEMA public FROM context_mcp;
  END IF;
END $$;
