package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func roleURL(t *testing.T, user string) string {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, user)
	return u.String()
}

func seedOldMail(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	old := time.Now().UTC().Add(-72 * time.Hour)
	raw, _ := json.Marshal(map[string]any{"message_id": "old", "subject": "s", "body": "b",
		"from": []map[string]string{{"email": "old@example.com"}}, "date": old})
	if _, err := st.Land(ctx, "email", "mid:old", raw, "", old); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSuccess(ctx, "email", 1); err != nil {
		t.Fatal(err)
	}
}

// With a retention variable set and a health role that cannot DELETE, the
// health command still exits 0, deletes nothing, and source_health stays
// writable by the ingest role.
func TestHealthWithRetentionSetDoesNotDelete(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	seedOldMail(t, admin)

	t.Setenv("RETENTION_DAYS_EMAIL", "1")
	t.Setenv("DATABASE_URL", roleURL(t, "context_mcp"))
	if err := cmdHealth(ctx); err != nil {
		t.Fatalf("context health as context_mcp with RETENTION_DAYS_EMAIL=1: %v", err)
	}
	n, err := admin.CountRaw(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("health deleted raw rows: %d left, want 1", n)
	}

	writer, err := store.Open(ctx, roleURL(t, "context_writer"))
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := writer.RecordSuccess(ctx, "email", 0); err != nil {
		t.Fatalf("source_health no longer updatable: %v", err)
	}
}

func TestRetentionCommandDryRunThenApply(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	seedOldMail(t, admin)
	ret, err := store.Open(ctx, roleURL(t, "context_retention"))
	if err != nil {
		t.Fatal(err)
	}
	defer ret.Close()

	days := map[string]int{"email": 1}
	if err := applyRetention(ctx, ret, days, false, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if n, _ := admin.CountRaw(ctx, "email"); n != 1 {
		t.Fatalf("dry run left %d rows, want 1", n)
	}
	if err := applyRetention(ctx, ret, days, true, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if n, _ := admin.CountRaw(ctx, "email"); n != 0 {
		t.Fatalf("apply left %d rows, want 0", n)
	}
}

func TestRetentionCommandRefusesOtherRoles(t *testing.T) {
	t.Setenv("RETENTION_DAYS_EMAIL", "1")
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_mcp"))
	t.Setenv("DATABASE_URL_RETENTION_FILE", "")
	if err := cmdRetention(context.Background(), []string{"--dry-run"}); err == nil {
		t.Fatal("retention ran with a context_mcp URL")
	}
	t.Setenv("DATABASE_URL_RETENTION", "")
	t.Setenv("DATABASE_URL", roleURL(t, "context_retention"))
	if err := cmdRetention(context.Background(), []string{"--dry-run"}); err == nil {
		t.Fatal("retention fell back to DATABASE_URL")
	}
}

func TestRetentionWithNothingSetIsANoop(t *testing.T) {
	for _, k := range []string{"EMAIL", "WHATSAPP", "PLAUD", "CALENDAR", "CONTACTS"} {
		t.Setenv("RETENTION_DAYS_"+k, "")
	}
	t.Setenv("DATABASE_URL_RETENTION", "")
	if err := cmdRetention(context.Background(), nil); err != nil {
		t.Fatalf("no retention variables should exit 0: %v", err)
	}
}

func TestParsePurgeDryRunFlag(t *testing.T) {
	req, _, err := parsePurge([]string{"--source", "email", "--dry-run"})
	if err != nil || req.Apply {
		t.Fatalf("--dry-run: apply=%v err=%v", req.Apply, err)
	}
	if _, _, err := parsePurge([]string{"--source", "email", "--dry-run", "--yes"}); err == nil {
		t.Fatal("--dry-run with --yes should be rejected")
	}
	if req, _, err := parsePurge([]string{"--source", "email", "--yes"}); err != nil || !req.Apply {
		t.Fatalf("--yes: apply=%v err=%v", req.Apply, err)
	}
}
