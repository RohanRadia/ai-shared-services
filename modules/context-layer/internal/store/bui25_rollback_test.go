package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// hangingTx stands in for a transaction whose server or socket has hung: its
// Rollback returns only when the context it was given ends.
type hangingTx struct{ ctxErr error }

func (h *hangingTx) Rollback(ctx context.Context) error {
	<-ctx.Done()
	h.ctxErr = ctx.Err()
	return ctx.Err()
}

// TestBUI25DeferredRollbackIsBounded: the request context is already
// cancelled (the tool deadline passed), the rollback still runs (detached),
// and a hung rollback returns at the bound instead of holding the pool slot.
func TestBUI25DeferredRollbackIsBounded(t *testing.T) {
	defer store.SetRollbackTimeoutForTest(100 * time.Millisecond)()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tx := &hangingTx{}
	done := make(chan struct{})
	start := time.Now()
	go func() { store.RollbackBounded(ctx, tx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rollback did not return: unbounded")
	}
	if el := time.Since(start); el < 90*time.Millisecond {
		t.Fatalf("rollback returned after %v: the request cancel leaked into it", el)
	}
	if !errors.Is(tx.ctxErr, context.DeadlineExceeded) {
		t.Fatalf("rollback ctx ended with %v, want DeadlineExceeded", tx.ctxErr)
	}
}
