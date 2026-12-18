package reconcile

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

const agentMsg = "bot: write note\n\nAgent: grokbot:primary\nAccount: example-org\n"

type fakeSource struct {
	blobs   map[string][]byte
	commits map[string][]notes.PathCommit
	blobErr bool
}

func (f *fakeSource) Blob(_ context.Context, sha string) ([]byte, error) {
	if f.blobErr {
		return nil, errors.New("down")
	}
	b, ok := f.blobs[sha]
	if !ok {
		return nil, errors.New("missing")
	}
	return b, nil
}

func (f *fakeSource) PathCommits(_ context.Context, p string) ([]notes.PathCommit, error) {
	c, ok := f.commits[p]
	if !ok {
		return nil, errors.New("no history")
	}
	return c, nil
}

// fakeJudge says SUPERSEDES with verbatim quotes forward and UNRELATED in
// reverse, and records every text it was sent.
type fakeJudge struct {
	mu    sync.Mutex
	calls int
	seen  []string
	err   error
	rel   string
	// headerQuotes quotes front-matter boilerplate instead of the body.
	headerQuotes bool
}

func (f *fakeJudge) Judge(_ context.Context, p Pair) (Verdict, Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.seen = append(f.seen, p.Old.Sent(), p.New.Sent())
	if f.err != nil {
		return Verdict{}, Usage{}, f.err
	}
	rel := f.rel
	if rel == "" {
		rel = RelSupersedes
	}
	if strings.Contains(p.Old.Body, "NEWER") { // reverse call
		return Verdict{Relation: RelUnrelated, Confidence: 0.9, OldQuote: firstWords(p.Old.Body), NewQuote: firstWords(p.New.Body)}, Usage{In: 1000, Out: 100}, nil
	}
	if f.headerQuotes {
		return Verdict{Relation: rel, Confidence: 0.99, OldQuote: "status: active", NewQuote: "type: knowledge", Reason: "replaced"}, Usage{In: 1000, Out: 100}, nil
	}
	return Verdict{Relation: rel, Confidence: 0.95, OldQuote: firstWords(p.Old.Body), NewQuote: firstWords(p.New.Body), Reason: "replaced"}, Usage{In: 1000, Out: 100}, nil
}

func firstWords(s string) string {
	if len(s) > 30 {
		return s[:30]
	}
	return s
}

type fixture struct {
	t   *testing.T
	st  *store.Store
	src *fakeSource
}

func newFixture(t *testing.T) *fixture {
	return &fixture{t: t, st: testutil.Store(t), src: &fakeSource{blobs: map[string][]byte{}, commits: map[string][]notes.PathCommit{}}}
}

// add seeds one note: the blob, its note_files row (dbSens is what the DB
// says; the blob front matter is what the judge path re-checks), chunk 0 and
// the path history.
func (f *fixture) add(path, id, sens, dbSens, extraFM, body string, updated time.Time, lastTouch time.Time, msgs ...string) {
	t := f.t
	ctx := context.Background()
	fm := fmt.Sprintf("---\nid: %s\ntype: knowledge\nstatus: active\n", id)
	if sens != "" {
		fm += "sensitivity: " + sens + "\n"
	}
	fm += "updated: " + updated.Format("2006-01-02") + "\nrelates_to: [topic-x]\n" + extraFM + "---\n"
	raw := []byte(fm + body + "\n")
	sha := GitBlobSHA(raw)
	f.src.blobs[sha] = raw
	if len(msgs) == 0 {
		msgs = []string{agentMsg}
	}
	var cs []notes.PathCommit
	for _, m := range msgs {
		cs = append(cs, notes.PathCommit{SHA: "c", Committed: lastTouch, Message: m})
	}
	f.src.commits[path] = cs
	vecs, err := embed.Hash{}.Embed(ctx, []string{body})
	if err != nil {
		t.Fatal(err)
	}
	var dbs any
	if dbSens != "" {
		dbs = dbSens
	}
	if _, err := f.st.Pool.Exec(ctx, `
		INSERT INTO note_files (path, blob_sha, commit_sha, note_id, note_type, status, sensitivity, title, front_matter, note_updated)
		VALUES ($1, $2, 'c1', $3, 'knowledge', 'active', $4, $3, $5, $6)`,
		path, sha, id, dbs, fmt.Sprintf(`{"relates_to":["topic-x"],"updated":"%s"}`, updated.Format("2006-01-02")), updated); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(ctx, `
		INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est, embedding)
		VALUES ($1, 0, $2, '', $3, $4, 8, $5) ON CONFLICT DO NOTHING`,
		sha, store.HashEmbedModel, body, fmt.Sprintf("%x", sha1.Sum([]byte(body))), pgvector.NewVector(vecs[0])); err != nil {
		t.Fatal(err)
	}
}

