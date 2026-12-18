package store_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/migrations"
)

// TestMigrateAsCloudSQLPostgres runs 002 as a non-superuser postgres role,
// which is what Cloud SQL gives the migrate job. The pgvector image's
// bootstrap superuser is context, so a role named postgres can be created
// there. A machine whose bootstrap role is already named postgres skips this,
// because that role cannot be demoted.
func TestMigrateAsCloudSQLPostgres(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()

	var exists, super bool
	if err := admin.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'postgres')`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		if err := admin.Pool.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = 'postgres'`).Scan(&super); err != nil {
			t.Fatal(err)
		}
		if super {
			t.Skip("role postgres is the bootstrap superuser; CI's pgvector image runs this test")
		}
	}

	if _, err := admin.Pool.Exec(ctx, `
		DO $$ BEGIN
		  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser') THEN
		    CREATE ROLE cloudsqlsuperuser NOLOGIN CREATEROLE CREATEDB;
		  END IF;
		END $$;
		DO $$ BEGIN
		  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'postgres') THEN
		    CREATE ROLE postgres LOGIN PASSWORD 'postgres' NOSUPERUSER CREATEROLE CREATEDB;
		  END IF;
		END $$;
		GRANT CONNECT ON DATABASE context TO postgres;
		GRANT cloudsqlsuperuser TO postgres WITH ADMIN OPTION;
		REVOKE cloudsqlsuperuser FROM context_writer, context_processor, context_mcp, context_migrator;
		ALTER ROLE context_writer CREATEROLE CREATEDB;
		ALTER ROLE context_processor CREATEROLE CREATEDB;
		ALTER ROLE context_mcp CREATEROLE CREATEDB;
		ALTER ROLE context_migrator CREATEROLE CREATEDB;
		GRANT context_writer TO postgres WITH ADMIN TRUE, INHERIT FALSE, SET FALSE;
		GRANT context_processor TO postgres WITH ADMIN TRUE, INHERIT FALSE, SET FALSE;
		GRANT context_mcp TO postgres WITH ADMIN TRUE, INHERIT FALSE, SET FALSE;
		GRANT context_migrator TO postgres WITH ADMIN TRUE, INHERIT FALSE, SET FALSE;
		ALTER SCHEMA public OWNER TO postgres;
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `
		DO $$ DECLARE r record; BEGIN
		  FOR r IN
		    SELECT c.relname FROM pg_class c
		    JOIN pg_namespace n ON n.oid = c.relnamespace
		    WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p', 'v', 'm')
		  LOOP
		    EXECUTE format('ALTER TABLE public.%I OWNER TO postgres', r.relname);
		  END LOOP;
		END $$;
		-- The first migrate ran as the bootstrap superuser, so it owns the 006
		-- notify function and triggers. Non-superuser postgres cannot CREATE OR
		-- REPLACE a function it does not own. Drop them so 006 recreates them
		-- under Cloud SQL role rules; 006 is still re-applied in full.
		DROP TRIGGER IF EXISTS raw_items_landed_notify_ins ON raw_items;
		DROP TRIGGER IF EXISTS raw_items_landed_notify_upd ON raw_items;
		DROP FUNCTION IF EXISTS notify_raw_item_landed();
		DELETE FROM schema_migrations WHERE version IN ('002_roles', '006_landed_notify', '021_identities_processor_columns')
	`); err != nil {
		t.Fatal(err)
	}

	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	pg := openRole(t, base, "postgres", "postgres")
	// postgres is the grantor, so its later REVOKE actually removes the membership.
	if _, err := pg.Pool.Exec(ctx, `GRANT cloudsqlsuperuser TO context_writer, context_processor, context_mcp`); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Up(ctx, pg.Pool); err != nil {
		t.Fatalf("migrate as postgres: %v", err)
	}
	if err := migrations.AssertLimitedRoles(ctx, pg.Pool); err != nil {
		t.Fatalf("assert as postgres: %v", err)
	}
	migrator := openRole(t, base, "context_migrator", "context_migrator")
	if err := migrations.AssertLimitedRoles(ctx, migrator.Pool); err != nil {
		t.Fatalf("assert as context_migrator: %v", err)
	}

	var notMigrator int
	if err := admin.Pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
		  AND pg_get_userbyid(c.relowner) <> 'context_migrator'
	`).Scan(&notMigrator); err != nil {
		t.Fatal(err)
	}
	if notMigrator != 0 {
		t.Fatalf("%d public tables are not owned by context_migrator", notMigrator)
	}
	var seqOwner string
	if err := admin.Pool.QueryRow(ctx, `
		SELECT pg_get_userbyid(relowner) FROM pg_class WHERE relname = 'change_log_id_seq'
	`).Scan(&seqOwner); err != nil {
		t.Fatal(err)
	}
	if seqOwner != "context_migrator" {
		t.Fatalf("change_log_id_seq owner %s", seqOwner)
	}
	for _, role := range []string{"context_processor", "context_mcp"} {
		var usage, sel bool
		if err := admin.Pool.QueryRow(ctx, `
			SELECT has_sequence_privilege($1, 'change_log_id_seq', 'USAGE'),
			       has_sequence_privilege($1, 'change_log_id_seq', 'SELECT')
		`, role).Scan(&usage, &sel); err != nil {
			t.Fatal(err)
		}
		if !usage || !sel {
			t.Fatalf("%s cannot use change_log_id_seq (usage=%v select=%v)", role, usage, sel)
		}
	}

	if _, err := admin.Pool.Exec(ctx, `GRANT cloudsqlsuperuser TO context_writer`); err != nil {
		t.Fatal(err)
	}
	err := migrations.AssertLimitedRoles(ctx, admin.Pool)
	if err == nil || !strings.Contains(err.Error(), "context_writer") {
		t.Fatalf("assertion should fail closed, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "password") || strings.Contains(err.Error(), "postgres://") {
		t.Fatalf("assertion leaked a secret: %v", err)
	}

	if _, err := admin.Pool.Exec(ctx, `REVOKE cloudsqlsuperuser FROM context_writer`); err != nil {
		t.Fatal(err)
	}
}

