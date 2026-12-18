package notes

// BUI-23 / Security Reviewer SA-RPT-110 section 5: AC-A (a cap hit or disable latches
// fail-closed for the rest of the cycle) and AC-C (the audit is model-aware).

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// capCalls returns a run cap (GBP) that allows exactly n reservations of usd.
func capCalls(n int, usd float64) float64 {
	return (float64(n) + 0.5) * usd / store.GBPToUSD
}

// beforeAudit is a clock before 03:30 Europe/London so Cycle does not run
// the daily audit in the AC-A tests. It ticks on every read so each cycle
// gets its own run id.
func beforeAudit() func() time.Time {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		loc = time.UTC
	}
	n := time.Now().In(loc)
	at := time.Date(n.Year(), n.Month(), n.Day(), 2, 0, 0, 0, loc)
	return func() time.Time {
		at = at.Add(time.Millisecond)
		return at
	}
}

func countMsg(t *testing.T, logs *testutil.LogCapture, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range logs.Lines(t) {
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// assertOneCappedLine checks exactly one notes_embed_capped line carrying only
// the cap name and the pending count.
func assertOneCappedLine(t *testing.T, logs *testutil.LogCapture, wantCap string, wantPending int, forbidden ...string) {
	t.Helper()
	lines := countMsg(t, logs, "notes_embed_capped")
	if len(lines) != 1 {
		t.Fatalf("notes_embed_capped lines = %d, want 1\n%s", len(lines), logs.String())
	}
	l := lines[0]
	for k := range l {
		switch k {
		case "time", "level", "msg", "cap", "pending_chunks":
		default:
			t.Fatalf("notes_embed_capped carries extra key %q: %v", k, l)
		}
	}
	if l["cap"] != wantCap {
		t.Fatalf("cap = %v, want %s", l["cap"], wantCap)
	}
	if wantPending >= 0 {
		if p, _ := l["pending_chunks"].(float64); int(p) != wantPending {
			t.Fatalf("pending_chunks = %v, want %d", l["pending_chunks"], wantPending)
		}
	}
	for _, f := range forbidden {
		if f != "" && strings.Contains(logs.String(), f) {
			t.Fatalf("logs contain forbidden text %q", f)
		}
	}
}

func nullCounts(t *testing.T, st *store.Store) (withVec, without int) {
	t.Helper()
	ctx := context.Background()
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NOT NULL`).Scan(&withVec); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NULL`).Scan(&without); err != nil {
		t.Fatal(err)
	}
	return withVec, without
}

func TestBackfillStopsAfterFirstCapHit(t *testing.T) {
	admin, st := notesRole(t)
	ctx := context.Background()
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "backfill seed text"))
	_, c := fix.server(t)

	const usd = 0.001
	lim := store.DefaultLedgerLimits()
	lim.RunEmbedGBP = capCalls(3, usd)
	lg := &store.Ledger{Store: st, Limits: lim}
	costing := &CostingEmbedder{Mode: "success", Inner: embed.Hash{}}
	wrapped := &LedgerEmbedder{Inner: costing, Ledger: lg, Caller: "notes-sync", Model: "test", Purpose: store.PurposeEmbedDoc, ReserveUSD: usd}
	idx := newIndexer(t, st, c, wrapped)
	idx.Now = beforeAudit()

	// Cycle 1, disabled: the file's chunks land with embedding NULL.
	t.Setenv("NOTES_EMBEDDING_DISABLED", "true")
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOTES_EMBEDDING_DISABLED", "")
	// Top up to 500 NULL chunks on the same present blob.
	var n0 int
	if err := admin.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks`).Scan(&n0); err != nil || n0 == 0 {
		t.Fatalf("seed chunks = %d, %v", n0, err)
	}
	if _, err := admin.Pool.Exec(ctx, `
		INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est)
		SELECT c.blob_sha, 1000 + g, c.embed_model, '', 'filler chunk ' || g, md5('filler' || g), 3
		FROM (SELECT blob_sha, embed_model FROM note_chunks LIMIT 1) c, generate_series(1, $1::int) g`, 500-n0); err != nil {
		t.Fatal(err)
	}
	if _, without := nullCounts(t, st); without != 500 {
		t.Fatalf("NULL chunks before = %d, want 500", without)
	}

	logs := testutil.CaptureLogs(t)
	attempts0, invoked0 := wrapped.ReserveAttempts, costing.Invoked
	if err := idx.Cycle(ctx); err != nil {
		t.Fatalf("cycle must not fail on a cap hit: %v", err)
	}
	if got := wrapped.ReserveAttempts - attempts0; got > 4 {
		t.Fatalf("reserve attempts after the cap = %d, want <= 4", got)
	}
	if got := costing.Invoked - invoked0; got != 3 {
		t.Fatalf("inner embedder calls = %d, want 3 (none after the cap)", got)
	}
	if !wrapped.CapHit() || wrapped.CapName() != store.CapRunEmbed {
		t.Fatalf("latch = %v %q", wrapped.CapHit(), wrapped.CapName())
	}
	if n := len(countMsg(t, logs, "llm_cap_hit")); n != 1 {
		t.Fatalf("llm_cap_hit lines = %d, want 1", n)
	}
	if n := len(countMsg(t, logs, "notes_backfill_failed")); n != 0 {
		t.Fatal("backfill must return nil on a cap hit")
	}
	withVec, without := nullCounts(t, st)
	if withVec != 3 || without != 497 {
		t.Fatalf("with=%d without=%d, want 3/497 (rows stay NULL, no zero vector)", withVec, without)
	}
	assertOneCappedLine(t, logs, store.CapRunEmbed, 497, "filler chunk", "backfill seed text", "a.md", "fixture-token")
	var rows int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM llm_spend`).Scan(&rows)
	if rows != 3 {
		t.Fatalf("llm_spend rows = %d, want 3 (every call has a reservation)", rows)
	}
}