// pair seeds an eligible (old, new) pair with near-identical bodies.
func (f *fixture) pair(n int, sens string) {
	old := time.Now().Add(-90 * 24 * time.Hour)
	f.add(fmt.Sprintf("60-knowledge/old-%d.md", n), fmt.Sprintf("old-%d", n), sens, sens, "",
		fmt.Sprintf("Planning item %d alpha beta gamma delta epsilon zeta eta theta iota kappa", n), old, old)
	f.add(fmt.Sprintf("60-knowledge/new-%d.md", n), fmt.Sprintf("new-%d", n), sens, sens, "",
		fmt.Sprintf("NEWER item %d alpha beta gamma delta epsilon zeta eta theta iota kappa", n), old.Add(30*24*time.Hour), old.Add(30*24*time.Hour))
}

func (f *fixture) runner(j Judge) *Runner {
	notesRole := testutil.OpenRole(f.t, "context_notes", store.NotesPoolMaxConns)
	cfg, _ := ConfigFromEnv(func(string) string { return "" })
	return &Runner{Store: notesRole, Ledger: store.NewLedger(notesRole), Judge: j, Source: f.src,
		Config: cfg, EmbedModel: store.HashEmbedModel, SimMin: 0.5}
}

func count(t *testing.T, st *store.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRunProposesArchiveWithTrustedIDsAndLedger(t *testing.T) {
	f := newFixture(t)
	f.pair(1, "normal")
	j := &fakeJudge{}
	res, err := f.runner(j).Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != store.ReconcileDone || res.Archives != 1 || res.Proposed != 1 || j.calls != 2 {
		t.Fatalf("result %+v calls %d", res, j.calls)
	}
	var op, oldID, newID string
	if err := f.st.Pool.QueryRow(context.Background(), `SELECT op, old_note_id, new_note_id FROM reconcile_proposals`).Scan(&op, &oldID, &newID); err != nil {
		t.Fatal(err)
	}
	if op != OpArchive || oldID != "old-1" || newID != "new-1" {
		t.Errorf("proposal %s %s %s", op, oldID, newID)
	}
	if n := count(t, f.st, `SELECT count(*) FROM llm_spend WHERE purpose = 'judge' AND run_id = $1 AND state = 'settled' AND caller = 'reconcile'`, res.RunID); n != 2 {
		t.Errorf("judge ledger rows %d, want 2 settled under the run id", n)
	}
	if n := count(t, f.st, `SELECT count(*) FROM reconcile_pair_decisions`); n != 1 {
		t.Errorf("pair decisions %d", n)
	}
}

// Security Reviewer MC2: at most one run per 24 hours; a second trigger is refused,
// recorded, and makes no judge call. A refused row never counts as a run.
func TestRunRateGuard24h(t *testing.T) {
	f := newFixture(t)
	f.pair(1, "normal")
	j := &fakeJudge{}
	r := f.runner(j)
	if _, err := r.Run(context.Background(), store.ReconcileTriggerWeekly); err != nil {
		t.Fatal(err)
	}
	calls := j.calls
	res, err := r.Run(context.Background(), store.ReconcileTriggerRequest)
	if err != nil || !res.Refused || res.Reason != store.ReasonRunRate24h {
		t.Fatalf("second run %+v %v", res, err)
	}
	if j.calls != calls {
		t.Errorf("refused run made %d judge calls", j.calls-calls)
	}
	if n := count(t, f.st, `SELECT count(*) FROM reconcile_runs WHERE status = 'refused' AND reason = 'run_rate_24h' AND trigger = 'request'`); n != 1 {
		t.Errorf("refused rows %d", n)
	}
	// Age the real run past 24 h: the recent refused row must not block.
	if _, err := f.st.Pool.Exec(context.Background(), `UPDATE reconcile_runs SET started_at = now() - interval '25 hours' WHERE status <> 'refused'`); err != nil {
		t.Fatal(err)
	}
	res, err = r.Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil || res.Refused {
		t.Fatalf("run after 25 h refused: %+v %v", res, err)
	}
}

func TestRunRateGuardConcurrentStartsOnlyOne(t *testing.T) {
	f := newFixture(t)
	st := testutil.OpenRole(t, "context_notes", 4)
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.StartReconcileRun(context.Background(), store.ReconcileTriggerRequest); err == nil {
				mu.Lock()
				started++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if started != 1 {
		t.Fatalf("%d concurrent starts succeeded, want 1", started)
	}
	_ = f
}

// SA-006: a reserved-cap miss spends nothing (no judge call, no ledger row)
// and leaves the candidates queued for the next run.
func TestReservedCapMissSpendsNothingAndKeepsQueue(t *testing.T) {
	f := newFixture(t)
	f.pair(1, "normal")
	j := &fakeJudge{}
	r := f.runner(j)
	r.Ledger.Limits.DayGBP = 0.000001
	res, err := r.Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if j.calls != 0 || res.JudgeCalls != 0 || res.Reason != "cap:day" || res.Status != store.ReconcileDone {
		t.Fatalf("cap miss: %+v calls %d", res, j.calls)
	}
	if n := count(t, f.st, `SELECT count(*) FROM llm_spend`); n != 0 {
		t.Errorf("%d ledger rows after a cap miss", n)
	}
	if n := count(t, f.st, `SELECT count(*) FROM reconcile_pair_decisions`); n != 0 {
		t.Errorf("cap miss recorded %d pair decisions (queue lost)", n)
	}
	if _, err := f.st.Pool.Exec(context.Background(), `UPDATE reconcile_runs SET started_at = now() - interval '25 hours', status = 'failed'`); err != nil {
		t.Fatal(err)
	}
	r.Ledger.Limits = store.DefaultLedgerLimits()
	res, err = r.Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil || res.Archives != 1 {
		t.Fatalf("queued pair not judged on the next run: %+v %v", res, err)
	}
}

// VL-05 AC: excluded classes never reach the judge, even when the DB row
// claims normal (the blob is re-checked).
func TestExcludedClassesNeverReachJudge(t *testing.T) {
	f := newFixture(t)
	old := time.Now().Add(-90 * 24 * time.Hour)
	newer := old.Add(30 * 24 * time.Hour)
	body := func(tag string) string {
		return tag + " alpha beta gamma delta epsilon zeta eta theta iota kappa"
	}
	// One eligible anchor so every excluded note has a similar partner.
	f.add("60-knowledge/anchor.md", "anchor", "normal", "normal", "", body("ANCHOR"), newer, newer)
	excluded := []struct {
		path, sens, extra, tag string
		msgs                   []string
	}{
		{"60-knowledge/conf.md", "confidential", "", "SECRETCONF", nil},
		{"60-knowledge/tp.md", "third-party", "", "SECRETTP", nil},
		{"60-knowledge/sc.md", "special-category", "", "SECRETSC", nil},
		{"60-knowledge/unl.md", "", "", "SECRETUNL", nil},
		{"60-knowledge/fin.md", "financial", "", "SECRETFIN", nil},
		{"20-finance/path.md", "normal", "", "SECRETFINPATH", nil},
		{"10-personal/owner.md", "personal", agentProv, "SECRETHUMAN", []string{agentMsg, "the owner edit\n"}},
		{"50-people/bob.md", "normal", "", "SECRETPEOPLE", nil},
		{"60-knowledge/pin.md", "normal", "pin: true\n", "SECRETPIN", nil},
	}
	for i, e := range excluded {
		f.add(e.path, fmt.Sprintf("ex-%d", i), e.sens, "normal", e.extra, body(e.tag), old, old, e.msgs...)
	}
	j := &fakeJudge{}
	if _, err := f.runner(j).Run(context.Background(), store.ReconcileTriggerWeekly); err != nil {
		t.Fatal(err)
	}
	for _, s := range j.seen {
		if strings.Contains(s, "SECRET") {
			t.Errorf("excluded note reached the judge: %q", s[:40])
		}
	}
}

// ADR-0012 3a/3b at judge time: a recently touched or actively linked old
// note is never judged.
func TestRecentAndActiveLinkedNotJudged(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	old := now.Add(-90 * 24 * time.Hour)
	f.add("60-knowledge/recent-old.md", "recent-old", "normal", "normal", "", "Recent alpha beta gamma delta epsilon zeta eta theta iota", old, now.Add(-5*24*time.Hour))
	f.add("60-knowledge/recent-new.md", "recent-new", "normal", "normal", "", "NEWER Recent alpha beta gamma delta epsilon zeta eta theta iota", old.Add(24*time.Hour), old.Add(24*time.Hour))
	j := &fakeJudge{}
	res, err := f.runner(j).Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if j.calls != 0 || res.Refusals[RefRecent] == 0 {
		t.Fatalf("recent note judged: calls %d refusals %v", j.calls, res.Refusals)
	}
}

func TestActiveLinkedNotJudged(t *testing.T) {
	f2 := newFixture(t)
	f2.pair(1, "normal")
	ws := "---\nid: ws-1\ntype: workstream\nstatus: active\nrelates_to: [old-1]\n---\nactive work\n"
	sha := GitBlobSHA([]byte(ws))
	f2.src.blobs[sha] = []byte(ws)
	if _, err := f2.st.Pool.Exec(context.Background(), `INSERT INTO note_files (path, blob_sha, commit_sha, note_id, note_type, sensitivity) VALUES ('70-workstreams/ws.md', $1, 'c', 'ws-1', 'workstream', 'normal')`, sha); err != nil {
		t.Fatal(err)
	}
	j2 := &fakeJudge{}
	res, err := f2.runner(j2).Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if j2.calls != 0 || res.Refusals[RefActiveLink] == 0 {
		t.Fatalf("actively linked note judged: calls %d refusals %v", j2.calls, res.Refusals)
	}
}

// FF-RC-03 / ADR-0012 item 7: over max(20, 5%) archives aborts the run,
// stores nothing, and records the observe notice.
func TestCircuitBreakerAbortsAndStoresNothing(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 21; i++ {
		f.pair(i, "normal")
	}
	j := &fakeJudge{}
	res, err := f.runner(j).Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != store.ReconcileAborted || res.Reason != ReasonCircuitBreaker || res.Archives <= 20 {
		t.Fatalf("breaker: %+v", res)
	}
	if n := count(t, f.st, `SELECT count(*) FROM reconcile_proposals`); n != 0 {
		t.Errorf("%d proposals stored after the breaker", n)
	}
	if n := count(t, f.st, `SELECT count(*) FROM reconcile_runs WHERE status = 'aborted' AND reason = 'circuit_breaker'`); n != 1 {
		t.Errorf("aborted run row %d", n)
	}
	if BreakerLimit(100) != 20 || BreakerLimit(1000) != 50 {
		t.Error("BreakerLimit")
	}
}

func TestJudgeErrorStopsRunAndCountsReservation(t *testing.T) {
	f := newFixture(t)
	f.pair(1, "normal")
	f.pair(2, "normal")
	j := &fakeJudge{err: &StatusError{Status: 500}}
	res, err := f.runner(j).Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != store.ReconcileFailed || res.Reason != ReasonJudgeError || j.calls != 1 {
		t.Fatalf("%+v calls %d", res, j.calls)
	}
	var reserved, actual float64
	if err := f.st.Pool.QueryRow(context.Background(), `SELECT reserved_usd::float8, actual_usd::float8 FROM llm_spend`).Scan(&reserved, &actual); err != nil {
		t.Fatal(err)
	}
	if actual < reserved {
		t.Errorf("unknown outcome settled below the reservation: %g < %g", actual, reserved)
	}
}

func TestConfigErrorRunsNothing(t *testing.T) {
	f := newFixture(t)
	f.pair(1, "normal")
	j := &fakeJudge{}
	r := f.runner(j)
	r.ConfigErr = errors.New("bad")
	res, _ := r.Run(context.Background(), store.ReconcileTriggerWeekly)
	if j.calls != 0 || res.Status != store.ReconcileFailed {
		t.Fatalf("%+v", res)
	}
}

// Unknown facts fail closed: no history or an unreadable / tampered blob
// means the pair is never judged.
func TestUnknownFactsNeverJudged(t *testing.T) {
	f := newFixture(t)
	f.pair(1, "normal")
	delete(f.src.commits, "60-knowledge/old-1.md")
	j := &fakeJudge{}
	r := f.runner(j)
	if _, err := r.Run(context.Background(), store.ReconcileTriggerWeekly); err != nil {
		t.Fatal(err)
	}
	if j.calls != 0 {
		t.Fatalf("judged with unknown history: %d calls", j.calls)
	}
	// Tampered blob: content no longer matches the recorded blob SHA.
	f.src.commits["60-knowledge/old-1.md"] = []notes.PathCommit{{SHA: "c", Committed: time.Now().Add(-90 * 24 * time.Hour), Message: agentMsg}}
	for sha, b := range f.src.blobs {
		f.src.blobs[sha] = append([]byte(nil), append(b, []byte("extra")...)...)
	}
	if _, err := f.st.Pool.Exec(context.Background(), `UPDATE reconcile_runs SET started_at = now() - interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), store.ReconcileTriggerWeekly); err != nil {
		t.Fatal(err)
	}
	if j.calls != 0 {
		t.Fatalf("judged a blob whose SHA does not verify: %d calls", j.calls)
	}
}

// The runner's own 90-call limit holds even if the ledger's run cap were
// higher (two independent stops).
func TestLocalJudgeCallCapIndependentOfLedger(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 21; i++ {
		f.pair(i, "normal")
	}
	j := &fakeJudge{rel: RelUnrelated}
	r := f.runner(j)
	r.Ledger.Limits.RunJudgeCalls = 1000
	r.Ledger.Limits.DayGBP = 5
	res, err := r.Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if j.calls != MaxJudgeCallsPerRun || res.JudgeCalls != MaxJudgeCallsPerRun || res.Reason != "cap:"+store.CapRunJudge {
		t.Fatalf("calls %d result %+v", j.calls, res)
	}
}

// L-1 (SA-RPT-20261124-21): a confident verdict whose quotes exist only in
// the front matter sent to the judge ("status: active", "type: knowledge")
// yields no proposal, and no reverse call is spent on it.
func TestRunFrontMatterOnlyQuotesProposeNothing(t *testing.T) {
	f := newFixture(t)
	f.pair(1, "normal")
	j := &fakeJudge{headerQuotes: true}
	res, err := f.runner(j).Run(context.Background(), store.ReconcileTriggerWeekly)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(j.seen[0], "status: active") || !strings.Contains(j.seen[0], "type: knowledge") {
		t.Fatalf("fixture header not sent: %q", j.seen[0])
	}
	if res.Archives != 0 || res.Proposed != 0 || j.calls != 1 {
		t.Fatalf("result %+v calls %d", res, j.calls)
	}
	if n := count(t, f.st, `SELECT count(*) FROM reconcile_proposals`); n != 0 {
		t.Errorf("proposals %d", n)
	}
}
