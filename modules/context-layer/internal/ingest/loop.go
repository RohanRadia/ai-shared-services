package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// MaxFallbackInterval is the longest allowed gap between claim attempts when
// no notification arrives.
const MaxFallbackInterval = time.Minute

// DefaultFallbackInterval is used when no interval is given.
const DefaultFallbackInterval = 30 * time.Second

// Run drains the queue once, then again on every wake and on every fallback
// tick, until ctx ends. A wake is only a hint: the claim is the same one the
// poll makes, so a lost notification delays work by at most the fallback
// interval, and an expired lease is picked up by the next tick. Errors are
// logged and the loop carries on. Drains are sequential, so the processor
// uses one pooled connection at a time. No source acknowledgement depends on
// this loop.
func (p *Processor) Run(ctx context.Context, wake <-chan struct{}, fallback time.Duration) error {
	rep := &backlogReporter{p: p}
	return runLoop(ctx, p.Drain, rep.report, wake, fallback)
}

// RetryBackoff is the wait after a drain that failed items or errored: 30s,
// then 60s, then 120s, staying at 120s until a drain is clean. A wake during
// the wait does not cut it short.
var RetryBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}

// DelayedAfter is how old the oldest unfinished row may get before the
// processor logs and sets source_health to delayed. PoisonAfter is when a row
// still unfinished counts as stuck and source_health goes to error. The raw
// row is never dropped.
const (
	DelayedAfter = 5 * time.Minute
	PoisonAfter  = 8 * time.Hour
)

// HealthSource is the source_health row the processor writes.
const HealthSource = "processor"

// ClampFallback returns the effective poll interval: the default when unset,
// never above MaxFallbackInterval.
func ClampFallback(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultFallbackInterval
	}
	return min(d, MaxFallbackInterval)
}

func runLoop(ctx context.Context, drain func(context.Context) (int, int, error), report func(context.Context), wake <-chan struct{}, fallback time.Duration) error {
	t := time.NewTicker(ClampFallback(fallback))
	defer t.Stop()
	failures := 0
	for {
		n, failed, err := drain(ctx)
		if n > 0 {
			slog.Info("processed", "count", n)
		}
		if err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
			slog.Error("process drain", "err", err)
		}
		if ctx.Err() != nil {
			return nil
		}
		if report != nil {
			report(ctx)
		}
		if err != nil || failed > 0 {
			d := RetryBackoff[min(failures, len(RetryBackoff)-1)]
			failures++
			slog.Warn("process backing off", "wait", d, "failed", failed)
			if sleepCtx(ctx, d) != nil {
				return nil
			}
			continue
		}
		failures = 0
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-t.C:
		}
	}
}

// backlogStore is the part of the store the backlog reporter uses, so tests
// can count writes and inject errors. *store.Store satisfies it.
type backlogStore interface {
	ProcessingBacklog(ctx context.Context, poison time.Duration) (store.Backlog, error)
	HealthStatus(ctx context.Context, source string) (string, bool, error)
	RecordSuccess(ctx context.Context, source string, landed int) error
	RecordFailure(ctx context.Context, source, message string) error
	RecordStatus(ctx context.Context, source, status, message string) error
}

// backlogReporter turns queue age into log lines and a source_health row. It
// writes only when the state changes. Counts and ages only, no row content.
//
// BUI-23: the first report after start seeds the last-written state from the
// stored row, so a stale error or delayed row left by an earlier process is
// cleared by the first ok. ok is written only after ProcessingBacklog
// succeeded and computed ok, and never when the stored status cannot be read.
type backlogReporter struct {
	p      *Processor
	st     backlogStore // nil means p.Store
	state  string
	seeded bool
}

func (r *backlogReporter) store() backlogStore {
	if r.st != nil {
		return r.st
	}
	return r.p.Store
}

func (r *backlogReporter) report(ctx context.Context) {
	st := r.store()
	b, err := st.ProcessingBacklog(ctx, PoisonAfter)
	if err != nil {
		slog.Error("processing backlog", "err", err)
		return
	}
	state := "ok"
	switch {
	case b.StuckForOver > 0:
		state = "stuck"
	case b.OldestAge > DelayedAfter:
		state = "delayed"
	}
	if !r.seeded && state == "ok" {
		status, found, serr := st.HealthStatus(ctx, HealthSource)
		if serr != nil {
			// Unknown stored state: never write ok on a guess. Seed again
			// on the next report.
			slog.Error("processor health read", "err", serr)
			return
		}
		r.seeded = true
		if !found || status == "ok" {
			r.state = "ok"
		} else {
			r.state = "stored_" + status // any non-ok: the ok below clears it
		}
	}
	r.seeded = true
	if state == r.state {
		return
	}
	r.state = state
	var herr error
	switch state {
	case "stuck":
		slog.Error("processing stuck", "items", b.StuckForOver, "older_than", PoisonAfter)
		herr = st.RecordFailure(ctx, HealthSource,
			fmt.Sprintf("%d raw items unprocessed for over %s; rows kept, retry or inspect", b.StuckForOver, PoisonAfter))
	case "delayed":
		slog.Warn("processing delayed", "oldest", b.OldestAge.Round(time.Second), "unfinished", b.Unfinished)
		herr = st.RecordStatus(ctx, HealthSource, "delayed",
			fmt.Sprintf("%d raw items unprocessed, oldest %s", b.Unfinished, b.OldestAge.Round(time.Minute)))
	default:
		herr = st.RecordSuccess(ctx, HealthSource, 0)
	}
	if herr != nil {
		slog.Error("record processor health", "err", herr)
		// Try again on the next drain: re-read the stored row first.
		r.state = ""
		r.seeded = false
	}
}