// migratorSimDB creates a scratch database that looks like production just
// before the migrator takes over: 001 and 002 applied by a privileged role
// (live, Cloud SQL's postgres), every table owned by context_migrator, and the
// migrator itself shaped like a Cloud SQL API user. Migrations 003 onward are
// left for the caller to run as context_migrator.
//
// The migrator holds exactly these live grants: LOGIN, NOSUPERUSER, CREATEROLE
// and CREATEDB (what the Cloud SQL API gives every user), no cloudsqlsuperuser
// membership, CREATE on schema public, and ownership of the tables.
// context_retention was created earlier by the privileged role (007 ran as
// postgres), so the migrator is not its creator and has no automatic ADMIN
// OPTION. withRetentionAdmin says whether the privileged role gave it
// ADMIN OPTION only (no INHERIT, no SET), which is what 011 needs.
//
// Roles are cluster-wide, so cleanup puts the attributes and grants back.
func migratorSimDB(t *testing.T, admin *store.Store, withRetentionAdmin bool) (dbURL string) {
	t.Helper()
	ctx := context.Background()

	var super bool
	if err := admin.Pool.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		t.Fatal(err)
	}
	if !super {
		t.Skip("TEST_DATABASE_URL role is not a superuser; it cannot create the scratch database or the vector extension")
	}
	for _, role := range []string{"context_migrator", "context_retention", "context_writer"} {
		var n int
		if err := admin.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_roles WHERE rolname = $1`, role).Scan(&n); err != nil || n != 1 {
			t.Fatalf("role %s missing: %v", role, err)
		}
	}

	name := fmt.Sprintf("migrator_sim_%d", time.Now().UnixNano())
	if _, err := admin.Pool.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Pool.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
	})
	t.Cleanup(func() {
		_, err := admin.Pool.Exec(context.Background(), `
			REVOKE context_retention FROM context_migrator;
			ALTER ROLE context_migrator NOCREATEROLE NOCREATEDB`)
		if err != nil {
			t.Errorf("restore roles: %v", err)
		}
	})

	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dbURL = u.String()

	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	priv, err := store.Open(sctx, dbURL)
	if err != nil {
		t.Fatalf("open scratch db: %v", err)
	}
	t.Cleanup(priv.Close)
	if _, err := priv.Pool.Exec(ctx, `CREATE TABLE schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"001_init", "002_roles"} {
		body, err := os.ReadFile("../../migrations/" + v + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := priv.Pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", v, err)
		}
	}
	if _, err := priv.Pool.Exec(ctx, `
		ALTER TABLE schema_migrations OWNER TO context_migrator;
		INSERT INTO schema_migrations (version) VALUES ('001_init'), ('002_roles');
		ALTER ROLE context_migrator NOSUPERUSER CREATEROLE CREATEDB;
		REVOKE context_retention FROM context_migrator;
		-- 002 only grants CREATE on public, not GRANT OPTION, and the migrator
		-- does not own the schema. This is the one-time Cloud SQL postgres
		-- grant required before 011 can temporarily GRANT CREATE to
		-- context_retention for ALTER FUNCTION OWNER (docs/SETUP.md).
		GRANT CREATE ON SCHEMA public TO context_migrator WITH GRANT OPTION;
	`); err != nil {
		t.Fatal(err)
	}
	// 025 creates the outbox and send_audit schemas: the migrator needs CREATE
	// on the database, a one-time grant by the database owner (docs/SETUP.md).
	if _, err := priv.Pool.Exec(ctx, `GRANT CREATE ON DATABASE `+name+` TO context_migrator`); err != nil {
		t.Fatal(err)
	}
	if withRetentionAdmin {
		if _, err := priv.Pool.Exec(ctx, `GRANT context_retention TO context_migrator WITH ADMIN TRUE, INHERIT FALSE, SET FALSE`); err != nil {
			t.Fatal(err)
		}
	}
	return dbURL
}