// capFixture is n files with one chunk each and a run cap of `calls`.
func capFixture(t *testing.T, files, calls int) (*store.Store, *Indexer, *LedgerEmbedder, *CostingEmbedder, *store.Ledger) {
	t.Helper()
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	for i := 0; i < files; i++ {
		fix.set(fmt.Sprintf("f%d.md", i), md(fmt.Sprintf("F%d", i), fmt.Sprintf("index file body %d", i)))
	}
	_, c := fix.server(t)
	const usd = 0.001
	lim := store.DefaultLedgerLimits()
	lim.RunEmbedGBP = capCalls(calls, usd)
	lg := &store.Ledger{Store: st, Limits: lim}
	costing := &CostingEmbedder{Mode: "success", Inner: embed.Hash{}}
	wrapped := &LedgerEmbedder{Inner: costing, Ledger: lg, Caller: "notes-sync", Model: "test", Purpose: store.PurposeEmbedDoc, ReserveUSD: usd}
	idx := newIndexer(t, st, c, wrapped)
	idx.Now = beforeAudit()
	return st, idx, wrapped, costing, lg
}

func TestIndexFileStopsReservingAfterCapHit(t *testing.T) {
	st, idx, wrapped, costing, _ := capFixture(t, 6, 2)
	ctx := context.Background()
	logs := testutil.CaptureLogs(t)
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if wrapped.ReserveAttempts != 3 || costing.Invoked != 2 {
		t.Fatalf("reserve attempts=%d inner=%d, want 3/2", wrapped.ReserveAttempts, costing.Invoked)
	}
	var files, pending int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE present`).Scan(&files)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM notes_pending`).Scan(&pending)
	if files != 6 || pending != 0 {
		t.Fatalf("files=%d pending=%d: the file must not be failed or dropped", files, pending)
	}
	withVec, without := nullCounts(t, st)
	if withVec != 2 || without == 0 {
		t.Fatalf("with=%d without=%d", withVec, without)
	}
	assertOneCappedLine(t, logs, store.CapRunEmbed, without, "index file body", "fixture-token")
}

func TestCapResetsNextCycle(t *testing.T) {
	st, idx, wrapped, costing, lg := capFixture(t, 6, 2)
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if !wrapped.CapHit() {
		t.Fatal("first cycle should latch")
	}
	_, before := nullCounts(t, st)
	// Same caps: a new run id has run headroom again. A sticky latch would
	// embed nothing here.
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if costing.Invoked != 4 {
		t.Fatalf("inner calls after second cycle = %d, want 4", costing.Invoked)
	}
	_, mid := nullCounts(t, st)
	if mid != before-2 {
		t.Fatalf("NULL chunks %d -> %d, want two drained", before, mid)
	}
	// Headroom: everything drains and the latch stays clear.
	lg.Limits = store.DefaultLedgerLimits()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if wrapped.CapHit() {
		t.Fatal("latch survived into a cycle with headroom")
	}
	if _, after := nullCounts(t, st); after != 0 {
		t.Fatalf("NULL chunks after headroom = %d", after)
	}
}

