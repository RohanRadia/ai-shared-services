package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestSyncRequestsMCPGrants(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	mcpRole := testutil.OpenRole(t, "context_mcp", 2)

	var selectOK, insSrc, insReq, insStatus, upStatus, delOK bool
	if err := admin.Pool.QueryRow(ctx, `SELECT
		has_table_privilege('context_mcp','sync_requests','SELECT'),
		has_column_privilege('context_mcp','sync_requests','source','INSERT'),
		has_column_privilege('context_mcp','sync_requests','requester','INSERT'),
		has_column_privilege('context_mcp','sync_requests','status','INSERT'),
		has_column_privilege('context_mcp','sync_requests','status','UPDATE') OR has_table_privilege('context_mcp','sync_requests','UPDATE'),
		has_table_privilege('context_mcp','sync_requests','DELETE')`).
		Scan(&selectOK, &insSrc, &insReq, &insStatus, &upStatus, &delOK); err != nil {
		t.Fatal(err)
	}
	if !selectOK || !insSrc || !insReq {
		t.Fatalf("mcp must SELECT and INSERT (source, requester): %v %v %v", selectOK, insSrc, insReq)
	}
	if insStatus || upStatus || delOK {
		t.Fatalf("mcp must not INSERT status, UPDATE or DELETE: %v %v %v", insStatus, upStatus, delOK)
	}

	id, _, err := mcpRole.CreateSyncRequest(ctx, "icloud_mail", "client-a")
	if err != nil {
		t.Fatalf("mcp insert: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `UPDATE sync_requests SET status='done'`); !isDenied(err) {
		t.Fatalf("mcp update: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `DELETE FROM sync_requests`); !isDenied(err) {
		t.Fatalf("mcp delete: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `INSERT INTO sync_requests (source, requester, status) VALUES ('icloud_calendar','client-a','done')`); !isDenied(err) {
		t.Fatalf("mcp insert status: %v", err)
	}
	if _, err := mcpRole.GetSyncRequest(ctx, id); err != nil {
		t.Fatalf("mcp select: %v", err)
	}

	// The writer may update only the result columns and cannot insert.
	writer := testutil.OpenRole(t, "context_writer", 2)
	if _, err := writer.Pool.Exec(ctx, `UPDATE sync_requests SET requester='x'`); !isDenied(err) {
		t.Fatalf("writer update requester: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `UPDATE sync_requests SET source='icloud_contacts'`); !isDenied(err) {
		t.Fatalf("writer update source: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `INSERT INTO sync_requests (source, requester) VALUES ('icloud_mail','w')`); !isDenied(err) {
		t.Fatalf("writer insert: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `DELETE FROM sync_requests`); !isDenied(err) {
		t.Fatalf("writer delete: %v", err)
	}
	// The retention role reads and deletes only.
	ret := testutil.OpenRole(t, "context_retention", 2)
	if _, err := ret.Pool.Exec(ctx, `UPDATE sync_requests SET status='done'`); !isDenied(err) {
		t.Fatalf("retention update: %v", err)
	}
	if _, err := ret.Pool.Exec(ctx, `DELETE FROM sync_requests WHERE requested_at < now() - interval '30 days'`); err != nil {
		t.Fatalf("retention delete: %v", err)
	}
}

func TestSyncRequestsChecks(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	for _, c := range []struct{ source, requester string }{
		{"whatsapp", "client-a"},
		{"email", "client-a"},
		{"icloud_mail", "A B"},
		{"icloud_mail", "Upper"},
		{"icloud_mail", ""},
		{"icloud_mail", string(make([]byte, 65))},
	} {
		if _, err := st.Pool.Exec(ctx, `INSERT INTO sync_requests (source, requester) VALUES ($1, $2)`, c.source, c.requester); err == nil {
			t.Fatalf("insert %q/%q should fail a CHECK", c.source, c.requester)
		}
	}
	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM sync_requests`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows=%d err=%v", n, err)
	}
	if store.IsSyncSource("whatsapp") || store.ValidRequester("A B") {
		t.Fatal("helpers disagree with the CHECKs")
	}
}

func TestSyncRequestCoalesceClaimFinish(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()

	id1, co, err := st.CreateSyncRequest(ctx, "icloud_mail", "client-a")
	if err != nil || co {
		t.Fatalf("first: %d %v %v", id1, co, err)
	}
	id2, co, err := st.CreateSyncRequest(ctx, "icloud_mail", "client-b")
	if err != nil || !co || id2 != id1 {
		t.Fatalf("second should coalesce onto %d: %d %v %v", id1, id2, co, err)
	}
	other, co, err := st.CreateSyncRequest(ctx, "icloud_calendar", "client-b")
	if err != nil || co || other == id1 {
		t.Fatalf("other source: %d %v %v", other, co, err)
	}

	req, ok, err := st.ClaimSyncRequest(ctx)
	if err != nil || !ok || req.ID != id1 || req.Status != "running" || req.StartedAt == nil {
		t.Fatalf("claim: %+v %v %v", req, ok, err)
	}
	// Still open while running: a new request coalesces onto the running row.
	id3, co, err := st.CreateSyncRequest(ctx, "icloud_mail", "client-c")
	if err != nil || !co || id3 != id1 {
		t.Fatalf("running coalesce: %d %v %v", id3, co, err)
	}
	if err := st.FinishSyncRequest(ctx, id1, "done", "ok", 4); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSyncRequest(ctx, id1)
	if err != nil || got.Status != "done" || got.ResultCode != "ok" || got.ItemsNew != 4 || got.FinishedAt == nil {
		t.Fatalf("get: %+v %v", got, err)
	}
	// A finished row is not rewritten.
	if err := st.FinishSyncRequest(ctx, id1, "failed", "source_error", 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetSyncRequest(ctx, id1); got.Status != "done" {
		t.Fatalf("finish rewrote a finished row: %+v", got)
	}
	// Now that none is open, a new request is a new row.
	id4, co, err := st.CreateSyncRequest(ctx, "icloud_mail", "client-c")
	if err != nil || co || id4 == id1 {
		t.Fatalf("after finish: %d %v %v", id4, co, err)
	}
	if err := st.FinishSyncRequest(ctx, id1, "paused", "ok", 0); err == nil {
		t.Fatal("bad status accepted")
	}
}

func TestSyncRequestClaimSkipsLocked(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if _, _, err := st.CreateSyncRequest(ctx, "icloud_mail", "c"); err != nil {
		t.Fatal(err)
	}
	// Hold the only pending row locked in another transaction.
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM sync_requests WHERE status='pending' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, ok, err := st.ClaimSyncRequest(cctx)
	if err != nil || ok {
		t.Fatalf("claim must skip the locked row without waiting: ok=%v err=%v", ok, err)
	}
}

func TestSyncRequestRateLimits(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	srcs := store.SyncSources
	// Ten finished rows for one requester inside ten minutes.
	for i := 0; i < 10; i++ {
		id, _, err := st.CreateSyncRequest(ctx, srcs[i%3], "client-a")
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		if _, err := st.Pool.Exec(ctx, `UPDATE sync_requests SET status='done', result_code='ok', items_new=0 WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.CreateSyncRequest(ctx, "icloud_mail", "client-a"); !errors.Is(err, store.ErrRateLimited) {
		t.Fatalf("11th request: %v", err)
	}
	// Another requester is unaffected.
	if _, _, err := st.CreateSyncRequest(ctx, "icloud_mail", "client-b"); err != nil {
		t.Fatalf("other requester: %v", err)
	}
	// Rows older than ten minutes stop counting.
	if _, err := st.Pool.Exec(ctx, `UPDATE sync_requests SET requested_at = now() - interval '11 minutes', status='done', result_code='ok', items_new=0`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateSyncRequest(ctx, "icloud_mail", "client-a"); err != nil {
		t.Fatalf("after window: %v", err)
	}

	// Table-wide: 60 rows an hour from distinct requesters.
	if _, err := st.Pool.Exec(ctx, `TRUNCATE sync_requests`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		if _, err := st.Pool.Exec(ctx, `INSERT INTO sync_requests (source, requester, status, result_code, items_new) VALUES ('icloud_mail', $1, 'done', 'ok', 0)`, fmt.Sprintf("c%d", i)); err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
	}
	if _, _, err := st.CreateSyncRequest(ctx, "icloud_mail", "fresh"); !errors.Is(err, store.ErrRateLimited) {
		t.Fatalf("61st in an hour: %v", err)
	}
}

func TestSyncRequestReaper(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	stuck, _, _ := st.CreateSyncRequest(ctx, "icloud_mail", "c")
	fresh, _, _ := st.CreateSyncRequest(ctx, "icloud_calendar", "c")
	pending, _, _ := st.CreateSyncRequest(ctx, "icloud_contacts", "c")
	if _, err := st.Pool.Exec(ctx, `UPDATE sync_requests SET status='running', started_at=now() - interval '20 minutes' WHERE id=$1`, stuck); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE sync_requests SET status='running', started_at=now() WHERE id=$1`, fresh); err != nil {
		t.Fatal(err)
	}
	n, err := st.ReapStuckSyncRequests(ctx, 10*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("reaped %d %v", n, err)
	}
	for id, want := range map[int64]string{stuck: "failed", fresh: "running", pending: "pending"} {
		if got, _ := st.GetSyncRequest(ctx, id); got.Status != want {
			t.Fatalf("id %d status %s want %s", id, got.Status, want)
		}
	}
}

// VL-01: notes and reconcile are valid sources; the legacy slice stays iCloud only.
func TestVL01SyncSources(t *testing.T) {
	for _, s := range []string{"notes", "reconcile", "icloud_mail", "icloud_calendar", "icloud_contacts"} {
		if !store.IsSyncSource(s) {
			t.Errorf("IsSyncSource(%q) = false", s)
		}
	}
	for _, s := range []string{"whatsapp", "", "plaud"} {
		if store.IsSyncSource(s) {
			t.Errorf("IsSyncSource(%q) = true", s)
		}
	}
	if len(store.SyncSources) != 3 {
		t.Fatalf("SyncSources = %v, want the three iCloud sources", store.SyncSources)
	}
	st := testutil.Store(t)
	for _, s := range []string{"notes", "reconcile"} {
		if _, _, err := st.CreateSyncRequest(context.Background(), s, "client-x"); err != nil {
			t.Errorf("insert %s: %v", s, err)
		}
	}
}
