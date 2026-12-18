package ingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

type counting struct{ calls atomic.Int32 }

func (c *counting) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	c.calls.Add(1)
	var b struct {
		Body string `json:"body"`
	}
	_ = json.Unmarshal(raw, &b)
	return store.Document{Kind: "note", Title: "note", Body: b.Body, OccurredAt: time.Now().UTC()}, nil, nil
}

func newProc(st *store.Store, n ingest.Normalizer) *ingest.Processor {
	return &ingest.Processor{
		Store:       st,
		Embedder:    embed.Hash{},
		Normalizers: map[string]ingest.Normalizer{"notes": n},
		Lease:       time.Minute,
		MaxAttempts: 5,
	}
}

func waitStatus(t *testing.T, st *store.Store, id, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := st.RawBySourceID(context.Background(), "notes", id)
		if err == nil && got.Status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: status %+v err %v, want %s", id, got, err, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func runWorker(t *testing.T, st *store.Store, proc *ingest.Processor, fallback time.Duration, listen bool) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	wake := make(chan struct{}, 1)
	done := make(chan struct{}, 2)
	if listen {
		go func() { _ = st.ListenLanded(ctx, wake); done <- struct{}{} }()
	} else {
		done <- struct{}{}
	}
	go func() { _ = proc.Run(ctx, wake, fallback); done <- struct{}{} }()
	return func() {
		cancel()
		<-done
		<-done
	}
}

// Land -> NOTIFY -> process, with a fallback so long the poll cannot be why it worked.
func TestLandNotifiesAndProcesses(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	norm := &counting{}
	stop := runWorker(t, st, newProc(st, norm), time.Hour, true)
	defer stop()
	time.Sleep(300 * time.Millisecond) // let the startup drain finish and LISTEN settle
	if _, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"notified"}`), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, st, "n1", "done")
}

// No listener at all: only the fallback poll can find the row.
func TestMissedNotifyIsCaughtByFallbackPoll(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	stop := runWorker(t, st, newProc(st, &counting{}), 100*time.Millisecond, false)
	defer stop()
	if _, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"no notify heard"}`), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, st, "n1", "done")
}

// A worker that claimed a row and died leaves it `processing`; once the lease
// is past, the next claim (here from the poll) finishes it.
func TestKilledMidProcessIsRetriedAfterLease(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if _, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"half done"}`), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.Claim(ctx, 5, 5*time.Minute, 5)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	// Dead worker, live lease: the loop must leave it alone.
	norm := &counting{}
	stop := runWorker(t, st, newProc(st, norm), 50*time.Millisecond, false)
	defer stop()
	time.Sleep(300 * time.Millisecond)
	if norm.calls.Load() != 0 {
		t.Fatal("a live lease was taken")
	}
	if err := st.ForceClaimedAt(ctx, claimed[0].ID, time.Now().Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, st, "n1", "done")
	// The dead worker's late Finish must lose.
	err = st.Finish(ctx, claimed[0], store.Document{Kind: "note", Body: "late", OccurredAt: time.Now()}, nil)
	if !errors.Is(err, store.ErrLostClaim) {
		t.Fatalf("late finish = %v, want ErrLostClaim", err)
	}
}

// Re-landing identical bytes neither notifies nor resets a done row.
func TestDuplicateLandDoesNotReprocess(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	norm := &counting{}
	proc := newProc(st, norm)
	if _, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"once"}`), "same", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, err := proc.Once(ctx); err != nil || n != 1 {
		t.Fatalf("first drain = %d, %v", n, err)
	}

	wake := make(chan struct{}, 4)
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = st.ListenLanded(lctx, wake) }()
	select { // the initial post-LISTEN wake
	case <-wake:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial wake after LISTEN")
	}
	res, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"once"}`), "same", time.Now())
	if err != nil || res.Changed {
		t.Fatalf("duplicate land = %+v, %v", res, err)
	}
	select {
	case <-wake:
		t.Fatal("a no-op land sent a notification")
	case <-time.After(300 * time.Millisecond):
	}
	if n, err := proc.Once(ctx); err != nil || n != 0 {
		t.Fatalf("second drain = %d, %v, want 0", n, err)
	}
	if got := norm.calls.Load(); got != 1 {
		t.Fatalf("normalised %d times, want 1", got)
	}
	// A changed hash is real work and does notify.
	if _, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"twice"}`), "other", time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(3 * time.Second):
		t.Fatal("a changed land sent no notification")
	}
}
