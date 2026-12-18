package store_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func testBaseURL() string {
	if v := os.Getenv("TEST_DATABASE_URL"); v != "" {
		return v
	}
	return "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
}

// landProcessedMail lands one email and runs it to a document, as the
// processor would, so purge has raw rows, documents and identities to count.
func landProcessedMail(t *testing.T, st *store.Store, addr, id string, received time.Time) {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(map[string]any{
		"message_id": id, "subject": "hello", "body": "body " + id,
		"from": []map[string]string{{"email": addr}}, "date": received,
	})
	if err != nil {
		t.Fatal(err)
	}
	landed, err := st.Land(ctx, "email", "mid:"+id, raw, "", received)
	if err != nil || !landed.Changed {
		t.Fatalf("land %s: %+v %v", id, landed, err)
	}
	claimed, err := st.Claim(ctx, 20, time.Minute, 8)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range claimed {
		if c.ID != landed.ID {
			continue
		}
		err := st.Finish(ctx, c, store.Document{Kind: "email", Title: "hello", Body: "body " + id, OccurredAt: received},
			[]store.Identity{{Kind: "email", Value: addr, Display: addr, Source: "email", Primary: true, Confidence: 1}})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("claim missed %s", id)
}

func tableCounts(t *testing.T, st *store.Store) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range []string{"raw_items", "documents", "identities", "people", "change_log"} {
		var n int
		if err := st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[table] = n
	}
	return out
}

func sameCounts(a, b map[string]int) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestRetentionRoleDryRunReportsAndChangesNothing(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	landProcessedMail(t, admin, "old@example.com", "old-1", time.Now().UTC().Add(-48*time.Hour))
	landProcessedMail(t, admin, "new@example.com", "new-1", time.Now().UTC())
	before := tableCounts(t, admin)

	ret := openRole(t, testBaseURL(), "context_retention", "context_retention")
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	req := store.PurgeRequest{Kind: store.SelectorSource, Source: "email", OlderThan: &cutoff}
	got, err := ret.Purge(ctx, req)
	if err != nil {
		t.Fatalf("dry run as context_retention: %v", err)
	}
	if got.RawItems != 1 || got.Documents != 1 {
		t.Fatalf("dry-run counts = %+v, want 1 raw item and 1 document", got)
	}
	if after := tableCounts(t, admin); !sameCounts(before, after) {
		t.Fatalf("dry run changed rows: before %v after %v", before, after)
	}

	// The read-only MCP/health role must be refused, with or without matching rows.
	mcpRole := openRole(t, testBaseURL(), "context_mcp", "context_mcp")
	_, err = mcpRole.Purge(ctx, req)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("dry run as context_mcp = %v, want permission denied", err)
	}
	if after := tableCounts(t, admin); !sameCounts(before, after) {
		t.Fatalf("refused purge changed rows: before %v after %v", before, after)
	}
}

func TestRetentionRoleApplyDeletesOnlyOldRows(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	landProcessedMail(t, admin, "old@example.com", "old-2", time.Now().UTC().Add(-48*time.Hour))
	landProcessedMail(t, admin, "new@example.com", "new-2", time.Now().UTC())

	ret := openRole(t, testBaseURL(), "context_retention", "context_retention")
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	got, err := ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorSource, Source: "email", OlderThan: &cutoff, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.RawItems != 1 {
		t.Fatalf("purged %d raw items, want 1", got.RawItems)
	}
	c := tableCounts(t, admin)
	if c["raw_items"] != 1 || c["documents"] != 1 {
		t.Fatalf("after apply counts = %v, want the recent row kept", c)
	}
	var tombstones int
	if err := admin.Pool.QueryRow(ctx, `SELECT count(*) FROM change_log WHERE op = 'purge'`).Scan(&tombstones); err != nil {
		t.Fatal(err)
	}
	if tombstones != 1 {
		t.Fatalf("tombstones = %d, want 1", tombstones)
	}
}

func TestContextMCPAndWriterCannotDelete(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	landProcessedMail(t, admin, "a@example.com", "del-1", time.Now().UTC())
	for _, role := range []string{"context_mcp", "context_writer", "context_processor"} {
		st := openRole(t, testBaseURL(), role, role)
		for _, q := range []string{`DELETE FROM raw_items`, `DELETE FROM documents`, `DELETE FROM change_log`} {
			if _, err := st.Pool.Exec(ctx, q); !isDenied(err) {
				t.Fatalf("%s: %s: %v, want permission denied", role, q, err)
			}
		}
	}
}

func TestPurgeEmailAndCardPhonesIgnoreNullAndScalarArrays(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Seed payloads with JSON null and scalar values in every array field read by
	// selectRawIDs(SelectorEmail) and cardPhones.
	for _, item := range []struct {
		source, id, payload string
	}{
		{"email", "mid:null-fields", `{"from":null,"to":null,"cc":null,"bcc":null,"reply_to":null}`},
		{"email", "mid:scalar-fields", `{"from":"bad","to":"bad","cc":1,"bcc":true,"reply_to":"bad"}`},
		{"calendar", "ev-null-att", `{"uid":"ev-null-att","attendees":null}`},
		{"calendar", "ev-scalar-att", `{"uid":"ev-scalar-att","attendees":"not-an-array"}`},
		{"contacts", "card-null-emails", `{"uid":"card-null-emails","emails":null,"phones":null}`},
		{"contacts", "card-target-null-phones", `{"uid":"card-target-null-phones","emails":["target@example.com"],"phones":null}`},
		{"contacts", "card-target-scalar-phones", `{"uid":"card-target-scalar-phones","emails":["target@example.com"],"phones":"+15550100099"}`},
	} {
		if _, err := admin.Land(ctx, item.source, item.id, []byte(item.payload), "", now); err != nil {
			t.Fatalf("land %s/%s: %v", item.source, item.id, err)
		}
	}

	ret := openRole(t, testBaseURL(), "context_retention", "context_retention")
	got, err := ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorEmail, Email: "target@example.com", Apply: true})
	if err != nil {
		t.Fatalf("purge email with null/scalar arrays: %v", err)
	}
	if got.RawItems != 2 {
		t.Fatalf("purged raw_items=%d, want 2", got.RawItems)
	}
}
