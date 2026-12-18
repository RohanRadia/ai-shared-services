package migrations_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/migrations"
)

func TestMigrationChecksumsRecordedAndMismatchFails(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if err := migrations.Up(ctx, st.Pool); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Check(ctx, st.Pool); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations WHERE checksum IS NULL OR checksum = ''`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d rows missing checksum after Up", n)
	}
	var sum string
	if err := st.Pool.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version = '018_llm_spend_reserved_max'`).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	if len(sum) != 64 {
		t.Fatalf("checksum=%q, want sha-256 hex", sum)
	}
	var original string
	if err := st.Pool.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version = '018_llm_spend_reserved_max'`).Scan(&original); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `UPDATE schema_migrations SET checksum = $1 WHERE version = '018_llm_spend_reserved_max'`, original)
	})
	if _, err := st.Pool.Exec(ctx, `UPDATE schema_migrations SET checksum = $1 WHERE version = '018_llm_spend_reserved_max'`, strings.Repeat("0", 64)); err != nil {
		t.Fatal(err)
	}
	err := migrations.Check(ctx, st.Pool)
	if !errors.Is(err, migrations.ErrChecksumMismatch) {
		t.Fatalf("Check after mismatch: %v", err)
	}
	err = migrations.Up(ctx, st.Pool)
	if !errors.Is(err, migrations.ErrChecksumMismatch) {
		t.Fatalf("Up after mismatch: %v", err)
	}
}
