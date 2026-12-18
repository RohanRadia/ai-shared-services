package imap

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend/memory"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// c-15: a UID that SEARCH lists and FETCH does not return (or returns with no
// body) is deferred and retried. It never aborts the pass, so later UIDs land
// and the runner records a success.

type deferRig struct {
	st     *store.Store
	box    *controlledBox
	src    *Source
	clk    *fakeClock
	runner *ingest.Runner
}

func newDeferRig(t *testing.T, box *controlledBox) *deferRig {
	t.Helper()
	src := dialSource(t, box)
	clk := &fakeClock{t: time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)}
	src.Now = clk.Now
	st := testutil.Store(t)
	return &deferRig{st: st, box: box, src: src, clk: clk, runner: &ingest.Runner{Store: st}}
}

func threeMessageBox() *controlledBox {
	return &controlledBox{Mailbox: &memory.Mailbox{Messages: []*memory.Message{
		goodMessage(10, "first@example.com"),
		goodMessage(20, "middle@example.com"),
		goodMessage(30, "third@example.com"),
	}}}
}

func (r *deferRig) cursor(t *testing.T) MailboxCursor {
	t.Helper()
	raw, err := r.st.GetCheckpoint(context.Background(), "email")
	if err != nil {
		t.Fatal(err)
	}
	return decodeCursor(t, raw).Mailboxes["INBOX"]
}

func (r *deferRig) emailHealth(t *testing.T) store.Health {
	t.Helper()
	for _, h := range mustHealth(t, r.st) {
		if h.Source == "email" {
			return h
		}
	}
	t.Fatal("no email health row")
	return store.Health{}
}

func (r *deferRig) hasRaw(id string) bool {
	_, err := r.st.RawBySourceID(context.Background(), "email", id)
	return err == nil
}

func TestMissingMiddleUIDDefersAndLaterUIDsLand(t *testing.T) {
	box := threeMessageBox()
	box.dropFetch = map[uint32]bool{20: true}
	r := newDeferRig(t, box)
	ctx := context.Background()

	n, err := r.runner.RunCounted(ctx, r.src)
	if err != nil {
		t.Fatalf("a deferred uid failed the pull: %v", err)
	}
	if n != 2 || !r.hasRaw("mid:first@example.com") || !r.hasRaw("mid:third@example.com") {
		t.Fatalf("landed %d; first and third must both land", n)
	}
	if r.hasRaw("mid:middle@example.com") {
		t.Fatal("middle landed although FETCH never returned it")
	}
	cur := r.cursor(t)
	if cur.UID >= 20 {
		t.Fatalf("contiguous UID = %d, must stay before the pending uid 20", cur.UID)
	}
	if cur.Frontier != 30 {
		t.Fatalf("frontier = %d, want 30", cur.Frontier)
	}
	if poisonAttempts(cur.Poison, 20) < 1 || poisonSkipped(cur.Poison, 20) {
		t.Fatalf("poison = %+v, want uid 20 pending", cur.Poison)
	}
	h := r.emailHealth(t)
	if h.Status != "ok" || h.LastSuccessAt == nil {
		t.Fatalf("health = %+v, want ok with last success recorded", h)
	}

	// Second pull: only uid 20 is fetched again, not 10 or 30.
	box.fetchedUIDs = nil
	r.clk.Advance(time.Minute)
	if _, err := r.runner.RunCounted(ctx, r.src); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(box.fetchedUIDs, []uint32{20}) {
		t.Fatalf("second pull fetched %v, want only the deferred uid 20", box.fetchedUIDs)
	}

	// Once FETCH returns it, it lands and the cursor moves to the frontier.
	box.dropFetch = nil
	box.fetchedUIDs = nil
	r.clk.Advance(10 * time.Minute)
	n, err = r.runner.RunCounted(ctx, r.src)
	if err != nil || n != 1 || !r.hasRaw("mid:middle@example.com") {
		t.Fatalf("late fetch: landed %d err %v", n, err)
	}
	cur = r.cursor(t)
	if cur.UID != 30 || len(cur.Poison) != 0 {
		t.Fatalf("cursor = %+v, want UID 30 and nothing pending", cur)
	}
}