func TestDisabledStopsReservingInCycle(t *testing.T) {
	run := func(name, env string, secret func(context.Context) ([]byte, error)) {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOTES_EMBEDDING_DISABLED", env)
			st, idx, wrapped, costing, _ := capFixture(t, 4, 100)
			idx.ReadDisableSecret = secret
			ctx := context.Background()
			logs := testutil.CaptureLogs(t)
			if err := idx.Cycle(ctx); err != nil {
				t.Fatal(err)
			}
			if wrapped.ReserveAttempts != 0 || costing.Invoked != 0 {
				t.Fatalf("reserve attempts=%d inner=%d, want 0/0", wrapped.ReserveAttempts, costing.Invoked)
			}
			var spend int
			_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM llm_spend`).Scan(&spend)
			withVec, without := nullCounts(t, st)
			if spend != 0 || withVec != 0 || without == 0 {
				t.Fatalf("spend=%d with=%d without=%d", spend, withVec, without)
			}
			assertOneCappedLine(t, logs, "disabled", without, "index file body", "fixture-token")
		})
	}
	run("env", "true", nil)
	run("secret", "", func(context.Context) ([]byte, error) { return []byte("true"), nil })
}

func TestLedgerLatchBlocksReserveAfterCapHit(t *testing.T) {
	_, st := notesRole(t)
	ctx := context.Background()
	const usd = 0.001
	lim := store.DefaultLedgerLimits()
	lim.RunEmbedGBP = capCalls(0, usd)
	lg := &store.Ledger{Store: st, Limits: lim}
	costing := &CostingEmbedder{Mode: "success", Inner: embed.Hash{}}
	w := &LedgerEmbedder{Inner: costing, Ledger: lg, Caller: "notes-sync", Model: "test", RunID: "latch", Purpose: store.PurposeEmbedDoc, ReserveUSD: usd}
	out, err := w.Embed(ctx, []string{"one"})
	if err != nil || out[0] != nil {
		t.Fatalf("cap hit: out=%v err=%v", out, err)
	}
	if !w.CapHit() || w.CapName() != store.CapRunEmbed || w.ReserveAttempts != 1 {
		t.Fatalf("latch=%v name=%q attempts=%d", w.CapHit(), w.CapName(), w.ReserveAttempts)
	}
	// A caller that forgets to stop: headroom is back, but the latch holds.
	lg.Limits = store.DefaultLedgerLimits()
	out, err = w.Embed(ctx, []string{"two", "three", "four"})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range out {
		if v != nil {
			t.Fatalf("slot %d embedded while latched", i)
		}
	}
	if w.ReserveAttempts != 1 || costing.Invoked != 0 {
		t.Fatalf("latched embedder reserved=%d invoked=%d", w.ReserveAttempts, costing.Invoked)
	}
	var spend int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM llm_spend`).Scan(&spend)
	if spend != 0 {
		t.Fatalf("llm_spend rows = %d", spend)
	}
	// A per-request copy never inherits the latch.
	if w.ForCaller("x").CapHit() {
		t.Fatal("ForCaller copied the latch")
	}
	// Only the cycle reset clears it.
	w.ResetCap()
	out, err = w.Embed(ctx, []string{"five"})
	if err != nil || out[0] == nil || w.ReserveAttempts != 2 || costing.Invoked != 1 {
		t.Fatalf("after reset: err=%v attempts=%d invoked=%d", err, w.ReserveAttempts, costing.Invoked)
	}
	// Disabled latches without reserving.
	w.ResetCap()
	w.Disabled = true
	if _, err := w.Embed(ctx, []string{"six"}); err != nil {
		t.Fatal(err)
	}
	if !w.CapHit() || w.CapName() != "disabled" || w.ReserveAttempts != 2 {
		t.Fatalf("disabled latch=%v name=%q attempts=%d", w.CapHit(), w.CapName(), w.ReserveAttempts)
	}
	// Non-ledger embedders never latch.
	idx := &Indexer{Embed: embed.Hash{}}
	if idx.embedCapped() {
		t.Fatal("hash embedder latched")
	}
}

// --- AC-C ---

type blobCounter struct {
	inner http.RoundTripper
	n     atomic.Int64
}

func (b *blobCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.Contains(r.URL.Path, "/git/blobs/") {
		b.n.Add(1)
	}
	return b.inner.RoundTrip(r)
}

const auditVertexModel = "vertex:gemini-embedding-001@768"

// auditFixture indexes one note under hash, then (optionally) under the
// "vertex" model key on the same blob, as live after the Vertex switch. Hash
// is the stand-in vector source in both cases.
func auditFixture(t *testing.T, withVertex bool) (*store.Store, *store.Store, *Indexer, *blobCounter, []TreeEntry) {
	t.Helper()
	admin, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "first paragraph of the audit note\n\n## Part two\n\nsecond paragraph"))
	_, c := fix.server(t)
	// Count blob reads from the first request on (the client caches its
	// http.Client on first use).
	bc := &blobCounter{inner: c.HTTP.Transport}
	c.HTTP = &http.Client{Transport: bc}
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if withVertex {
		idx.EmbedModel = auditVertexModel
		if err := idx.Cycle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := c.Tree(ctx, idx.Owner, idx.Repo, fix.Head)
	if err != nil {
		t.Fatal(err)
	}
	bc.n.Store(0)
	return admin, st, idx, bc, tree
}

