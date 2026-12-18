package ingest

// BUI-23 / Security Reviewer SA-RPT-110 AC-P: the first report after start clears a
// stale stored processor error, and never masks a real failure.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// countingStore wraps the real store, counts health writes, and can fail the
// backlog query or the stored-status read.
type countingStore struct {
	*store.Store
	successes, failures, statuses int
	backlogErr, statusErr         error
}

func (c *countingStore) ProcessingBacklog(ctx context.Context, poison time.Duration) (store.Backlog, error) {
	if c.backlogErr != nil {
		return store.Backlog{}, c.backlogErr
	}
	return c.Store.ProcessingBacklog(ctx, poison)
}

func (c *countingStore) HealthStatus(ctx context.Context, source string) (string, bool, error) {
	if c.statusErr != nil {
		return "", false, c.statusErr
	}
	return c.Store.HealthStatus(ctx, source)
}

func (c *countingStore) RecordSuccess(ctx context.Context, source string, landed int) error {
	c.successes++
	return c.Store.RecordSuccess(ctx, source, landed)
}

func (c *countingStore) RecordFailure(ctx context.Context, source, message string) error {
	c.failures++
	return c.Store.RecordFailure(ctx, source, message)
}

func (c *countingStore) RecordStatus(ctx context.Context, source, status, message string) error {
	c.statuses++
	return c.Store.RecordStatus(ctx, source, status, message)
}

func (c *countingStore) writes() int { return c.successes + c.failures + c.statuses }

// newReporter is a fresh reporter, as after a worker start, on a store that
// reads with the processor role (its real grants).
func newReporter(t *testing.T) (*backlogReporter, *countingStore, *store.Store) {
	t.Helper()
	admin := testutil.Store(t)
	proc := testutil.OpenRole(t, "context_processor", 2)
	cs := &countingStore{Store: proc}
	return &backlogReporter{p: &Processor{Store: proc}, st: cs}, cs, admin
}

func processorRow(t *testing.T, st *store.Store) (status, lastErr string) {
	t.Helper()
	hs, err := st.ListHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		if h.Source == HealthSource {
			return h.Status, h.LastError
		}
	}
	return "", ""
}