// TestMigrateAsCloudSQLMigrator runs 003 through 011 as the non-superuser
// context_migrator, which is the role the migrate job uses after RT-02. It
// fails if 011_dav_tombstones.sql cannot take context_retention membership to
// change the function owner (the ADMIN OPTION path), or if the final REVOKE
// leaves the migrator able to SET ROLE to the only role that may delete.
//
// Skipped only when TEST_DATABASE_URL is not a superuser, because creating the
// scratch database and the vector extension needs one. Unlike the postgres
// test above, it does not need a role named postgres, so a machine whose
// bootstrap superuser is postgres runs it.
func TestMigrateAsCloudSQLMigrator(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()

	t.Run("with_admin_option", func(t *testing.T) {
		dbURL := migratorSimDB(t, admin, true)
		mig := openRole(t, dbURL, "context_migrator", "context_migrator")
		var super bool
		if err := mig.Pool.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil || super {
			t.Fatalf("migrator must not be a superuser (err %v)", err)
		}
		if err := migrations.Up(ctx, mig.Pool); err != nil {
			t.Fatalf("migrate 003-011 as context_migrator: %v", err)
		}
		if err := migrations.Check(ctx, mig.Pool); err != nil {
			t.Fatalf("not every migration recorded: %v", err)
		}

		var owner string
		var secdef bool
		if err := mig.Pool.QueryRow(ctx, `
			SELECT pg_get_userbyid(proowner), prosecdef FROM pg_proc WHERE proname = 'tombstone_source_item'
		`).Scan(&owner, &secdef); err != nil {
			t.Fatal(err)
		}
		if owner != "context_retention" || !secdef {
			t.Fatalf("tombstone_source_item owner %s secdef %v", owner, secdef)
		}
		// The ADMIN-only grant from the privileged role stays; the membership 011
		// made for itself (grantor context_migrator) and SET ROLE must be gone.
		var canSet bool
		var selfGrants int
		if err := mig.Pool.QueryRow(ctx, `
			SELECT pg_has_role('context_migrator', 'context_retention', 'SET'),
			       (SELECT count(*) FROM pg_auth_members m
			        WHERE m.roleid = 'context_retention'::regrole
			          AND m.member = 'context_migrator'::regrole
			          AND m.grantor = 'context_migrator'::regrole)
		`).Scan(&canSet, &selfGrants); err != nil {
			t.Fatal(err)
		}
		if canSet || selfGrants != 0 {
			t.Fatalf("migrator kept context_retention (set=%v own grants=%d); 011 must REVOKE it", canSet, selfGrants)
		}
		var writerExec, pubExec bool
		if err := mig.Pool.QueryRow(ctx, `
			SELECT has_function_privilege('context_writer', 'tombstone_source_item(text,text)', 'EXECUTE'),
			       has_function_privilege('context_processor', 'tombstone_source_item(text,text)', 'EXECUTE')
		`).Scan(&writerExec, &pubExec); err != nil {
			t.Fatal(err)
		}
		if !writerExec || pubExec {
			t.Fatalf("execute grants: writer=%v processor=%v", writerExec, pubExec)
		}
		if err := migrations.AssertLimitedRoles(ctx, mig.Pool); err != nil {
			t.Fatalf("assert as context_migrator: %v", err)
		}
	})

	t.Run("without_admin_option_fails_closed", func(t *testing.T) {
		dbURL := migratorSimDB(t, admin, false)
		mig := openRole(t, dbURL, "context_migrator", "context_migrator")
		err := migrations.Up(ctx, mig.Pool)
		if err == nil {
			t.Fatal("011 applied without ADMIN OPTION on context_retention; the grant path is not being exercised")
		}
		if !strings.Contains(err.Error(), "011_dav_tombstones") || !strings.Contains(err.Error(), "ADMIN OPTION on context_retention is required") {
			t.Fatalf("unexpected failure: %v", err)
		}
	})
}
