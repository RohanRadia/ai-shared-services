package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestLandIsIdempotent(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	payload := []byte(`{"subject":"hello","body":"one"}`)
	when := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

	first, err := st.Land(ctx, "email", "mid:1", payload, "hash-1", when)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Changed {
		t.Fatal("first land should insert")
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET process_status = 'done', processed_at = now() WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}

	second, err := st.Land(ctx, "email", "mid:1", payload, "hash-1", when)
	if err != nil {
		t.Fatal(err)
	}
	if second.Changed {
		t.Fatal("re-landing the same bytes must be a no-op")
	}
	got, err := st.RawBySourceID(ctx, "email", "mid:1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "done" {
		t.Fatalf("status = %s, want done (re-ingest must not undo processing)", got.Status)
	}
	n, err := st.CountRaw(ctx, "email")
	if err != nil || n != 1 {
		t.Fatalf("rows = %d err=%v, want 1", n, err)
	}

	// MS-11b: a Message-ID is chosen by the sender, so a different hash under
	// an existing mid: key is a collision and never overwrites the row.
	if _, err := st.Land(ctx, "email", "mid:1", []byte(`{"subject":"hello","body":"two"}`), "hash-2", when); !errors.Is(err, store.ErrMessageIDCollision) {
		t.Fatalf("err = %v, want ErrMessageIDCollision", err)
	}
	var hash, body string
	if err := st.Pool.QueryRow(ctx, `SELECT content_hash, payload->>'body' FROM raw_items WHERE source='email' AND source_id='mid:1'`).Scan(&hash, &body); err != nil {
		t.Fatal(err)
	}
	got, err = st.RawBySourceID(ctx, "email", "mid:1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "done" || hash != "hash-1" || body != "one" {
		t.Fatalf("original row changed: status=%s hash=%s body=%s", got.Status, hash, body)
	}

	// Sources keyed by the source's own id (here the email fallback key and
	// WhatsApp) still take an edit: a changed hash is queued again.
	for _, c := range []struct{ source, id string }{{"email", "INBOX:1:7"}, {"whatsapp", "x@s.whatsapp.net/A1"}} {
		if _, err := st.Land(ctx, c.source, c.id, payload, "hash-1", when); err != nil {
			t.Fatal(err)
		}
		changed, err := st.Land(ctx, c.source, c.id, []byte(`{"subject":"hello","body":"two"}`), "hash-2", when)
		if err != nil {
			t.Fatal(err)
		}
		if !changed.Changed {
			t.Fatalf("%s: a changed payload must be queued again", c.source)
		}
	}
}

func TestTaskTransitions(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	task, err := st.CreateTask(ctx, "Chase the hotel", "points refund", "from email")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTask(ctx, task.ID, store.TaskUpdate{State: store.StateDone}); err == nil {
		t.Fatal("proposed -> done must be rejected")
	}
	waitingUntil := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	got, err := st.UpdateTask(ctx, task.ID, store.TaskUpdate{State: store.StateAccepted, Reason: "accepted"})
	if err != nil {
		t.Fatal(err)
	}
	got, err = st.UpdateTask(ctx, got.ID, store.TaskUpdate{
		State:           store.StateWaiting,
		Reason:          "asked the manager",
		SetWaitingUntil: true,
		WaitingUntil:    &waitingUntil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.StateWaiting || got.ChaseAfter == nil {
		t.Fatalf("waiting task missing chase date: %+v", got)
	}
	due, err := st.ListTasks(ctx, "", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("chase is in the future, got %d due", len(due))
	}
	past := time.Now().Add(-time.Hour)
	if _, err := st.UpdateTask(ctx, got.ID, store.TaskUpdate{State: store.StateWaiting, SetChaseAfter: true, ChaseAfter: &past, Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	due, err = st.ListTasks(ctx, "", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 {
		t.Fatalf("due tasks = %d, want 1", len(due))
	}
	chased, err := st.UpdateTask(ctx, got.ID, store.TaskUpdate{State: store.StateWaiting, RecordChase: true, Reason: "sent chase"})
	if err != nil {
		t.Fatal(err)
	}
	if chased.ChaseCount != 1 || chased.LastChasedAt == nil {
		t.Fatalf("chase was not recorded: %+v", chased)
	}
	due, err = st.ListTasks(ctx, "", true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatal("a recorded chase should leave the task off the due list until chase_after moves again")
	}
}