func TestMissingLastUIDStillSucceedsAndSavesConfirmation(t *testing.T) {
	box := threeMessageBox()
	box.dropFetch = map[uint32]bool{30: true}
	r := newDeferRig(t, box)
	if _, err := r.runner.RunCounted(context.Background(), r.src); err != nil {
		t.Fatalf("pull failed: %v", err)
	}
	cur := r.cursor(t)
	if poisonAttempts(cur.Poison, 30) != 1 || cur.UID >= 30 {
		t.Fatalf("cursor = %+v, want uid 30 pending at attempt 1 and UID before it", cur)
	}
	if h := r.emailHealth(t); h.Status != "ok" || h.LastSuccessAt == nil {
		t.Fatalf("health = %+v, want a recorded success", h)
	}
}

func TestDeferredUIDSkipWritesPOISNAndCursorPassesAfter(t *testing.T) {
	box := threeMessageBox()
	box.dropFetch = map[uint32]bool{20: true}
	r := newDeferRig(t, box)
	ctx := context.Background()
	for i := 0; i <= 6; i++ { // t+0 ... t+60m
		if i > 0 {
			r.clk.Advance(10 * time.Minute)
		}
		if _, err := r.runner.RunCounted(ctx, r.src); err != nil {
			t.Fatalf("pull %d: %v", i, err)
		}
		q, _ := r.st.ListQuarantine(ctx, "email")
		if i < 6 && len(q) != 0 {
			t.Fatalf("pull %d quarantined early", i)
		}
		if i < 6 && r.cursor(t).UID >= 20 {
			t.Fatalf("pull %d passed the pending uid", i)
		}
	}
	q, err := r.st.ListQuarantine(ctx, "email")
	if err != nil || len(q) != 1 {
		t.Fatalf("quarantine = %+v err %v, want one row", q, err)
	}
	cur := r.cursor(t)
	if want := store.ShortHash(PoisonKey("INBOX", cur.UIDValidity, 20)); q[0].ItemID != want || len(q[0].ItemID) != 12 || q[0].SQLState != "POISN" || q[0].UID != 20 {
		t.Fatalf("row = %+v, want POISN uid 20 id %s", q[0], want)
	}
	if got := emailQuarantined(t, r.st); got != 1 {
		t.Fatalf("quarantined = %d, want 1", got)
	}
	if cur.UID != 30 || !poisonSkipped(cur.Poison, 20) {
		t.Fatalf("cursor = %+v, want UID 30 and uid 20 skipped", cur)
	}
}

func TestFailedPOISNWriteDoesNotAdvanceCursorPastDeferredUID(t *testing.T) {
	box := threeMessageBox()
	box.dropFetch = map[uint32]bool{20: true}
	r := newDeferRig(t, box)
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		if i > 0 {
			r.clk.Advance(10 * time.Minute)
		}
		if _, err := r.runner.RunCounted(ctx, r.src); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`CREATE FUNCTION refuse_quarantine() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused' USING ERRCODE = '08006'; END $$`,
		`CREATE TRIGGER refuse_quarantine BEFORE INSERT ON ingest_quarantine FOR EACH ROW EXECUTE FUNCTION refuse_quarantine()`,
	} {
		if _, err := r.st.Pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = r.st.Pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS refuse_quarantine ON ingest_quarantine`)
		_, _ = r.st.Pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS refuse_quarantine()`)
	})
	r.clk.Advance(10 * time.Minute)
	if _, err := r.runner.RunCounted(ctx, r.src); err == nil {
		t.Fatal("pull succeeded although the POISN record could not be written")
	}
	if cur := r.cursor(t); cur.UID >= 20 || poisonSkipped(cur.Poison, 20) {
		t.Fatalf("durable cursor = %+v, must not pass or mark skipped uid 20", cur)
	}
}

