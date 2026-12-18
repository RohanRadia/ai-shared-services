package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
)

// SyncChannel is the NOTIFY channel the sync_requests trigger fires. Its
// payload is empty and is ignored here even when a forged one arrives.
const SyncChannel = "sync_request"

const (
	// SyncPoll is the fallback poll when no notification arrives.
	SyncPoll = 30 * time.Second
	// SyncMinGap is the least time between two manual deltas for a source.
	SyncMinGap = 30 * time.Second
	// SyncStuckAfter closes rows a dead worker left running.
	SyncStuckAfter = 10 * time.Minute
)

// Delta is the parameter-free pull for one source: the same thing the timer
// would run. It returns the count of newly landed items. Nothing from a
// sync_requests row or a notification is passed in.
type Delta func(ctx context.Context) (int, error)

// SyncSerial serialises deltas per source and enforces the manual spacing.
// Brief 05's 5-minute poller should share one value with the sync-now task so
// the two never pull the same source at once.
type SyncSerial struct {
	mu   sync.Mutex
	srcs map[string]*serialSource
	now  func() time.Time
}

type serialSource struct {
	run  sync.Mutex
	last time.Time // end of the last manual delta
	raw  Delta     // shared delta, guarded by SyncSerial.mu
}

// NewSyncSerial returns an empty SyncSerial.
func NewSyncSerial() *SyncSerial {
	return &SyncSerial{srcs: map[string]*serialSource{}, now: time.Now}
}

func (s *SyncSerial) src(name string) *serialSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.srcs[name]
	if v == nil {
		v = &serialSource{}
		s.srcs[name] = v
	}
	return v
}

// Lock blocks until no other delta runs for source. Use it from timers.
func (s *SyncSerial) Lock(source string) (unlock func()) {
	v := s.src(source)
	v.run.Lock()
	return v.run.Unlock
}

// Share registers raw as the delta for source and returns a variant that holds
// the per-source lock, for a loop (the IMAP IDLE task) that is not itself
// guarded. sync_now runs raw under its own TryLock via SharedDelta, so both
// paths use one function, one checkpoint and one lock.
func (s *SyncSerial) Share(source string, raw Delta) Delta {
	v := s.src(source)
	s.mu.Lock()
	v.raw = raw
	s.mu.Unlock()
	return func(ctx context.Context) (int, error) {
		unlock := s.Lock(source)
		defer unlock()
		return raw(ctx)
	}
}

// Unshare removes a delta registered by Share.
func (s *SyncSerial) Unshare(source string) {
	v := s.src(source)
	s.mu.Lock()
	v.raw = nil
	s.mu.Unlock()
}

// SharedDelta returns a Delta that runs whatever Share registered for source,
// without taking the lock (the caller holds it). Before anything is
// registered it fails with ingest.ErrNotConfigured.
func (s *SyncSerial) SharedDelta(source string) Delta {
	return func(ctx context.Context) (int, error) {
		v := s.src(source)
		s.mu.Lock()
		raw := v.raw
		s.mu.Unlock()
		if raw == nil {
			return 0, ingest.ErrNotConfigured
		}
		return raw(ctx)
	}
}

// SyncNow consumes sync_requests on the VM with the writer role.
type SyncNow struct {
	Store  *store.Store
	Deltas map[string]Delta // keyed by sync_requests.source
	Serial *SyncSerial
	// Poll and MinGap default to SyncPoll and SyncMinGap.
	Poll   time.Duration
	MinGap time.Duration
}

// Run LISTENs for hints and polls, until ctx ends or the listener fails.
// A failure is returned so the supervisor restarts the task with a new pool.
func (n *SyncNow) Run(ctx context.Context) error {
	if n.Serial == nil {
		n.Serial = NewSyncSerial()
	}
	poll := n.Poll
	if poll <= 0 {
		poll = SyncPoll
	}
	hint := make(chan struct{}, 1)
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lerr := make(chan error, 1)
	go func() {
		lerr <- n.Store.Listen(lctx, SyncChannel, func() {
			select {
			case hint <- struct{}{}:
			default: // a pending hint already covers this one
			}
		})
	}()
	t := time.NewTicker(poll)
	defer t.Stop()
	// Catch rows inserted while this task was down.
	n.Drain(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-lerr:
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("sync-now listen: %w", err)
		case <-hint:
		case <-t.C:
		}
		n.Drain(ctx)
	}
}

// Drain re-reads the table and handles every pending row it can claim.
func (n *SyncNow) Drain(ctx context.Context) {
	if _, err := n.Store.ReapStuckSyncRequests(ctx, SyncStuckAfter); err != nil && ctx.Err() == nil {
		slog.Error("sync-now reap failed", "err", err)
	}
	for ctx.Err() == nil {
		req, ok, err := n.Store.ClaimSyncRequest(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("sync-now claim failed", "err", err)
			}
			return
		}
		if !ok {
			return
		}
		n.handle(ctx, req)
	}
}

func (n *SyncNow) handle(ctx context.Context, req store.SyncRequest) {
	status, code, items := n.run(ctx, req.Source)
	// Finish with a fresh context: a SIGTERM during the delta must still close
	// the row rather than leave it running until the reaper.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := n.Store.FinishSyncRequest(fctx, req.ID, status, code, items); err != nil {
		slog.Error("sync-now finish failed", "request_id", req.ID, "err", err)
		return
	}
	slog.Info("sync-now handled", "request_id", req.ID, "source", req.Source, "result", code, "items_new", items)
}

// run executes at most one delta and maps its outcome to (status, result_code,
// items_new). Only req.Source, already constrained by the table CHECK, picks
// the handler; an unknown value finishes as source_error.
func (n *SyncNow) run(ctx context.Context, source string) (string, string, int) {
	delta, ok := n.Deltas[source]
	if !ok {
		// notes and reconcile are valid sources with no worker task until
		// VL-02. Say so rather than report a source error.
		if source == "notes" || source == "reconcile" {
			return "failed", "unsupported", 0
		}
		return "failed", "source_error", 0
	}
	gap := n.MinGap
	if gap <= 0 {
		gap = SyncMinGap
	}
	v := n.Serial.src(source)
	if !v.run.TryLock() {
		return "failed", "busy", 0
	}
	defer v.run.Unlock()
	if !v.last.IsZero() && n.Serial.now().Sub(v.last) < gap {
		return "done", "no_change", 0
	}
	landed, err := delta(ctx)
	v.last = n.Serial.now()
	switch {
	case errors.Is(err, ingest.ErrNotConfigured):
		return "failed", "unsupported", 0
	case err != nil:
		return "failed", "source_error", 0
	case landed > 0:
		return "done", "ok", landed
	}
	return "done", "no_change", 0
}

// DeltaFor adapts an ingest puller to a Delta using the shared runner.
func DeltaFor(r *ingest.Runner, p ingest.Puller) Delta {
	return func(ctx context.Context) (int, error) { return r.RunCounted(ctx, p) }
}
