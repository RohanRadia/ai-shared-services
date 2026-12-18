package store_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/migrations"
)

func TestRolePrivileges(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}

	writer := openRole(t, base, "context_writer", "context_writer")
	processor := openRole(t, base, "context_processor", "context_processor")
	mcpRole := openRole(t, base, "context_mcp", "context_mcp")
	migrator := openRole(t, base, "context_migrator", "context_migrator")

	if err := migrations.Ensure(ctx, writer.Pool); err != nil {
		t.Fatalf("writer ensure: %v", err)
	}

	landed, err := writer.Land(ctx, "email", "role-1", []byte(`{"subject":"hi"}`), "hash-1", time.Now().UTC())
	if err != nil || !landed.Changed {
		t.Fatalf("writer land: %+v %v", landed, err)
	}
	if err := writer.SaveCheckpoint(ctx, "email", []byte(`{"mailboxes":{}}`)); err != nil {
		t.Fatalf("writer checkpoint: %v", err)
	}
	if err := writer.RecordSuccess(ctx, "email", 1); err != nil {
		t.Fatalf("writer health: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at) VALUES ($1, 'email', 'role-1', 'email', 't', 'b', now())`, landed.ID); !isDenied(err) {
		t.Fatalf("writer insert document: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `SELECT id FROM documents`); !isDenied(err) {
		t.Fatalf("writer select document: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `CREATE ROLE writer_should_not_exist`); !isDenied(err) {
		t.Fatalf("writer create role: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `CREATE DATABASE writer_should_not_exist`); !isDenied(err) {
		t.Fatalf("writer create database: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `CREATE TABLE writer_should_fail (id int)`); !isDenied(err) {
		t.Fatalf("writer ddl: %v", err)
	}

	claimed, err := processor.Claim(ctx, 10, time.Minute, 8)
	if err != nil {
		t.Fatalf("processor claim: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed %d", len(claimed))
	}
	err = processor.Finish(ctx, claimed[0], store.Document{
		Kind: "email", Title: "t", Body: "hello from the processor", OccurredAt: time.Now().UTC(),
	}, nil)
	if err != nil {
		t.Fatalf("processor finish: %v", err)
	}
	if _, err := processor.Pool.Exec(ctx, `INSERT INTO tasks (title) VALUES ('no')`); !isDenied(err) {
		t.Fatalf("processor insert task: %v", err)
	}
	if _, err := processor.Pool.Exec(ctx, `INSERT INTO raw_items (source, source_id, payload, content_hash, received_at) VALUES ('email', 'x', '{}', 'h', now())`); !isDenied(err) {
		t.Fatalf("processor insert raw: %v", err)
	}

	docs, err := mcpRole.Search(ctx, store.SearchQuery{Text: "processor", Limit: 5})
	if err != nil {
		t.Fatalf("mcp search: %v", err)
	}
	if len(docs) == 0 {
		t.Fatal("mcp search saw no document")
	}
	if _, err := mcpRole.CreateTask(ctx, "chase the loft", "", "test"); err != nil {
		t.Fatalf("mcp create task: %v", err)
	}
	if _, err := mcpRole.ListHealth(ctx); err != nil {
		t.Fatalf("mcp health: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `INSERT INTO raw_items (source, source_id, payload, content_hash, received_at) VALUES ('email', 'mcp', '{}', 'h', now())`); !isDenied(err) {
		t.Fatalf("mcp insert raw: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `SELECT id FROM raw_items`); !isDenied(err) {
		t.Fatalf("mcp select raw: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `UPDATE documents SET title = 'rewritten'`); !isDenied(err) {
		t.Fatalf("mcp update document: %v", err)
	}

	if _, err := migrator.Pool.Exec(ctx, `CREATE TABLE role_priv_probe (id int)`); err != nil {
		t.Fatalf("migrator ddl: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Pool.Exec(context.Background(), `DROP TABLE IF EXISTS role_priv_probe`)
	})
	if _, err := migrator.Pool.Exec(ctx, `DROP TABLE role_priv_probe`); err != nil {
		t.Fatalf("migrator drop: %v", err)
	}
}

func TestMigrateStripsCloudSQLAttributes(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	if _, err := admin.Pool.Exec(ctx, `
		DO $$ BEGIN
		  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser') THEN
		    CREATE ROLE cloudsqlsuperuser NOLOGIN CREATEROLE CREATEDB;
		  END IF;
		END $$;
		GRANT cloudsqlsuperuser TO context_writer, context_processor, context_mcp;
		ALTER ROLE context_writer CREATEROLE CREATEDB;
		ALTER ROLE context_processor CREATEROLE CREATEDB;
		ALTER ROLE context_mcp CREATEROLE CREATEDB;
		DELETE FROM schema_migrations WHERE version IN ('002_roles', '006_landed_notify', '021_identities_processor_columns')
	`); err != nil {
		t.Fatal(err)
	}
	err := migrations.AssertLimitedRoles(ctx, admin.Pool)
	if err == nil || !strings.Contains(err.Error(), "context_writer") {
		t.Fatalf("assertion should fail closed, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "password") || strings.Contains(err.Error(), "postgres://") {
		t.Fatalf("assertion leaked a secret: %v", err)
	}
	if err := migrations.Up(ctx, admin.Pool); err != nil {
		t.Fatal(err)
	}
	if err := migrations.AssertLimitedRoles(ctx, admin.Pool); err != nil {
		t.Fatal(err)
	}
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	writer := openRole(t, base, "context_writer", "context_writer")
	if _, err := writer.Pool.Exec(ctx, `CREATE ROLE writer_should_not_exist`); !isDenied(err) {
		t.Fatalf("writer create role after migrate: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `CREATE DATABASE writer_should_not_exist`); !isDenied(err) {
		t.Fatalf("writer create database after migrate: %v", err)
	}
	migrator := openRole(t, base, "context_migrator", "context_migrator")
	if err := migrations.AssertLimitedRoles(ctx, migrator.Pool); err != nil {
		t.Fatalf("migrator could not run the assertion: %v", err)
	}
}

func openRole(t *testing.T, base, user, password string) *store.Store {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, password)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open %s: %v", user, err)
	}
	t.Cleanup(st.Close)
	return st
}

func isDenied(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}

// SA-319 / SA-311: the writer and the processor never delete. Every public
// table is checked, so a new table that is granted DELETE by mistake fails CI.
func TestWriterAndProcessorHaveNoDelete(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	rows, err := admin.Pool.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	if len(tables) < 8 {
		t.Fatalf("only %d tables found; is the schema applied?", len(tables))
	}
	for _, role := range []string{"context_writer", "context_processor"} {
		for _, table := range tables {
			for _, priv := range []string{"DELETE", "TRUNCATE"} {
				var has bool
				if err := admin.Pool.QueryRow(ctx, `SELECT has_table_privilege($1, $2, $3)`, role, "public."+table, priv).Scan(&has); err != nil {
					t.Fatal(err)
				}
				if has {
					t.Errorf("%s has %s on %s", role, priv, table)
				}
			}
		}
	}

	writer := openRole(t, base, "context_writer", "context_writer")
	processor := openRole(t, base, "context_processor", "context_processor")
	for _, c := range []struct {
		name string
		st   *store.Store
	}{{"writer", writer}, {"processor", processor}} {
		for _, table := range []string{"raw_items", "documents", "people", "identities", "change_log"} {
			if _, err := c.st.Pool.Exec(ctx, `DELETE FROM `+table); !isDenied(err) {
				t.Errorf("%s DELETE FROM %s: %v, want permission denied", c.name, table, err)
			}
		}
	}
}

func TestProcessingBacklogCountsOnly(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if _, err := st.Land(ctx, "email", "b-1", []byte(`{"subject":"secret"}`), "h1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET landed_at = now() - interval '9 hours'`); err != nil {
		t.Fatal(err)
	}
	b, err := st.ProcessingBacklog(ctx, 8*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if b.Unfinished != 1 || b.StuckForOver != 1 || b.OldestAge < 8*time.Hour {
		t.Fatalf("backlog = %+v", b)
	}
}

// SA-316: a deleted calendar or contact leaves through one SECURITY DEFINER
// function. The writer may call it and still cannot DELETE; the processor and
// the read role cannot call it; it refuses sources other than calendar/contacts.
func TestTombstoneFunctionIsNarrow(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	writer := openRole(t, base, "context_writer", "context_writer")
	processor := openRole(t, base, "context_processor", "context_processor")
	mcpRole := openRole(t, base, "context_mcp", "context_mcp")

	for _, src := range []string{"contacts", "email"} {
		if _, err := admin.Land(ctx, src, "x-1", []byte(`{"uid":"x-1"}`), "h", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.TombstoneSourceItem(ctx, "email", "x-1"); err == nil {
		t.Fatal("tombstone accepted the email source")
	}
	for name, st := range map[string]*store.Store{"processor": processor, "mcp": mcpRole} {
		if _, err := st.TombstoneSourceItem(ctx, "contacts", "x-1"); !isDenied(err) {
			t.Fatalf("%s tombstone: %v, want permission denied", name, err)
		}
	}
	if _, err := writer.Pool.Exec(ctx, `DELETE FROM raw_items`); !isDenied(err) {
		t.Fatalf("writer delete: %v", err)
	}
	found, err := writer.TombstoneSourceItem(ctx, "contacts", "x-1")
	if err != nil || !found {
		t.Fatalf("writer tombstone: found=%v err=%v", found, err)
	}
	if found, _ := writer.TombstoneSourceItem(ctx, "contacts", "x-1"); found {
		t.Fatal("second tombstone found a row")
	}
	if n, _ := admin.CountRaw(ctx, "email"); n != 1 {
		t.Fatalf("email row count %d, want untouched", n)
	}
	if _, err := writer.Pool.Exec(ctx, `SELECT 1 FROM tombstones`); !isDenied(err) {
		t.Fatalf("writer reads tombstones: %v", err)
	}
}

// SA-412: 011 may grant context_retention to the executing role so ALTER ...
// OWNER can run, and must take it back. Nobody but the retention role itself
// may be a member afterwards, and the migrator in particular is not.
func TestMigratorKeepsNoRetentionMembership(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	rows, err := admin.Pool.Query(ctx, `
		SELECT m.rolname FROM pg_auth_members am
		JOIN pg_roles r ON r.oid = am.roleid
		JOIN pg_roles m ON m.oid = am.member
		WHERE r.rolname = 'context_retention'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var member string
		if err := rows.Scan(&member); err != nil {
			t.Fatal(err)
		}
		t.Errorf("%s is still a member of context_retention after migrations.Up", member)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var viaMigrator bool
	if err := admin.Pool.QueryRow(ctx, `SELECT pg_has_role('context_migrator', 'context_retention', 'MEMBER')`).Scan(&viaMigrator); err != nil {
		t.Fatal(err)
	}
	if viaMigrator {
		t.Error("context_migrator can act as context_retention")
	}
}

// SA-445: the worker records quarantines and halts as context_writer. No
// other runtime role may write the quarantine, and nobody gets DELETE.
func TestQuarantineGrantsAreWriterOnly(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	writer := openRole(t, base, "context_writer", "context_writer")
	q := store.Quarantine{Source: "email", ItemID: "0123456789ab", Mailbox: "INBOX", UID: 7, SQLState: "22P05"}
	if err := writer.RecordQuarantine(ctx, q); err != nil {
		t.Fatalf("writer quarantine: %v", err)
	}
	if err := writer.HaltForQuarantine(ctx, "email", "quarantine_halt"); err != nil {
		t.Fatalf("writer halt: %v", err)
	}
	if at, err := writer.QuarantineHaltedAt(ctx, "email"); err != nil || at == nil {
		t.Fatalf("writer read halt: %v %v", at, err)
	}
	if err := writer.ClearQuarantineHalt(ctx, "email"); err != nil {
		t.Fatalf("writer clear halt: %v", err)
	}
	for _, role := range []string{"context_mcp", "context_processor"} {
		other := openRole(t, base, role, role)
		if _, err := other.Pool.Exec(ctx, `INSERT INTO ingest_quarantine (source, item_id, sqlstate) VALUES ('email', 'aaaaaaaaaaaa', '22P05')`); !isDenied(err) {
			t.Errorf("%s insert quarantine: %v, want permission denied", role, err)
		}
	}
	if _, err := writer.Pool.Exec(ctx, `DELETE FROM ingest_quarantine`); !isDenied(err) {
		t.Errorf("writer delete quarantine: %v, want permission denied", err)
	}
	// The record holds a 12-hex id and an SQLSTATE, nothing free-form.
	if _, err := admin.Pool.Exec(ctx, `INSERT INTO ingest_quarantine (source, item_id, sqlstate) VALUES ('email', 'Subject: hi', '22P05')`); err == nil {
		t.Error("a non-hex item_id was accepted")
	}
	if err := migrations.AssertLimitedRoles(ctx, admin.Pool); err != nil {
		t.Fatalf("limited roles after 012: %v", err)
	}
}

func TestWriterCannotAcknowledgeQuarantine(t *testing.T) {
	_ = testutil.Store(t) // apply migrations
	ctx := context.Background()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	writer := openRole(t, base, "context_writer", "context_writer")
	migrator := openRole(t, base, "context_migrator", "context_migrator")
	mcp := openRole(t, base, "context_mcp", "context_mcp")

	if err := writer.RecordQuarantine(ctx, store.Quarantine{
		Source: "email", ItemID: "bbbbbbbbbbbb", Mailbox: "INBOX", UID: 99, SQLState: "POISN",
	}); err != nil {
		t.Fatalf("writer should still insert an ordinary quarantine row: %v", err)
	}
	var ackedAt any
	if err := writer.Pool.QueryRow(ctx, `SELECT acknowledged_at FROM ingest_quarantine WHERE item_id = 'bbbbbbbbbbbb'`).Scan(&ackedAt); err != nil {
		t.Fatalf("writer select: %v", err)
	}
	if ackedAt != nil {
		t.Fatalf("ack column defaulted to %v, want null", ackedAt)
	}

	if _, err := writer.Pool.Exec(ctx, `
		UPDATE ingest_quarantine SET acknowledged_at = now(), acknowledged_by = 'writer', ack_reason = 'nope'
		WHERE item_id = 'bbbbbbbbbbbb'
	`); !isDenied(err) {
		t.Fatalf("writer UPDATE ack columns: %v, want 42501", err)
	}
	if _, err := writer.Pool.Exec(ctx, `
		INSERT INTO ingest_quarantine (source, item_id, sqlstate, acknowledged_at, acknowledged_by, ack_reason)
		VALUES ('email', 'cccccccccccc', 'POISN', now(), 'writer', 'nope')
	`); !isDenied(err) {
		t.Fatalf("writer INSERT with ack columns: %v, want 42501", err)
	}

	if _, err := migrator.Pool.Exec(ctx, `
		UPDATE ingest_quarantine SET acknowledged_at = now(), acknowledged_by = 'ops', ack_reason = 'reviewed §14.17'
		WHERE item_id = 'bbbbbbbbbbbb'
	`); err != nil {
		t.Fatalf("migrator should be able to acknowledge: %v", err)
	}
	var n int
	if err := mcp.Pool.QueryRow(ctx, `
		SELECT count(*) FROM ingest_quarantine WHERE item_id = 'bbbbbbbbbbbb' AND acknowledged_at IS NOT NULL
	`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("mcp should SELECT acknowledged rows: n=%d err=%v", n, err)
	}
	if _, err := mcp.Pool.Exec(ctx, `
		UPDATE ingest_quarantine SET acknowledged_at = now() WHERE item_id = 'bbbbbbbbbbbb'
	`); !isDenied(err) {
		t.Fatalf("mcp UPDATE ack: %v, want 42501", err)
	}
}