func indexedAt(t *testing.T, st *store.Store) time.Time {
	t.Helper()
	var at time.Time
	if err := st.Pool.QueryRow(context.Background(), `SELECT indexed_at FROM note_files WHERE path = 'a.md'`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestAuditBlobWithTwoModelsIsNotStale(t *testing.T) {
	_, st, idx, bc, tree := auditFixture(t, true)
	ctx := context.Background()
	var hashN, vertexN int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE embed_model=$1), count(*) FILTER (WHERE embed_model=$2) FROM note_chunks`,
		store.HashEmbedModel, auditVertexModel).Scan(&hashN, &vertexN)
	if hashN == 0 || hashN != vertexN {
		t.Fatalf("fixture: hash=%d vertex=%d", hashN, vertexN)
	}
	// The store filters by exactly one model, in ordinal order.
	for _, m := range []string{store.HashEmbedModel, auditVertexModel} {
		shas, blob, err := st.FileChunkContentSHAs(ctx, "a.md", m)
		if err != nil || blob == "" || len(shas) != hashN {
			t.Fatalf("model %s: %d shas, blob %q, %v", m, len(shas), blob, err)
		}
	}
	if shas, _, err := st.FileChunkContentSHAs(ctx, "a.md", "vertex"); err != nil || len(shas) != 0 {
		t.Fatalf("a model prefix must not match: %d %v", len(shas), err)
	}
	before := indexedAt(t, st)
	row, err := idx.Audit(ctx, "headsha", tree)
	if err != nil {
		t.Fatal(err)
	}
	if row.Stale != 0 || row.Repaired != 0 || row.Missing != 0 {
		t.Fatalf("audit row %+v, want stale=0", row)
	}
	// One read is the audit's own content comparison; indexFile would add a
	// second fetch.
	if n := bc.n.Load(); n != 1 {
		t.Fatalf("blob fetches = %d, want 1 (no re-index fetch)", n)
	}
	if after := indexedAt(t, st); !after.Equal(before) {
		t.Fatalf("indexed_at moved %v -> %v", before, after)
	}
}

func TestAuditDetectsRealContentDrift(t *testing.T) {
	admin, _, idx, bc, tree := auditFixture(t, true)
	ctx := context.Background()
	if _, err := admin.Pool.Exec(ctx, `UPDATE note_chunks SET content_sha = md5('drift') WHERE embed_model = $1 AND ordinal = 0`, auditVertexModel); err != nil {
		t.Fatal(err)
	}
	row, err := idx.Audit(ctx, "headsha", tree)
	if err != nil {
		t.Fatal(err)
	}
	if row.Stale != 1 || row.Repaired != 1 {
		t.Fatalf("audit row %+v, want stale=1 repaired=1", row)
	}
	if n := bc.n.Load(); n != 2 {
		t.Fatalf("blob fetches = %d, want 2 (audit read + indexFile)", n)
	}
}

func TestAuditModelChangeIsStale(t *testing.T) {
	_, st, idx, bc, tree := auditFixture(t, false)
	ctx := context.Background()
	// Only hash chunks exist; the indexer now runs the vertex model.
	idx.EmbedModel = auditVertexModel
	if shas, _, err := st.FileChunkContentSHAs(ctx, "a.md", auditVertexModel); err != nil || len(shas) != 0 {
		t.Fatalf("current-model shas = %d, %v", len(shas), err)
	}
	if contentSHAMatch(nil, []Chunk{{ContentSHA: "x"}}) {
		t.Fatal("no current-model chunks must not match a file with content")
	}
	row, err := idx.Audit(ctx, "headsha", tree)
	if err != nil {
		t.Fatal(err)
	}
	if row.Stale != 1 || row.Repaired != 1 {
		t.Fatalf("audit row %+v, want stale=1 repaired=1", row)
	}
	if n := bc.n.Load(); n != 2 {
		t.Fatalf("blob fetches = %d, want 2", n)
	}
	var vertexN, vertexVec int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*), count(embedding) FROM note_chunks WHERE embed_model = $1`, auditVertexModel).Scan(&vertexN, &vertexVec)
	if vertexN == 0 || vertexVec != vertexN {
		t.Fatalf("indexFile must embed under the current model: chunks=%d vectors=%d", vertexN, vertexVec)
	}
	// The next audit is clean.
	row, err = idx.Audit(ctx, "headsha", tree)
	if err != nil {
		t.Fatal(err)
	}
	if row.Stale != 0 {
		t.Fatalf("second audit stale=%d", row.Stale)
	}
}
