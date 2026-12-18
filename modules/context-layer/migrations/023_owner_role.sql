-- MS-00a (review 50-r1, SA-RPT-26 C5/F04): a dedicated owner role.
--
-- Owner operations (people-confirm, people-unmerge, people-list-unconfirmed)
-- used to run as context_retention, whose credential the scheduled
-- housekeeping job's service account can read. owner_confirmed_at is the only
-- thing class A trusts, so it must be writable only by a role no automated
-- identity can read: context_owner. Its credential is the secret
-- database-url-owner, which has no version and no accessor binding in
-- Terraform; the owner sets the password and writes the version by hand
-- (docs/RUNBOOK.md "Owner credential").
--
-- Role creation follows 007 / 015: Terraform creates the Cloud SQL user (no
-- password in state), and this file creates it locally, strips Cloud SQL's
-- default admin attributes, and grants.
--
-- NEW GRANTS (every one in this file; no DELETE, no TRUNCATE, no DDL)
--   context_owner     : CONNECT, USAGE on public, SELECT schema_migrations;
--                       SELECT identities, people, person_merges,
--                       person_merge_items, identity_audit and four columns of
--                       documents; UPDATE (person_id, confirmed,
--                       owner_confirmed_at) on identities; UPDATE (person_id)
--                       on documents; UPDATE (undone_at, undone_by) on
--                       person_merges; INSERT on identity_audit.
--   context_retention : REVOKE UPDATE (confirmed, owner_confirmed_at) on
--                       identities. It keeps what erasure needs: UPDATE
--                       (person_id) on identities and documents, and
--                       UPDATE (undone_at, undone_by) on person_merges, to
--                       split a merge whose contact number was erased, and
--                       INSERT on identity_audit.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_owner') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_owner LOGIN PASSWORD 'context_owner';
    ELSE
      CREATE ROLE context_owner LOGIN;
    END IF;
  END IF;
END $$;

DO $$
DECLARE
  r record;
  attrs text;
BEGIN
  FOR r IN
    SELECT rolname, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls
    FROM pg_roles WHERE rolname = 'context_owner'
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
     AND pg_has_role('context_owner', 'cloudsqlsuperuser', 'MEMBER') THEN
    BEGIN
      EXECUTE 'REVOKE cloudsqlsuperuser FROM context_owner';
    EXCEPTION
      WHEN insufficient_privilege THEN
        RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_owner: ADMIN OPTION on cloudsqlsuperuser is required';
    END;
    IF pg_has_role('context_owner', 'cloudsqlsuperuser', 'MEMBER') THEN
      RAISE EXCEPTION 'cannot revoke cloudsqlsuperuser from context_owner: the executing role cannot drop a grant it did not make';
    END IF;
  END IF;
END $$;

GRANT CONNECT ON DATABASE context TO context_owner;
GRANT USAGE ON SCHEMA public TO context_owner;
GRANT SELECT ON schema_migrations TO context_owner;

GRANT SELECT ON identities, people, person_merges, person_merge_items, identity_audit TO context_owner;
GRANT SELECT (id, source, person_id, metadata) ON documents TO context_owner;
GRANT UPDATE (person_id, confirmed, owner_confirmed_at) ON identities TO context_owner;
GRANT UPDATE (person_id) ON documents TO context_owner;
GRANT UPDATE (undone_at, undone_by) ON person_merges TO context_owner;
GRANT INSERT ON identity_audit TO context_owner;
GRANT USAGE, SELECT ON SEQUENCE identity_audit_id_seq TO context_owner;
GRANT SELECT ON identities, people, person_merges, person_merge_items, identity_audit TO context_migrator;

-- The retention role (purge, scheduled retention) no longer writes the two
-- columns class A trusts. Idempotent.
REVOKE UPDATE (confirmed, owner_confirmed_at) ON identities FROM context_retention;
