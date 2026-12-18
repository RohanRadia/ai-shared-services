package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// backdate sets deleted_at on a raw item's locations. The write-once trigger is
// disabled for the fixture only (a superuser-side test shortcut).
func backdate(t *testing.T, st *store.Store, raw uuid.UUID, when time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{`ALTER TABLE email_locations DISABLE TRIGGER email_location_guard`} {
		if _, err := st.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	defer st.Pool.Exec(ctx, `ALTER TABLE email_locations ENABLE TRIGGER email_location_guard`)
	if _, err := st.Pool.Exec(ctx, `UPDATE email_locations SET deleted_at = $2 WHERE raw_item_id = $1`, raw, when); err != nil {
		t.Fatal(err)
	}
}

func TestMS11cPurgeDeletedMailTwoYearsWithDerivedData(t *testing.T) {
	admin := testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	old := insertMail(t, admin, "old", "INBOX", time.Hour)
	young := insertMail(t, admin, "young", "INBOX", time.Hour)
	live := insertMail(t, admin, "live", "INBOX", time.Hour)
	for _, r := range []uuid.UUID{old, young, live} {
		addLoc(t, admin, r, "INBOX", sp("inbox"), 1, int(time.Now().UnixNano()%1e6)+int(r[0]), false)
	}
	var oldDoc uuid.UUID
	_ = admin.Pool.QueryRow(ctx, `SELECT id FROM documents WHERE raw_item_id=$1`, old).Scan(&oldDoc)
	if _, err := admin.Pool.Exec(ctx, `INSERT INTO change_log (entity, entity_id, source, op, summary) VALUES ('document',$1,'email','upsert','derived')`, oldDoc); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{old, young} {
		if ok, err := admin.Pool.Exec(ctx, `UPDATE email_locations SET deleted_at = now() WHERE raw_item_id=$1`, id); err != nil || ok.RowsAffected() != 1 {
			t.Fatal(err)
		}
	}
	// The document is marked by the trigger, nothing is deleted yet.
	var marked int
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE deleted_at IS NOT NULL`).Scan(&marked)
	if marked != 2 {
		t.Fatalf("documents marked = %d, want 2", marked)
	}
	backdate(t, admin, old, now.AddDate(-2, 0, -1))
	backdate(t, admin, young, now.AddDate(-2, 0, 1))

	dry, err := ret.PurgeDeletedMail(ctx, now, false)
	if err != nil || dry.RawItems != 1 {
		t.Fatalf("dry run = %+v %v", dry, err)
	}
	if n := countQ(t, admin, `SELECT count(*) FROM raw_items`); n != 3 {
		t.Fatalf("dry run deleted rows (%d left)", n)
	}
	got, err := ret.PurgeDeletedMail(ctx, now, true)
	if err != nil || got.RawItems != 1 || got.Documents != 1 {
		t.Fatalf("purge = %+v %v", got, err)
	}
	if n := countQ(t, admin, `SELECT count(*) FROM raw_items WHERE id = '`+old.String()+`'`); n != 0 {
		t.Fatal("old raw row survived")
	}
	if n := countQ(t, admin, `SELECT count(*) FROM email_locations WHERE raw_item_id = '`+old.String()+`'`); n != 0 {
		t.Fatal("old location survived")
	}
	if n := countQ(t, admin, `SELECT count(*) FROM documents WHERE id = '`+oldDoc.String()+`'`); n != 0 {
		t.Fatal("old document (and its embedding) survived")
	}
	if n := countQ(t, admin, `SELECT count(*) FROM change_log WHERE entity_id = '`+oldDoc.String()+`'`); n != 0 {
		t.Fatal("derived change_log survived")
	}
	if n := countQ(t, admin, `SELECT count(*) FROM raw_items`); n != 2 {
		t.Fatalf("young and live rows must stay, %d left", n)
	}
	if n := countQ(t, admin, `SELECT count(*) FROM change_log WHERE entity='purge' AND summary LIKE 'deleted_mail %'`); n != 1 {
		t.Fatal("purge was not audited")
	}
}

func TestMS11cWriterClosesLocationsButCannotClearOrDelete(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	raw := insertMail(t, admin, "w", "INBOX", time.Hour)
	addLoc(t, admin, raw, "INBOX", sp("inbox"), 1, 1, false)
	live, err := writer.LiveLocationsInFolder(ctx, "INBOX", 1)
	if err != nil || len(live) != 1 || live[0].MessageID != "w" {
		t.Fatalf("live = %+v %v", live, err)
	}
	if ok, err := writer.CloseLocation(ctx, live[0].ID, store.CloseDeleted); err != nil || !ok {
		t.Fatalf("close: %v %v", ok, err)
	}
	if ok, _ := writer.CloseLocation(ctx, live[0].ID, store.CloseDeleted); ok {
		t.Fatal("a closed row was closed again")
	}
	if _, err := writer.Pool.Exec(ctx, `UPDATE email_locations SET deleted_at = NULL`); err == nil {
		t.Fatal("writer cleared deleted_at")
	}
	if _, err := writer.Pool.Exec(ctx, `DELETE FROM email_locations`); err == nil {
		t.Fatal("writer deleted a location")
	}
	if _, err := writer.Pool.Exec(ctx, `UPDATE documents SET deleted_at = NULL`); err == nil {
		t.Fatal("writer updated documents directly")
	}
	// A superseded row is never closed.
	raw2 := insertMail(t, admin, "w2", "INBOX", time.Hour)
	addLoc(t, admin, raw2, "INBOX", sp("inbox"), 1, 2, true)
	if l, _ := writer.LiveLocationsInFolder(ctx, "INBOX", 1); len(l) != 0 {
		t.Fatalf("superseded row listed as live: %+v", l)
	}
}

func TestMS11cMovedOrDeletedSentLocationStopsCountingForClassA(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ctx := context.Background()
	const bob = "bob@example.invalid"
	raw := insertMail(t, admin, "sent1", "Archive", 24*time.Hour)
	addLoc(t, admin, raw, "Archive", sp("archive"), 1, 1, false)
	addLoc(t, admin, raw, "Sent Messages", sp("sent"), 1, 2, false)
	if ok, _ := mcp.ClassAEligibleIdentity(ctx, "email", bob); !ok {
		t.Fatal("live sent location should count")
	}
	if _, err := admin.Pool.Exec(ctx, `UPDATE email_locations SET moved_at = now() WHERE role = 'sent'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := mcp.ClassAEligibleIdentity(ctx, "email", bob); ok {
		t.Fatal("a sent location that was moved out still counts")
	}
}

func countQ(t *testing.T, st *store.Store, q string) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
