package ingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-448: a UID the IMAP puller gave up on (poison skip) must be visible. The
// puller hands the runner an Item with Poison set; the runner records
// ingest_quarantine, adds one to source_health.quarantined, counts it toward
// the quarantine bound, and only then saves the cursor that passes the UID.

// poisonPuller emits n numbered mail items; positions in skip are poison UIDs.
type poisonPuller struct {
	n    int
	skip map[int]bool
}

func (p *poisonPuller) Name() string { return "email" }

func (p *poisonPuller) Pull(ctx context.Context, cursor json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	start := 0
	if len(cursor) > 0 {
		if err := json.Unmarshal(cursor, &start); err != nil {
			return nil, err
		}
	}
	for i := start + 1; i <= p.n; i++ {
		cur, _ := json.Marshal(i)
		it := ingest.Item{Cursor: cur}
		if p.skip[i] {
			it.Poison = true
			it.QuarantineKey = fmt.Sprintf("INBOX/7/%d", i)
			it.Mailbox, it.UID = "INBOX", uint32(i)
		} else {
			it.SourceID = fmt.Sprintf("mid:m%d", i)
			it.ReceivedAt = time.Now().UTC()
			it.Payload = []byte(fmt.Sprintf(`{"n":%d}`, i))
		}
		if err := emit(ctx, it); err != nil {
			return nil, err
		}
	}
	out, _ := json.Marshal(p.n)
	return out, nil
}

