// Package migrations applies the embedded SQL files in order.
//
// Each file runs in its own transaction. An advisory lock stops two Cloud Run
// instances, or a deploy job and a starting server, from applying at once.
package migrations

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed *.sql
var files embed.FS

// LockKey is the Postgres advisory lock used around a migration run.
const LockKey int64 = 7143203

// ErrPending means an embedded migration is not recorded yet.
// Limited roles hit this after a privilege error; they wait rather than DDL.
var ErrPending = errors.New("migrations are not all applied")

// IsPrivilege reports whether err is a Postgres permission denial.
func IsPrivilege(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}

// Ensure applies pending migrations when the role is allowed to.
// A permission error falls back to checking that every embedded version is
// already recorded. Callers that are not the migrator must not be granted DDL
// to make this apply.
func Ensure(ctx context.Context, pool *pgxpool.Pool) error {
	err := Up(ctx, pool)
	if err == nil || !IsPrivilege(err) {
		return err
	}
	if checkErr := Check(ctx, pool); checkErr != nil {
		return checkErr
	}
	return nil
}

// limitedRoleCheck is the post-migrate assertion. Any row is a role that
// still has Cloud SQL's default admin attributes.
const limitedRoleCheck = `
SELECT r.rolname
FROM pg_roles r
WHERE (r.rolname IN ('context_writer', 'context_processor', 'context_mcp', 'context_retention', 'context_notes', 'context_owner', 'context_dispatcher', 'context_approval', 'context_outbox_owner', 'context_r_gate', 'context_ops')
       OR r.rolname ~ '^context-ops-(r-gate|notice-selftest)@')
  AND (
    r.rolcreaterole
    OR r.rolcreatedb
    OR r.rolsuper
    OR r.rolbypassrls
    OR CASE
      WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'postgres')
      THEN pg_has_role(r.rolname, 'postgres', 'MEMBER')
      ELSE false
    END
    OR CASE
      WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser')
      THEN pg_has_role(r.rolname, 'cloudsqlsuperuser', 'MEMBER')
      ELSE false
    END
    OR has_schema_privilege(r.rolname, 'public', 'CREATE')
  )`

// AssertLimitedRoles fails when a writer, processor, mcp, retention, or notes role can create
// roles or databases, bypass row security, or is a member of postgres or
// cloudsqlsuperuser. The error lists role names only.
func AssertLimitedRoles(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, limitedRoleCheck)
	if err != nil {
		return fmt.Errorf("limited role check: %w", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("limited role check: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("limited role check: %w", err)
	}
	if len(names) > 0 {
		return fmt.Errorf("limited roles have elevated attributes: %s", strings.Join(names, ", "))
	}
	return nil
}

// opsIAMMembers grants the two ADR-0016 group roles to the Cloud SQL IAM users of the two
// one-shot ops jobs, if they exist. Terraform creates those users (type
// CLOUD_IAM_SERVICE_ACCOUNT, no password) possibly after migration 041 ran, so the migrate
// job repeats this after every Up. Only these two exact name shapes are granted, each to
// its own role; nothing else is ever granted here.
const opsIAMMembers = `
DO $$
DECLARE
  r record;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_r_gate')
     OR NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_ops') THEN
    RETURN;
  END IF;
  FOR r IN SELECT rolname FROM pg_roles
           WHERE rolname ~ '^context-ops-r-gate@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam$'
             AND NOT pg_has_role(rolname, 'context_r_gate', 'MEMBER') LOOP
    EXECUTE format('GRANT context_r_gate TO %I', r.rolname);
  END LOOP;
  FOR r IN SELECT rolname FROM pg_roles
           WHERE rolname ~ '^context-ops-notice-selftest@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam$'
             AND NOT pg_has_role(rolname, 'context_ops', 'MEMBER') LOOP
    EXECUTE format('GRANT context_ops TO %I', r.rolname);
  END LOOP;
END $$`

// GrantOpsIAMMembers is run by the migrate job after Up (see opsIAMMembers).
func GrantOpsIAMMembers(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, opsIAMMembers); err != nil {
		return fmt.Errorf("ops iam members: %w", err)
	}
	return nil
}

