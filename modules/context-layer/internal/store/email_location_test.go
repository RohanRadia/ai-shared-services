package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// landMail lands one fake email (Bcc and Reply-To optional) as the writer role
// and finishes it as the admin store, returning the document id.
func landMail(t *testing.T, writer, admin *store.Store, id string, extra map[string]any, sens string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	p := map[string]any{
		"message_id": id, "subject": "hello", "body": "body " + id, "date": time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC),
		"from": []map[string]string{{"email": "alice@example.invalid"}},
	}
	for k, v := range extra {
		p[k] = v
	}
	raw, _ := json.Marshal(p)
	res, err := writer.Land(ctx, "email", "mid:"+id, raw, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Changed {
		claimed, err := admin.Claim(ctx, 20, time.Minute, 8)
		if err != nil {
			t.Fatal(err)
		}
		emb := make([]float32, 768)
		emb[0] = 1
		for _, c := range claimed {
			if err := admin.Finish(ctx, c, store.Document{Kind: "email", Title: "hello", Body: "body " + id, Embedding: emb}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	var doc uuid.UUID
	if err := admin.Pool.QueryRow(ctx, `SELECT id FROM documents WHERE source_id = $1`, "mid:"+id).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestMS11LocationsKeepOneDocumentAndAllFolders(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	doc := landMail(t, writer, admin, "m1@example.invalid", nil, "")
	if err := writer.RecordEmailLocation(ctx, "mid:m1@example.invalid", "INBOX", "", 7, 11); err != nil {
		t.Fatalf("writer records a location: %v", err)
	}
	// The same message found in Archive: lands as a no-op, one more location.
	landMail(t, writer, admin, "m1@example.invalid", nil, "")
	if err := writer.RecordEmailLocation(ctx, "mid:m1@example.invalid", "Archive", "", 3, 5); err != nil {
		t.Fatal(err)
	}
	// Idempotent.
	if err := writer.RecordEmailLocation(ctx, "mid:m1@example.invalid", "Archive", "", 3, 5); err != nil {
		t.Fatal(err)
	}
	var docs int
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*) FROM documents`).Scan(&docs)
	if docs != 1 {
		t.Fatalf("documents = %d, want 1", docs)
	}
	locs, err := admin.EmailLocations(ctx, doc)
	if err != nil || len(locs) != 2 {
		t.Fatalf("locations = %+v %v, want INBOX and Archive", locs, err)
	}
	got := map[string]store.EmailLocation{}
	for _, l := range locs {
		got[l.Folder] = l
	}
	if got["INBOX"].UIDValidity != 7 || got["INBOX"].UID != 11 || got["Archive"].UID != 5 {
		t.Fatalf("locations = %+v", got)
	}
	// MCP's role can read them.
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	if l, err := mcp.EmailLocations(ctx, doc); err != nil || len(l) != 2 {
		t.Fatalf("context_mcp read: %v %v", l, err)
	}
	// A missing raw row is an error, not a silent no-op.
	if err := writer.RecordEmailLocation(ctx, "mid:nope@example.invalid", "INBOX", "", 1, 1); err == nil {
		t.Fatal("location for an unlanded message must fail")
	}
}

// AC3: a UIDVALIDITY change supersedes the folder's older rows (marked, not
// deleted) and the document is not duplicated.
func TestMS11UIDValidityChangeSupersedesOldLocations(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	doc := landMail(t, writer, admin, "m2@example.invalid", nil, "")
	if err := writer.RecordEmailLocation(ctx, "mid:m2@example.invalid", "Archive", "", 1, 4); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordEmailLocation(ctx, "mid:m2@example.invalid", "INBOX", "", 1, 9); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordEmailLocation(ctx, "mid:m2@example.invalid", "Archive", "", 2, 1); err != nil {
		t.Fatal(err)
	}
	locs, _ := admin.EmailLocations(ctx, doc)
	var archive, inbox int
	for _, l := range locs {
		switch l.Folder {
		case "Archive":
			archive++
			if l.UIDValidity != 2 || l.UID != 1 {
				t.Fatalf("archive location = %+v, want the new generation", l)
			}
		case "INBOX":
			inbox++
		}
	}
	if archive != 1 || inbox != 1 {
		t.Fatalf("current locations = %+v", locs)
	}
	var total, superseded int
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*), count(superseded_at) FROM email_locations`).Scan(&total, &superseded)
	if total != 3 || superseded != 1 {
		t.Fatalf("rows %d superseded %d, want 3 and 1 (marked, not deleted)", total, superseded)
	}
}

// AC2, AC9: erasing a correspondent (here only on Bcc and Reply-To, which the
// selector now covers) removes the raw row, the document with its embedding and
// every location row.
func TestMS11PurgeRemovesMailEmbeddingAndLocations(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	landMail(t, writer, admin, "gone@example.invalid", map[string]any{
		"bcc": []map[string]string{{"email": "erase.me@example.invalid"}}}, "")
	landMail(t, writer, admin, "kept@example.invalid", nil, "")
	for _, loc := range []struct {
		id, folder string
		uv, uid    uint32
	}{{"gone@example.invalid", "INBOX", 1, 1}, {"gone@example.invalid", "Archive", 1, 2}, {"kept@example.invalid", "INBOX", 1, 3}} {
		if err := writer.RecordEmailLocation(ctx, "mid:"+loc.id, loc.folder, "", loc.uv, loc.uid); err != nil {
			t.Fatal(err)
		}
	}
	var emb int
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE embedding IS NOT NULL`).Scan(&emb)
	if emb != 2 {
		t.Fatalf("embeddings = %d before purge", emb)
	}
	ret := openRole(t, testBaseURL(), "context_retention", "context_retention")
	got, err := ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorEmail, Email: "ERASE.ME@example.invalid", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.RawItems != 1 || got.Documents != 1 {
		t.Fatalf("purge counts = %+v", got)
	}
	var docs, withEmb, locs int
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*), count(embedding) FROM documents`).Scan(&docs, &withEmb)
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations`).Scan(&locs)
	if docs != 1 || withEmb != 1 || locs != 1 {
		t.Fatalf("after purge documents=%d embeddings=%d locations=%d, want 1/1/1", docs, withEmb, locs)
	}
	var sourceID string
	_ = admin.Pool.QueryRow(ctx, `SELECT d.source_id FROM email_locations l JOIN documents d USING (raw_item_id)`).Scan(&sourceID)
	if sourceID != "mid:kept@example.invalid" {
		t.Fatalf("surviving location belongs to %q", sourceID)
	}
}

// A document delete by any route (here tombstone-style raw delete) cascades.
func TestMS11RawDeleteCascadesLocations(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	landMail(t, writer, admin, "c1@example.invalid", nil, "")
	if err := writer.RecordEmailLocation(ctx, "mid:c1@example.invalid", "INBOX", "", 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `DELETE FROM raw_items`); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations`).Scan(&n)
	if n != 0 {
		t.Fatalf("locations left after the raw row was deleted: %d", n)
	}
}

// AC7: mail documents are personal by default and the CHECK refuses anything below it.
func TestMS11SensitivityFloor(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	doc := landMail(t, writer, admin, "s1@example.invalid", nil, "")
	var s string
	if err := admin.Pool.QueryRow(ctx, `SELECT sensitivity FROM documents WHERE id = $1`, doc).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s != "personal" {
		t.Fatalf("default sensitivity = %q, want personal", s)
	}
	for _, bad := range []string{"public", "normal", ""} {
		if _, err := admin.Pool.Exec(ctx, `UPDATE documents SET sensitivity = $1`, bad); err == nil {
			t.Fatalf("sensitivity %q accepted", bad)
		}
	}
}