func TestSkippedUIDIsRecordedAndCounted(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	src := &poisonPuller{n: 5, skip: map[int]bool{3: true}}
	runner := &ingest.Runner{Store: st}
	landed, err := runner.RunCounted(ctx, src)
	if err != nil {
		t.Fatalf("one skipped UID failed the run: %v", err)
	}
	if landed != 4 {
		t.Fatalf("landed = %d, want 4 (the skipped UID has no content to land)", landed)
	}

	q, err := st.ListQuarantine(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 {
		t.Fatalf("quarantine rows = %d, want 1", len(q))
	}
	want := store.ShortHash("INBOX/7/3")
	if q[0].ItemID != want || len(want) != 12 {
		t.Fatalf("item_id = %q, want %q (12 hex of SHA-256 of mailbox/UIDVALIDITY/UID)", q[0].ItemID, want)
	}
	if q[0].Mailbox != "INBOX" || q[0].UID != 3 {
		t.Fatalf("mailbox/uid = %q/%d, want INBOX/3", q[0].Mailbox, q[0].UID)
	}
	if q[0].SQLState != "POISN" || ingest.PoisonSQLState != "POISN" {
		t.Fatalf("reason code = %q, want the documented POISN", q[0].SQLState)
	}
	if h := healthOf(t, st, "email"); h.Quarantined != 1 {
		t.Fatalf("source_health.quarantined = %d, want 1", h.Quarantined)
	}
	if got := checkpointAt(t, st, "email"); got != 5 {
		t.Fatalf("checkpoint = %d, want 5 (the run went past the skipped UID)", got)
	}

	// The same skip seen again (a crash before the cursor was saved) is one
	// quarantined item, not two.
	if err := st.SaveCheckpoint(ctx, "email", json.RawMessage(`0`)); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.RunCounted(ctx, src); err != nil {
		t.Fatal(err)
	}
	if h := healthOf(t, st, "email"); h.Quarantined != 1 {
		t.Fatalf("quarantined = %d after the skip was re-emitted, want 1", h.Quarantined)
	}
}

// The cursor that passes a skipped UID is saved only after the quarantine row
// is durable: if the record cannot be written, the cursor stays before it.
func TestSkippedUIDCursorWaitsForTheRecord(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if _, err := st.Pool.Exec(ctx, `ALTER TABLE ingest_quarantine ADD CONSTRAINT refuse_all CHECK (false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `ALTER TABLE ingest_quarantine DROP CONSTRAINT IF EXISTS refuse_all`)
	})
	_, err := (&ingest.Runner{Store: st}).RunCounted(ctx, &poisonPuller{n: 3, skip: map[int]bool{2: true}})
	if err == nil {
		t.Fatal("run succeeded although the quarantine row could not be written")
	}
	if got := checkpointAt(t, st, "email"); got != 1 {
		t.Fatalf("checkpoint = %d, want 1 (must not pass a UID that is not recorded)", got)
	}
}

// R2: skipped UIDs count toward the per-run cap (more than 5 halts), so a
// mailbox full of unfetchable UIDs cannot be passed in silence.
func TestSixSkippedUIDsInOneRunHaltTheSource(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	skip := map[int]bool{}
	for k := 1; k <= 6; k++ {
		skip[k*100] = true // never above 1% when seen, so only the cap halts
	}
	src := &poisonPuller{n: 650, skip: skip}
	_, err := (&ingest.Runner{Store: st}).RunCounted(ctx, src)
	if !errors.Is(err, ingest.ErrQuarantineHalt) {
		t.Fatalf("err = %v, want ErrQuarantineHalt on the sixth skipped UID", err)
	}
	h := healthOf(t, st, "email")
	if h.Quarantined != 6 || h.QuarantineHaltedAt == nil || h.Status != "error" {
		t.Fatalf("health = %+v, want 6 quarantined, halted, error", h)
	}
	if got := checkpointAt(t, st, "email"); got != 599 {
		t.Fatalf("checkpoint = %d, want 599 (must not pass the sixth skipped UID)", got)
	}
}

func TestFiveSkippedUIDsInOneRunDoNotHalt(t *testing.T) {
	st := testutil.Store(t)
	skip := map[int]bool{}
	for k := 1; k <= 5; k++ {
		skip[k*100] = true
	}
	if _, err := (&ingest.Runner{Store: st}).RunCounted(context.Background(), &poisonPuller{n: 650, skip: skip}); err != nil {
		t.Fatalf("five skipped UIDs halted: %v", err)
	}
	if h := healthOf(t, st, "email"); h.Quarantined != 5 || h.QuarantineHaltedAt != nil {
		t.Fatalf("health = %+v, want 5 quarantined, not halted", h)
	}
}

// The 1% rule applies to skipped UIDs too (two of 100 is 2%).
func TestSkippedUIDsOverOnePercentHalt(t *testing.T) {
	st := testutil.Store(t)
	_, err := (&ingest.Runner{Store: st}).RunCounted(context.Background(),
		&poisonPuller{n: 100, skip: map[int]bool{10: true, 20: true}})
	if !errors.Is(err, ingest.ErrQuarantineHalt) {
		t.Fatalf("err = %v, want ErrQuarantineHalt (2 of 100)", err)
	}
}

// In production the email source_health row already exists when a UID is
// skipped (every earlier pull wrote it), so the count is an update of that
// row, not an insert. Both paths must count.
func TestSkippedUIDIsCountedOnAnExistingHealthRow(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	runner := &ingest.Runner{Store: st}
	if _, err := runner.RunCounted(ctx, &poisonPuller{n: 2}); err != nil {
		t.Fatal(err)
	}
	if h := healthOf(t, st, "email"); h.Quarantined != 0 || h.Status != "ok" {
		t.Fatalf("setup: health = %+v, want ok with nothing quarantined", h)
	}
	if _, err := runner.RunCounted(ctx, &poisonPuller{n: 5, skip: map[int]bool{4: true}}); err != nil {
		t.Fatal(err)
	}
	if h := healthOf(t, st, "email"); h.Quarantined != 1 {
		t.Fatalf("source_health.quarantined = %d, want 1", h.Quarantined)
	}
	if q, _ := st.ListQuarantine(ctx, "email"); len(q) != 1 || q[0].UID != 4 {
		t.Fatalf("quarantine rows = %+v, want one for UID 4", q)
	}
}