// Check reports ErrPending when an embedded file is missing from schema_migrations.
func Check(ctx context.Context, pool *pgxpool.Pool) error {
	names, err := migrationFiles()
	if err != nil {
		return err
	}
	rows, err := pool.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()
	have := map[string]*string{}
	for rows.Next() {
		var version string
		var checksum *string
		if err := rows.Scan(&version, &checksum); err != nil {
			return err
		}
		have[version] = checksum
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		version := strings.TrimSuffix(name, ".sql")
		recorded, ok := have[version]
		if !ok {
			return fmt.Errorf("%w: %s", ErrPending, version)
		}
		body, err := files.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		got := ""
		if recorded != nil {
			got = *recorded
		}
		if err := verifyChecksum(version, got, fileChecksum(body)); err != nil {
			return err
		}
	}
	return nil
}

// Up applies any embedded migration that is not yet recorded.
func Up(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate acquire: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, LockKey); err != nil {
		return fmt.Errorf("migrate lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, LockKey)
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version text PRIMARY KEY,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("migrate bookkeeping: %w", err)
	}
	if _, err := conn.Exec(ctx, `
		ALTER TABLE schema_migrations
		  ADD COLUMN IF NOT EXISTS checksum text`); err != nil {
		return fmt.Errorf("migrate bookkeeping checksum: %w", err)
	}

	names, err := migrationFiles()
	if err != nil {
		return err
	}

	for _, name := range names {
		version := strings.TrimSuffix(name, ".sql")
		body, err := files.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		sum := fileChecksum(body)
		applied, recorded, err := appliedChecksum(ctx, conn, version)
		if err != nil {
			return err
		}
		if applied {
			if err := verifyChecksum(version, recorded, sum); err != nil {
				return err
			}
			if recorded == "" {
				if _, err := conn.Exec(ctx, `UPDATE schema_migrations SET checksum = $2 WHERE version = $1 AND checksum IS NULL`, version, sum); err != nil {
					return fmt.Errorf("backfill checksum %s: %w", version, err)
				}
			}
			continue
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, checksum) VALUES ($1, $2)`, version, sum); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record %s: %w", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit %s: %w", name, err)
		}
	}
	return nil
}

// rowQuerier is the part of a pgx connection that isApplied needs.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// isApplied reports whether version is recorded in schema_migrations. Only
// "no rows" means pending. Any other error (for example 42501 permission
// denied) is returned wrapped so callers can detect it with IsPrivilege and
// fall back to the bootstrap role instead of re-running an applied file.
func isApplied(ctx context.Context, q rowQuerier, version string) (bool, error) {
	applied, _, err := appliedChecksum(ctx, q, version)
	return applied, err
}

// appliedChecksum reports whether version is recorded and, if so, the stored
// SHA-256 (empty when the pre-checksum row has a NULL checksum).
func appliedChecksum(ctx context.Context, q rowQuerier, version string) (bool, string, error) {
	var checksum *string
	err := q.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version = $1`, version).Scan(&checksum)
	switch {
	case err == nil:
		if checksum == nil {
			return true, "", nil
		}
		return true, *checksum, nil
	case errors.Is(err, pgx.ErrNoRows):
		return false, "", nil
	default:
		return false, "", fmt.Errorf("check %s applied: %w", version, err)
	}
}

// ErrChecksumMismatch means an applied migration's recorded SHA-256 does not
// match the embedded file. The runner refuses to continue.
var ErrChecksumMismatch = errors.New("migration checksum mismatch")

func fileChecksum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func verifyChecksum(version, recorded, want string) error {
	if recorded == "" {
		// Legacy row from before checksums were recorded: do not fail closed
		// on NULL; Up backfills. Check also allows NULL (not yet backfilled).
		return nil
	}
	if !strings.EqualFold(recorded, want) {
		return fmt.Errorf("%w: %s", ErrChecksumMismatch, version)
	}
	return nil
}

func migrationFiles() ([]string, error) {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}
