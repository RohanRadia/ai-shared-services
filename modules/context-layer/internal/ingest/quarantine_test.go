package ingest_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-445: one item the database refuses must not block every later item, and
// many of them must not be skipped silently.

// poisonID is a source id the database refuses even after sanitising: it is
// too large for the (source, source_id) btree index (SQLSTATE 54000). It is
// random so compression cannot shrink it under the limit.
func poisonID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 20000)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// numbered is a puller over n items whose cursor is the 1-based position of
// the last item handed over. poison positions get an unlandable source id.
type numbered struct {
	name   string
	n      int
	poison map[int]string
	failAt int // when set, Pull fails (not a row fault) before this position
	seen   int
}

func (p *numbered) Name() string { return p.name }

func (p *numbered) Pull(ctx context.Context, cursor json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	start := 0
	if len(cursor) > 0 {
		if err := json.Unmarshal(cursor, &start); err != nil {
			return nil, err
		}
	}
	for i := start + 1; i <= p.n; i++ {
		if i == p.failAt {
			return nil, errors.New("connection reset")
		}
		id := "item-" + itoa(i)
		if bad, ok := p.poison[i]; ok {
			id = bad
		}
		body, _ := json.Marshal(map[string]any{"n": i})
		cur, _ := json.Marshal(i)
		p.seen++
		if err := emit(ctx, ingest.Item{SourceID: id, ReceivedAt: time.Now().UTC(), Payload: body, Cursor: cur}); err != nil {
			return nil, err
		}
	}
	out, _ := json.Marshal(p.n)
	return out, nil
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

func checkpointAt(t *testing.T, st *store.Store, source string) int {
	t.Helper()
	raw, err := st.GetCheckpoint(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		return 0
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func healthOf(t *testing.T, st *store.Store, source string) store.Health {
	t.Helper()
	rows, err := st.ListHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rows {
		if h.Source == source {
			return h
		}
	}
	t.Fatalf("no source_health row for %s", source)
	return store.Health{}
}

func TestPoisonItemMidBatchIsQuarantinedAndLaterItemsLand(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	bad := poisonID(t)
	src := &numbered{name: "calendar", n: 5, poison: map[int]string{3: bad}}
	runner := &ingest.Runner{Store: st}
	landed, err := runner.RunCounted(ctx, src)
	if err != nil {
		t.Fatalf("one poison item failed the run: %v", err)
	}
	if landed != 4 {
		t.Fatalf("landed = %d, want 4 (items 1, 2, 4, 5)", landed)
	}
	for _, i := range []int{4, 5} {
		if _, err := st.RawBySourceID(ctx, "calendar", "item-"+itoa(i)); err != nil {
			t.Fatalf("item %d after the poison did not land: %v", i, err)
		}
	}
	if got := checkpointAt(t, st, "calendar"); got != 5 {
		t.Fatalf("checkpoint = %d, want 5 (advanced past the quarantined item)", got)
	}
	q, err := st.ListQuarantine(ctx, "calendar")
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 {
		t.Fatalf("quarantine rows = %d, want 1", len(q))
	}
	if q[0].ItemID != ingest.QuarantineID(bad) || len(q[0].ItemID) != 12 {
		t.Fatalf("quarantine id = %q, want first 12 hex of SHA-256 of the source id", q[0].ItemID)
	}
	if q[0].SQLState != "54000" {
		t.Fatalf("sqlstate = %q, want 54000", q[0].SQLState)
	}
	h := healthOf(t, st, "calendar")
	if h.Status != "ok" || h.Quarantined != 1 || h.QuarantineHaltedAt != nil {
		t.Fatalf("health = %+v, want ok with quarantined 1 and no halt", h)
	}

	// A second run re-reads nothing and does not count the item twice.
	if _, err := runner.RunCounted(ctx, src); err != nil {
		t.Fatal(err)
	}
	if h := healthOf(t, st, "calendar"); h.Quarantined != 1 {
		t.Fatalf("quarantined = %d after a quiet run, want 1", h.Quarantined)
	}
}

func TestQuarantinedItemCursorIsSavedBeforeALaterFailure(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	// The poison item is the last one handed over before the pull breaks.
	src := &numbered{name: "calendar", n: 5, poison: map[int]string{3: poisonID(t)}, failAt: 4}
	if _, err := (&ingest.Runner{Store: st}).RunCounted(ctx, src); err == nil {
		t.Fatal("broken pull reported success")
	}
	if got := checkpointAt(t, st, "calendar"); got != 3 {
		t.Fatalf("checkpoint = %d, want 3 (the quarantined item is passed at once, not on the next success)", got)
	}
	// A non-row failure quarantines nothing.
	if q, _ := st.ListQuarantine(ctx, "calendar"); len(q) != 1 {
		t.Fatalf("quarantine rows = %d, want 1", len(q))
	}
}

func TestQuarantineRecordHoldsNoContent(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	bad := poisonID(t)
	src := &numbered{name: "contacts", n: 2, poison: map[int]string{1: bad}}
	if _, err := (&ingest.Runner{Store: st}).RunCounted(ctx, src); err != nil {
		t.Fatal(err)
	}
	var row string
	if err := st.Pool.QueryRow(ctx, `SELECT row_to_json(q)::text FROM ingest_quarantine q`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row, bad[:32]) {
		t.Fatal("quarantine row holds the source id")
	}
	if h := healthOf(t, st, "contacts"); strings.Contains(h.LastError, bad[:32]) {
		t.Fatal("source_health holds the source id")
	}
}

func TestMoreThanFiveQuarantinedInOneRunHaltsTheSource(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	// Six poison items 100 apart in 650: never above 1% at the time each is
	// seen, so only the per-run limit can halt.
	poison := map[int]string{}
	for k := 1; k <= 6; k++ {
		poison[k*100] = poisonID(t)
	}
	src := &numbered{name: "calendar", n: 650, poison: poison}
	runner := &ingest.Runner{Store: st}
	_, err := runner.RunCounted(ctx, src)
	if !errors.Is(err, ingest.ErrQuarantineHalt) {
		t.Fatalf("run err = %v, want ErrQuarantineHalt after the sixth", err)
	}
	if got := checkpointAt(t, st, "calendar"); got != 599 {
		t.Fatalf("checkpoint = %d, want 599 (must not pass the sixth quarantined item)", got)
	}
	if _, err := st.RawBySourceID(ctx, "calendar", "item-601"); err == nil {
		t.Fatal("an item after the halt landed")
	}
	h := healthOf(t, st, "calendar")
	if h.Status != "error" || h.QuarantineHaltedAt == nil || h.Quarantined != 6 {
		t.Fatalf("health = %+v, want error, halted, quarantined 6", h)
	}

	// Halted stays halted: the next run pulls nothing and moves nothing.
	seen := src.seen
	if _, err := runner.RunCounted(ctx, src); !errors.Is(err, ingest.ErrQuarantineHalt) {
		t.Fatalf("second run err = %v, want ErrQuarantineHalt", err)
	}
	if src.seen != seen || checkpointAt(t, st, "calendar") != 599 {
		t.Fatal("a halted source pulled again")
	}
	if h := healthOf(t, st, "calendar"); h.Status != "error" {
		t.Fatalf("status = %s while halted, want error", h.Status)
	}

	// After the owner clears it the run resumes from the sixth item.
	if err := st.ClearQuarantineHalt(ctx, "calendar"); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.RunCounted(ctx, src); err != nil {
		t.Fatalf("run after clear: %v", err)
	}
	if got := checkpointAt(t, st, "calendar"); got != 650 {
		t.Fatalf("checkpoint after clear = %d, want 650", got)
	}
}

func TestMoreThanOnePercentOfABatchHaltsTheSource(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	// Two of the first twenty: 10%, far under the per-run limit of five.
	src := &numbered{name: "email", n: 100, poison: map[int]string{10: poisonID(t), 20: poisonID(t)}}
	_, err := (&ingest.Runner{Store: st}).RunCounted(ctx, src)
	if !errors.Is(err, ingest.ErrQuarantineHalt) {
		t.Fatalf("run err = %v, want ErrQuarantineHalt above 1%%", err)
	}
	if got := checkpointAt(t, st, "email"); got != 19 {
		t.Fatalf("checkpoint = %d, want 19", got)
	}
	if h := healthOf(t, st, "email"); h.QuarantineHaltedAt == nil || h.Status != "error" {
		t.Fatalf("health = %+v, want halted error", h)
	}
}

func TestQuarantineLogCarriesNoSourceID(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	bad := poisonID(t)
	var buf bytes.Buffer
	prev := slogDefault(&buf)
	defer prev()
	if _, err := (&ingest.Runner{Store: st}).RunCounted(ctx, &numbered{name: "calendar", n: 2, poison: map[int]string{1: bad}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), ingest.QuarantineID(bad)) {
		t.Fatalf("quarantine not logged by id: %s", buf.String())
	}
	if strings.Contains(buf.String(), bad[:32]) {
		t.Fatal("log holds the source id")
	}
}

// slogDefault sends the default logger to w and returns a restore func.
func slogDefault(w *bytes.Buffer) func() {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(w, nil)))
	return func() { slog.SetDefault(prev) }
}

// R2 (placeholder 14.12): a live IMAP IDLE delta is often one message. One
// poison message in a one-item run is 100% of that run, so a percentage rule
// alone would halt the mailbox on every single bad message, which is the
// head-of-line block SA-445 removes. It must be quarantined and passed, run
// after run, while the absolute cap still halts a larger batch with six.
func TestOnePoisonMessageInAOneItemRunDoesNotHalt(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	runner := &ingest.Runner{Store: st}

	// Three IDLE deltas in a row, each handing over exactly one message, the
	// first and third poison.
	for i, poisoned := range []bool{true, false, true} {
		pos := i + 1
		src := &numbered{name: "email", n: pos}
		if poisoned {
			src.poison = map[int]string{pos: poisonID(t)}
		}
		if _, err := runner.RunCounted(ctx, src); err != nil {
			t.Fatalf("delta %d (one message, poison=%v) failed: %v", pos, poisoned, err)
		}
		if src.seen != 1 {
			t.Fatalf("delta %d handed over %d items, want 1", pos, src.seen)
		}
		if got := checkpointAt(t, st, "email"); got != pos {
			t.Fatalf("checkpoint after delta %d = %d, want %d (passed, not stuck)", pos, got, pos)
		}
	}
	h := healthOf(t, st, "email")
	if h.QuarantineHaltedAt != nil || h.Status != "ok" || h.Quarantined != 2 {
		t.Fatalf("health = %+v, want ok, not halted, quarantined 2", h)
	}

	// The absolute cap still governs a larger batch: six poison items spread
	// over 700 (under 1% at each one) halt at the sixth.
	poison := map[int]string{}
	for k := 1; k <= 6; k++ {
		poison[3+k*100] = poisonID(t)
	}
	big := &numbered{name: "email", n: 703, poison: poison}
	if _, err := runner.RunCounted(ctx, big); !errors.Is(err, ingest.ErrQuarantineHalt) {
		t.Fatalf("six quarantined in one run: err = %v, want ErrQuarantineHalt", err)
	}
	if got := checkpointAt(t, st, "email"); got != 602 {
		t.Fatalf("checkpoint = %d, want 602 (stops before the sixth)", got)
	}
}