// (a) A fetched message with no body is an incomplete fetch, not PARSE.
func TestNoBodyIsDeferredNotParseQuarantined(t *testing.T) {
	box := threeMessageBox()
	box.stripBody = map[uint32]bool{20: true}
	r := newDeferRig(t, box)
	ctx := context.Background()

	n, err := r.runner.RunCounted(ctx, r.src)
	if err != nil || n != 2 {
		t.Fatalf("landed %d err %v, want 2 and success", n, err)
	}
	if q, _ := r.st.ListQuarantine(ctx, "email"); len(q) != 0 {
		t.Fatalf("quarantine = %+v, a missing body must not be PARSE", q)
	}
	cur := r.cursor(t)
	if cur.UID >= 20 || poisonAttempts(cur.Poison, 20) != 1 {
		t.Fatalf("cursor = %+v, want uid 20 pending and UID before it", cur)
	}

	// The body appears: it lands.
	box.stripBody = nil
	r.clk.Advance(10 * time.Minute)
	n, err = r.runner.RunCounted(ctx, r.src)
	if err != nil || n != 1 || !r.hasRaw("mid:middle@example.com") {
		t.Fatalf("retry landed %d err %v", n, err)
	}
	if cur = r.cursor(t); cur.UID != 30 || len(cur.Poison) != 0 {
		t.Fatalf("cursor = %+v, want UID 30", cur)
	}
}

func TestNoBodyThatNeverAppearsIsSkippedAsPOISNNotPARSE(t *testing.T) {
	box := threeMessageBox()
	box.stripBody = map[uint32]bool{20: true}
	r := newDeferRig(t, box)
	ctx := context.Background()
	for i := 0; i <= 6; i++ {
		if i > 0 {
			r.clk.Advance(10 * time.Minute)
		}
		if _, err := r.runner.RunCounted(ctx, r.src); err != nil {
			t.Fatalf("pull %d: %v", i, err)
		}
	}
	q, _ := r.st.ListQuarantine(ctx, "email")
	if len(q) != 1 || q[0].SQLState != "POISN" || q[0].UID != 20 {
		t.Fatalf("quarantine = %+v, want one POISN row for uid 20", q)
	}
}

func TestEmptyBodyIsErrNoBody(t *testing.T) {
	msg := &goimap.Message{
		Uid: 20,
		Body: map[*goimap.BodySectionName]goimap.Literal{
			&goimap.BodySectionName{}: nil,
		},
	}
	_, err := toItem("INBOX", 1, msg)
	if !errors.Is(err, errNoBody) {
		t.Fatalf("toItem err=%v, want errNoBody", err)
	}
}

func TestEmptyBodyIsDeferredNotParseQuarantined(t *testing.T) {
	box := threeMessageBox()
	box.emptyBody = map[uint32]bool{20: true}
	r := newDeferRig(t, box)
	ctx := context.Background()

	n, err := r.runner.RunCounted(ctx, r.src)
	if err != nil || n != 2 {
		t.Fatalf("landed %d err %v, want 2 and success", n, err)
	}
	if q, _ := r.st.ListQuarantine(ctx, "email"); len(q) != 0 {
		t.Fatalf("quarantine = %+v, an empty body must not be PARSE", q)
	}
	cur := r.cursor(t)
	if cur.UID >= 20 || poisonAttempts(cur.Poison, 20) != 1 {
		t.Fatalf("cursor = %+v, want uid 20 pending and UID before it", cur)
	}
	h, err := r.st.ListHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var email store.Health
	for _, row := range h {
		if row.Source == "email" {
			email = row
		}
	}
	if email.PendingUIDs != 1 || email.LastRunDeferred != 1 || email.OldestPendingAt == nil {
		t.Fatalf("pending health = %+v, want 1 pending deferred this run", email)
	}
}
