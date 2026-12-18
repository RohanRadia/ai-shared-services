package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestOutboxItemStatePrintsNamedColumnsAsRetention(t *testing.T) {
	testutil.Store(t)
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_retention"))
	t.Setenv("DATABASE_URL_RETENTION_FILE", "")
	t.Setenv("DATABASE_URL_RETENTION_SECRET", "")
	t.Setenv("DATABASE_URL", roleURL(t, "context_mcp"))
	var buf bytes.Buffer
	if err := cmdOutboxItemState(context.Background(), nil, &buf); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, buf.String())
	}
	if len(rows) != 3 {
		t.Fatalf("rows=%d, want 3 test-window slots\n%s", len(rows), buf.String())
	}
	want := map[string]bool{}
	for _, c := range outboxItemStateColumns {
		want[c] = true
	}
	for i, r := range rows {
		if len(r) != len(want) {
			t.Fatalf("row %d has %d keys %v, want only %v", i, len(r), keys(r), outboxItemStateColumns)
		}
		for k := range r {
			if !want[k] {
				t.Fatalf("row %d has unexpected column %q", i, k)
			}
		}
		slot, ok := r["slot"].(float64)
		if !ok || int(slot) != i+1 {
			t.Fatalf("row %d slot=%v, want %d", i, r["slot"], i+1)
		}
	}
	// Bodies, recipients and secrets must not appear anywhere in the output.
	lower := strings.ToLower(buf.String())
	for _, bad := range []string{"body", "recipient", "mime", "message-id", "message_id", "database-url", "password", "postgres://"} {
		if strings.Contains(lower, bad) {
			t.Errorf("output contains %q", bad)
		}
	}
}

func TestOutboxItemStateRefusesOtherRolesAndFallback(t *testing.T) {
	testutil.Store(t)
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_mcp"))
	t.Setenv("DATABASE_URL_RETENTION_FILE", "")
	t.Setenv("DATABASE_URL_RETENTION_SECRET", "")
	var buf bytes.Buffer
	if err := cmdOutboxItemState(context.Background(), nil, &buf); err == nil {
		t.Fatal("ran with a context_mcp URL")
	}
	t.Setenv("DATABASE_URL_RETENTION", "")
	t.Setenv("DATABASE_URL", roleURL(t, "context_retention"))
	if err := cmdOutboxItemState(context.Background(), nil, &buf); err == nil {
		t.Fatal("fell back to DATABASE_URL")
	}
	t.Setenv("DATABASE_URL", roleURL(t, "context_owner"))
	t.Setenv("DATABASE_URL_OWNER", roleURL(t, "context_owner"))
	if err := cmdOutboxItemState(context.Background(), nil, &buf); err == nil {
		t.Fatal("accepted the owner DSN")
	}
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_retention"))
	if err := cmdOutboxItemState(context.Background(), []string{"--purge"}, &buf); err == nil {
		t.Fatal("accepted unexpected arguments")
	}
	if buf.Len() != 0 {
		t.Fatalf("refusal paths wrote output: %s", buf.String())
	}
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
