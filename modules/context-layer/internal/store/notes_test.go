package store_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/migrations"
)

func baseURL() string {
	if b := os.Getenv("TEST_DATABASE_URL"); b != "" {
		return b
	}
	return "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
}

var notesTables = []string{"note_files", "note_chunks", "notes_checkpoint", "notes_pending", "notes_audit",
	"llm_spend", "reconcile_runs", "reconcile_proposals", "reconcile_pair_decisions"}

func seedNote(t *testing.T, st *store.Store, path, blob string, chunks int) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Pool.Exec(ctx, `INSERT INTO note_files (path, blob_sha, commit_sha) VALUES ($1, $2, 'c1')`, path, blob); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	for i := 0; i < chunks; i++ {
		if _, err := st.Pool.Exec(ctx, `INSERT INTO note_chunks (blob_sha, ordinal, embed_model, content, content_sha, tokens_est)
			VALUES ($1, $2, 'm', 'x', 'h', 1) ON CONFLICT DO NOTHING`, blob, i); err != nil {
			t.Fatalf("seed chunk: %v", err)
		}
	}
}

func count(t *testing.T, st *store.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// FF-VL-19 (schema part): sensitivity is nullable and has no default.
func TestFFVL19_SensitivityNullableNoDefault(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	var nullable string
	var def *string
	if err := st.Pool.QueryRow(ctx, `SELECT is_nullable, column_default FROM information_schema.columns
		WHERE table_name = 'note_files' AND column_name = 'sensitivity'`).Scan(&nullable, &def); err != nil {
		t.Fatal(err)
	}
	if nullable != "YES" || def != nil {
		t.Fatalf("sensitivity nullable=%s default=%v", nullable, def)
	}
	if n := count(t, st, `SELECT count(*) FROM pg_attrdef d JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
		WHERE d.adrelid = 'note_files'::regclass AND a.attname = 'sensitivity'`); n != 0 {
		t.Fatalf("pg_attrdef has a default for sensitivity")
	}
	seedNote(t, st, "a.md", "b1", 0)
	if n := count(t, st, `SELECT count(*) FROM note_files WHERE path = 'a.md' AND sensitivity IS NULL`); n != 1 {
		t.Fatal("insert without sensitivity did not store NULL")
	}
}

func TestVL01NotesRolePrivileges(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	notes := openRole(t, baseURL(), "context_notes", "context_notes")
	mcpRole := openRole(t, baseURL(), "context_mcp", "context_mcp")
	ret := openRole(t, baseURL(), "context_retention", "context_retention")

	// notes can write every table.
	run := ""
	if err := notes.Pool.QueryRow(ctx, `INSERT INTO reconcile_runs DEFAULT VALUES RETURNING id::text`).Scan(&run); err != nil {
		t.Fatalf("notes insert run: %v", err)
	}
	if _, err := notes.Pool.Exec(ctx, `INSERT INTO reconcile_proposals (run_id, op, old_note_id, old_blob, new_note_id, new_blob, relation, confidence, evidence)
		VALUES ($1::uuid, 'LINK', 'o', 'ob', 'n', 'nb', 'r', 0.9, '{}')`, run); err != nil {
		t.Fatalf("notes insert proposal: %v", err)
	}
	if _, err := notes.Pool.Exec(ctx, `INSERT INTO note_files (path, blob_sha, commit_sha) VALUES ('p.md', 'bb', 'c')`); err != nil {
		t.Fatalf("notes insert file: %v", err)
	}
	if _, err := notes.Pool.Exec(ctx, `INSERT INTO note_chunks (blob_sha, ordinal, embed_model, content, content_sha, tokens_est) VALUES ('bb', 0, 'm', 'x', 'h', 1)`); err != nil {
		t.Fatalf("notes insert chunk: %v", err)
	}

	// DELETE only on note_chunks; DDL and role creation denied.
	for _, tbl := range notesTables {
		_, err := notes.Pool.Exec(ctx, `DELETE FROM `+tbl)
		if tbl == "note_chunks" {
			if err != nil {
				t.Errorf("notes delete note_chunks: %v", err)
			}
			continue
		}
		if !isDenied(err) {
			t.Errorf("notes DELETE on %s: %v", tbl, err)
		}
	}
	for _, q := range []string{`CREATE TABLE notes_should_fail (id int)`, `CREATE ROLE notes_should_not_exist`, `CREATE DATABASE notes_should_not_exist`} {
		if _, err := notes.Pool.Exec(ctx, q); !isDenied(err) {
			t.Errorf("notes %q: %v", q, err)
		}
	}
	if _, err := notes.Pool.Exec(ctx, `SELECT 1 FROM raw_items`); !isDenied(err) {
		t.Errorf("notes read raw_items: %v", err)
	}

	// mcp: reads, proposal column-limited update, no confidence.
	if _, err := mcpRole.Pool.Exec(ctx, `SELECT 1 FROM note_files, note_chunks, reconcile_proposals`); err != nil {
		t.Errorf("mcp select: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `UPDATE reconcile_proposals SET status = 'rejected', decided_by = 'x', decided_at = now(), pr_url = 'u'`); err != nil {
		t.Errorf("mcp update decision columns: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `UPDATE reconcile_proposals SET confidence = 1`); !isDenied(err) {
		t.Errorf("mcp update confidence: %v", err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `INSERT INTO note_files (path, blob_sha, commit_sha) VALUES ('m.md', 'b', 'c')`); !isDenied(err) {
		t.Errorf("mcp insert note_files: %v", err)
	}
	// mcp may record embed_query only.
	if _, err := mcpRole.Pool.Exec(ctx, `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state) VALUES ('embed_query', 'c', 'm', 0.001, 'reserved')`); err != nil {
		t.Errorf("mcp embed_query: %v", err)
	}
	for _, p := range []string{"embed_doc", "judge"} {
		if _, err := mcpRole.Pool.Exec(ctx, `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state) VALUES ($1, 'c', 'm', 0.001, 'reserved')`, p); err == nil {
			t.Errorf("mcp inserted llm_spend purpose %s", p)
		}
	}
	if _, err := admin.Pool.Exec(ctx, `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state) VALUES ('judge', 'c', 'm', 0.001, 'reserved')`); err != nil {
		t.Fatal(err)
	}
	if _, err := mcpRole.Pool.Exec(ctx, `UPDATE llm_spend SET actual_usd = 0 WHERE purpose = 'judge'`); err == nil {
		t.Error("mcp updated a judge row")
	}
	if _, err := mcpRole.Pool.Exec(ctx, `UPDATE llm_spend SET purpose = 'judge' WHERE purpose = 'embed_query'`); err == nil {
		t.Error("mcp changed purpose away from embed_query")
	}
	for _, tbl := range notesTables {
		if _, err := mcpRole.Pool.Exec(ctx, `DELETE FROM `+tbl); !isDenied(err) {
			t.Errorf("mcp DELETE on %s: %v", tbl, err)
		}
	}

	// retention: a present blob is protected, an orphan is deletable.
	if _, err := ret.Pool.Exec(ctx, `DELETE FROM note_chunks WHERE blob_sha = 'bb'`); err != nil {
		// The notes DELETE loop above already removed the 'bb' chunk: nothing to refuse.
		t.Fatalf("retention delete: %v", err)
	}
	if _, err := admin.Pool.Exec(ctx, `INSERT INTO note_chunks (blob_sha, ordinal, embed_model, content, content_sha, tokens_est) VALUES ('bb', 0, 'm', 'x', 'h', 1), ('orphan', 0, 'm', 'x', 'h', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ret.Pool.Exec(ctx, `DELETE FROM note_chunks WHERE blob_sha = 'bb'`); err == nil {
		t.Error("retention deleted a chunk referenced by a present note_files row")
	}
	if _, err := ret.Pool.Exec(ctx, `DELETE FROM note_chunks WHERE blob_sha = 'orphan'`); err != nil {
		t.Errorf("retention delete orphan: %v", err)
	}
	if _, err := admin.Pool.Exec(ctx, `UPDATE note_files SET present = false WHERE path = 'p.md'`); err != nil {
		t.Fatal(err)
	}
	if _, err := ret.Pool.Exec(ctx, `DELETE FROM note_chunks WHERE blob_sha = 'bb'`); err != nil {
		t.Errorf("retention delete after file left the tree: %v", err)
	}
	if _, err := ret.Pool.Exec(ctx, `DELETE FROM note_files`); !isDenied(err) {
		t.Errorf("retention DELETE note_files: %v", err)
	}
	if _, err := ret.Pool.Exec(ctx, `SELECT path FROM note_files`); !isDenied(err) {
		t.Errorf("retention read of non-granted note_files columns: %v", err)
	}
}

func TestVL01NoWidenedGrants(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	for _, role := range []string{"context_writer", "context_processor"} {
		for _, tbl := range notesTables {
			for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE"} {
				var ok bool
				if err := st.Pool.QueryRow(ctx, `SELECT has_table_privilege($1, $2, $3)`, role, tbl, priv).Scan(&ok); err != nil {
					t.Fatal(err)
				}
				if ok {
					t.Errorf("%s has %s on %s", role, priv, tbl)
				}
			}
		}
	}
	for _, role := range []string{"context_notes", "context_mcp", "context_retention"} {
		for _, tbl := range notesTables {
			var ok bool
			_ = st.Pool.QueryRow(ctx, `SELECT has_table_privilege($1, $2, 'DELETE')`, role, tbl).Scan(&ok)
			want := (role == "context_notes" || role == "context_retention") && tbl == "note_chunks"
			if ok != want {
				t.Errorf("%s DELETE on %s = %v, want %v", role, tbl, ok, want)
			}
		}
	}
	var ok bool
	if err := st.Pool.QueryRow(ctx, `SELECT has_column_privilege('context_mcp', 'reconcile_proposals', 'confidence', 'UPDATE')`).Scan(&ok); err != nil || ok {
		t.Errorf("mcp UPDATE confidence = %v %v", ok, err)
	}
	// Existing grants unchanged: mcp still only INSERTs (source, requester) on sync_requests.
	for _, col := range []string{"status", "result_code", "items_new"} {
		if err := st.Pool.QueryRow(ctx, `SELECT has_column_privilege('context_mcp', 'sync_requests', $1, 'INSERT')`, col).Scan(&ok); err != nil || ok {
			t.Errorf("mcp INSERT on sync_requests.%s = %v %v", col, ok, err)
		}
	}
	if err := st.Pool.QueryRow(ctx, `SELECT has_table_privilege('context_notes', 'documents', 'SELECT') OR has_table_privilege('context_notes', 'sync_requests', 'SELECT')`).Scan(&ok); err != nil || ok {
		t.Errorf("notes can read the corpus or sync_requests: %v %v", ok, err)
	}
}

// FF-VL-17: chunks leave in the same transaction as the file.
func TestFFVL17_ExcludePurgesChunksInOneTransaction(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	notes := openRole(t, baseURL(), "context_notes", "context_notes")

	seedNote(t, admin, "a.md", "blobA", 3)
	n, err := notes.ExcludeOrRemoveNote(ctx, "a.md")
	if err != nil || n != 3 {
		t.Fatalf("exclude: n=%d err=%v", n, err)
	}
	if count(t, admin, `SELECT count(*) FROM note_files WHERE path='a.md' AND NOT present`) != 1 ||
		count(t, admin, `SELECT count(*) FROM note_chunks WHERE blob_sha='blobA'`) != 0 {
		t.Fatal("happy path: file still present or chunks left")
	}
	if _, err := notes.Pool.Exec(ctx, `DELETE FROM note_files WHERE path='a.md'`); !isDenied(err) {
		t.Fatalf("notes DELETE on note_files: %v", err)
	}

	// Forced failure between the two steps rolls both back.
	seedNote(t, admin, "b.md", "blobB", 2)
	boom := errors.New("boom")
	if _, err := notes.ExcludeOrRemoveNoteWithFailure(ctx, "b.md", boom); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if count(t, admin, `SELECT count(*) FROM note_files WHERE path='b.md' AND present`) != 1 ||
		count(t, admin, `SELECT count(*) FROM note_chunks WHERE blob_sha='blobB'`) != 2 {
		t.Fatal("rollback left a half-applied purge")
	}

	// A shared blob stays while another present path uses it.
	seedNote(t, admin, "c1.md", "blobC", 2)
	if _, err := admin.Pool.Exec(ctx, `INSERT INTO note_files (path, blob_sha, commit_sha) VALUES ('c2.md', 'blobC', 'c1')`); err != nil {
		t.Fatal(err)
	}
	if n, err := notes.ExcludeOrRemoveNote(ctx, "c1.md"); err != nil || n != 0 {
		t.Fatalf("shared: n=%d err=%v", n, err)
	}
	if count(t, admin, `SELECT count(*) FROM note_chunks WHERE blob_sha='blobC'`) != 2 {
		t.Fatal("shared chunks were deleted")
	}
	if n, err := notes.ExcludeOrRemoveNote(ctx, "c2.md"); err != nil || n != 2 {
		t.Fatalf("last reference: n=%d err=%v", n, err)
	}
	if n, err := notes.ExcludeOrRemoveNote(ctx, "missing.md"); err != nil || n != 0 {
		t.Fatalf("unknown path: n=%d err=%v", n, err)
	}
}

func newLedger(t *testing.T, role string, lim store.LedgerLimits) (*store.Ledger, *store.Store) {
	t.Helper()
	admin := testutil.Store(t)
	st := openRole(t, baseURL(), role, role)
	return &store.Ledger{Store: st, Limits: lim}, admin
}

func TestFFVL08_CapHitRecordsAndInsertsNothing(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 0.10
	l, admin := newLedger(t, "context_notes", lim)
	ctx := context.Background()
	usd := 0.06 * store.GBPToUSD
	id1, err := l.Reserve(ctx, store.PurposeEmbedDoc, "notes-sync", "m", "run1", usd)
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.Reserve(ctx, store.PurposeEmbedDoc, "notes-sync", "m", "run1", usd)
	var ch *store.CapHitError
	if !errors.Is(err, store.ErrCapHit) || !errors.As(err, &ch) || ch.Cap != store.CapDay {
		t.Fatalf("second reserve: %v", err)
	}
	if n := count(t, admin, `SELECT count(*) FROM llm_spend`); n != 1 {
		t.Fatalf("rows = %d, want 1 (no reserved row on a hit)", n)
	}
	var status, lastErr string
	if err := admin.Pool.QueryRow(ctx, `SELECT status, last_error FROM source_health WHERE source='llm_spend'`).Scan(&status, &lastErr); err != nil {
		t.Fatalf("source_health: %v", err)
	}
	if status == "error" || !strings.HasPrefix(lastErr, "llm_cap_hit") {
		t.Fatalf("source_health status=%q last_error=%q", status, lastErr)
	}
	// Settling under the cap frees room.
	if err := l.Settle(ctx, id1, 0.01); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(ctx, store.PurposeEmbedDoc, "notes-sync", "m", "run1", usd); err != nil {
		t.Fatalf("reserve after settle: %v", err)
	}
	// A failed (released) reservation stops counting; a crashed one counts in full.
	if err := l.Settle(ctx, id1, 0.01); !errors.Is(err, store.ErrNotReserved) {
		t.Fatalf("double settle: %v", err)
	}
}

func TestFFVL08_RunCaps(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.RunJudgeCalls = 2
	lim.RunEmbedGBP = 0.05
	l, _ := newLedger(t, "context_notes", lim)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := l.Reserve(ctx, store.PurposeJudge, "reconcile", "m", "r1", 0.001); err != nil {
			t.Fatal(err)
		}
	}
	var ch *store.CapHitError
	if _, err := l.Reserve(ctx, store.PurposeJudge, "reconcile", "m", "r1", 0.001); !errors.As(err, &ch) || ch.Cap != store.CapRunJudge {
		t.Fatalf("judge run cap: %v", err)
	}
	if _, err := l.Reserve(ctx, store.PurposeJudge, "reconcile", "m", "r2", 0.001); err != nil {
		t.Fatalf("other run: %v", err)
	}
	if _, err := l.Reserve(ctx, store.PurposeEmbedDoc, "notes-sync", "m", "e1", 0.04*store.GBPToUSD); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(ctx, store.PurposeEmbedDoc, "notes-sync", "m", "e1", 0.04*store.GBPToUSD); !errors.As(err, &ch) || ch.Cap != store.CapRunEmbed {
		t.Fatalf("embed run cap: %v", err)
	}
}

func TestFFVL08_MonthCapsSoftAndHard(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.MonthSoftGBP = 0.01
	lim.MonthHardGBP = 0.05
	lim.DayGBP = 10
	l, _ := newLedger(t, "context_notes", lim)
	ctx := context.Background()
	// Over the soft cap still reserves.
	if _, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.03*store.GBPToUSD); err != nil {
		t.Fatalf("soft: %v", err)
	}
	var ch *store.CapHitError
	if _, err := l.Reserve(ctx, store.PurposeJudge, "n", "m", "", 0.03*store.GBPToUSD); !errors.As(err, &ch) || ch.Cap != store.CapMonthHard {
		t.Fatalf("hard: %v", err)
	}
}

func TestFFVL08_QueryEmbedPerCallerPerDay(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.QueryPerCallerDay = 2
	l, _ := newLedger(t, "context_mcp", lim)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := l.Reserve(ctx, store.PurposeEmbedQuery, "client-a", "m", "", 0.0001); err != nil {
			t.Fatal(err)
		}
	}
	var ch *store.CapHitError
	if _, err := l.Reserve(ctx, store.PurposeEmbedQuery, "client-a", "m", "", 0.0001); !errors.As(err, &ch) || ch.Cap != store.CapQueryDay {
		t.Fatalf("third: %v", err)
	}
	if _, err := l.Reserve(ctx, store.PurposeEmbedQuery, "client-b", "m", "", 0.0001); err != nil {
		t.Fatalf("other caller: %v", err)
	}
	// context_mcp cannot reserve embed_doc or judge: no id, no row.
	for _, p := range []string{store.PurposeEmbedDoc, store.PurposeJudge} {
		if id, err := l.Reserve(ctx, p, "client-a", "m", "", 0.0001); err == nil || id != 0 || errors.Is(err, store.ErrCapHit) {
			t.Errorf("mcp reserve %s: id=%d err=%v", p, id, err)
		}
	}
}

func TestFFVL08_FailsClosedWhenLedgerUnreachable(t *testing.T) {
	l, admin := newLedger(t, "context_notes", store.DefaultLedgerLimits())
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if id, err := l.Reserve(cctx, store.PurposeEmbedDoc, "n", "m", "r", 0.001); err == nil || id != 0 || errors.Is(err, store.ErrCapHit) {
		t.Fatalf("cancelled ctx: id=%d err=%v", id, err)
	}
	l.Store.Close()
	if id, err := l.Reserve(context.Background(), store.PurposeEmbedDoc, "n", "m", "r", 0.001); err == nil || id != 0 {
		t.Fatalf("closed pool: id=%d err=%v", id, err)
	}
	if n := count(t, admin, `SELECT count(*) FROM llm_spend`); n != 0 {
		t.Fatalf("rows = %d", n)
	}
}

func TestFFVL08_FailReleasesAndCrashCountsInFull(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 0.10
	l, _ := newLedger(t, "context_notes", lim)
	ctx := context.Background()
	usd := 0.08 * store.GBPToUSD
	id, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", usd)
	if err != nil {
		t.Fatal(err)
	}
	// Still reserved (a crash here): counts in full, so the next one is refused.
	if _, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", usd); !errors.Is(err, store.ErrCapHit) {
		t.Fatalf("reserved row did not count: %v", err)
	}
	if err := l.Fail(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", usd); err != nil {
		t.Fatalf("after Fail: %v", err)
	}
}

func TestVL01AssertLimitedRolesIncludesNotes(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	if err := migrations.AssertLimitedRoles(ctx, admin.Pool); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `ALTER ROLE context_notes CREATEROLE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Pool.Exec(context.Background(), `ALTER ROLE context_notes NOCREATEROLE`)
	})
	err := migrations.AssertLimitedRoles(ctx, admin.Pool)
	if err == nil || !strings.Contains(err.Error(), "context_notes") {
		t.Fatalf("want context_notes named, got %v", err)
	}
}

// Ruling 2: Fail must not zero a call that was already settled (the model
// was invoked). An unknown or in-flight reservation is left reserved and
// still counts in full via COALESCE(actual_usd, reserved_usd), which is
// covered by TestFFVL08_FailReleasesAndCrashCountsInFull.
func TestFFVL08_FailDoesNotZeroSettledReservation(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 10
	l, admin := newLedger(t, "context_notes", lim)
	ctx := context.Background()
	id, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.05)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Settle(ctx, id, 0.04); err != nil {
		t.Fatal(err)
	}
	if err := l.Fail(ctx, id); !errors.Is(err, store.ErrNotReserved) {
		t.Fatalf("Fail on settled: %v, want ErrNotReserved", err)
	}
	var actual float64
	var state string
	var counted float64
	if err := admin.Pool.QueryRow(ctx, `SELECT actual_usd, state, COALESCE(actual_usd, reserved_usd) FROM llm_spend WHERE id = $1`, id).Scan(&actual, &state, &counted); err != nil {
		t.Fatal(err)
	}
	if actual != 0.04 || state != "settled" || counted != 0.04 {
		t.Fatalf("settled row after Fail: actual_usd=%v state=%q counted=%v, want 0.04 settled", actual, state, counted)
	}
}