func landUnfinished(t *testing.T, st *store.Store, age string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Land(ctx, "email", "r-bui23", []byte(`{"subject":"x"}`), "h", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET landed_at = now() - $1::interval`, age); err != nil {
		t.Fatal(err)
	}
}

func TestReporterClearsStaleErrorOnFirstOk(t *testing.T) {
	for _, stale := range []string{"error", "delayed"} {
		t.Run(stale, func(t *testing.T) {
			rep, cs, admin := newReporter(t)
			ctx := context.Background()
			// An earlier process died while stuck: the row is left non-ok.
			if err := admin.RecordStatus(ctx, HealthSource, stale, "765 raw items unprocessed"); err != nil {
				t.Fatal(err)
			}
			rep.report(ctx) // queue empty: computed ok
			if cs.successes != 1 || cs.writes() != 1 {
				t.Fatalf("writes: success=%d total=%d, want one RecordSuccess", cs.successes, cs.writes())
			}
			if s, msg := processorRow(t, admin); s != "ok" || msg != "" {
				t.Fatalf("row = %q %q, want ok with last_error cleared", s, msg)
			}
			rep.report(ctx)
			if cs.writes() != 1 {
				t.Fatalf("second ok wrote again: %d", cs.writes())
			}
		})
	}
}

func TestReporterDoesNotWriteWhenAlreadyOk(t *testing.T) {
	t.Run("stored ok", func(t *testing.T) {
		rep, cs, admin := newReporter(t)
		ctx := context.Background()
		if err := admin.RecordSuccess(ctx, HealthSource, 0); err != nil {
			t.Fatal(err)
		}
		rep.report(ctx)
		rep.report(ctx)
		if cs.writes() != 0 {
			t.Fatalf("writes = %d, want 0", cs.writes())
		}
	})
	t.Run("no row", func(t *testing.T) {
		// Unchanged first-start behaviour: nothing to clear, no write.
		rep, cs, _ := newReporter(t)
		rep.report(context.Background())
		if cs.writes() != 0 {
			t.Fatalf("no-row writes = %d, want 0", cs.writes())
		}
	})
}

func TestReporterStuckThenOkWritesOnce(t *testing.T) {
	rep, cs, admin := newReporter(t)
	ctx := context.Background()
	landUnfinished(t, admin, "9 hours")
	rep.report(ctx)
	rep.report(ctx)
	if cs.failures != 1 || cs.successes != 0 || cs.writes() != 1 {
		t.Fatalf("stuck writes: fail=%d success=%d total=%d", cs.failures, cs.successes, cs.writes())
	}
	if _, err := admin.Pool.Exec(ctx, `UPDATE raw_items SET process_status = 'done'`); err != nil {
		t.Fatal(err)
	}
	rep.report(ctx)
	rep.report(ctx)
	if cs.failures != 1 || cs.successes != 1 || cs.writes() != 2 {
		t.Fatalf("after ok: fail=%d success=%d total=%d", cs.failures, cs.successes, cs.writes())
	}
	if s, _ := processorRow(t, admin); s != "ok" {
		t.Fatalf("row = %q, want ok", s)
	}
}

func TestReporterStuckStaysError(t *testing.T) {
	t.Run("stuck", func(t *testing.T) {
		rep, cs, admin := newReporter(t)
		ctx := context.Background()
		landUnfinished(t, admin, "9 hours")
		rep.report(ctx)
		if cs.failures != 1 || cs.successes != 0 {
			t.Fatalf("fail=%d success=%d", cs.failures, cs.successes)
		}
		if s, _ := processorRow(t, admin); s != "error" {
			t.Fatalf("row = %q, want error", s)
		}
	})
	t.Run("delayed", func(t *testing.T) {
		rep, cs, admin := newReporter(t)
		ctx := context.Background()
		if err := admin.RecordStatus(ctx, HealthSource, "error", "old"); err != nil {
			t.Fatal(err)
		}
		landUnfinished(t, admin, "6 minutes")
		rep.report(ctx)
		rep.report(ctx)
		if cs.statuses != 1 || cs.successes != 0 {
			t.Fatalf("status=%d success=%d", cs.statuses, cs.successes)
		}
		if s, _ := processorRow(t, admin); s != "delayed" {
			t.Fatalf("row = %q, want delayed", s)
		}
	})
}

func TestReporterBacklogErrorDoesNotClear(t *testing.T) {
	rep, cs, admin := newReporter(t)
	ctx := context.Background()
	if err := admin.RecordFailure(ctx, HealthSource, "stuck"); err != nil {
		t.Fatal(err)
	}
	cs.backlogErr = errors.New("processing backlog: connection lost")
	rep.report(ctx)
	rep.report(ctx)
	if cs.writes() != 0 {
		t.Fatalf("writes on a failed backlog query = %d", cs.writes())
	}
	if s, _ := processorRow(t, admin); s != "error" {
		t.Fatalf("row = %q, want error kept", s)
	}
	// A failed stored-status read never writes ok either.
	cs.backlogErr = nil
	cs.statusErr = errors.New("health status processor: connection lost")
	rep.report(ctx)
	if cs.writes() != 0 {
		t.Fatalf("writes on a failed status read = %d", cs.writes())
	}
	if s, _ := processorRow(t, admin); s != "error" {
		t.Fatalf("row = %q, want error kept", s)
	}
	// Once the read works, the first ok clears it.
	cs.statusErr = nil
	rep.report(ctx)
	if cs.successes != 1 {
		t.Fatalf("success=%d after recovery, want 1", cs.successes)
	}
	if s, _ := processorRow(t, admin); s != "ok" {
		t.Fatalf("row = %q, want ok", s)
	}
}
