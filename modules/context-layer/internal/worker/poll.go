package worker

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
)

// PollEvery is the CalDAV/CardDAV poll interval (Option C brief 05).
const PollEvery = 5 * time.Minute

// Poller runs one source's delta on a timer. The delta is the same function
// sync_now runs: Run registers it with the SyncSerial, so the timer takes the
// per-source lock and sync_now reaches it through SharedDelta. Nothing about a
// source is pulled by two paths at once, and both share one checkpoint.
type Poller struct {
	Source string
	Serial *SyncSerial
	Delta  Delta
	Every  time.Duration // defaults to PollEvery
}

// Run polls immediately, then every Every, until ctx ends. A failed poll is
// logged (counts and the error text only) and retried on the next tick: the
// checkpoint did not move, so nothing is lost.
func (p *Poller) Run(ctx context.Context) error {
	every := p.Every
	if every <= 0 {
		every = PollEvery
	}
	locked := p.Serial.Share(p.Source, p.Delta)
	defer p.Serial.Unshare(p.Source)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		n, err := locked(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, ingest.ErrNotConfigured):
			slog.Info("poll skipped: source not configured", "source", p.Source)
		case err != nil:
			slog.Error("poll failed", "source", p.Source, "err", err)
		case n > 0:
			slog.Info("poll landed", "source", p.Source, "items_new", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}
