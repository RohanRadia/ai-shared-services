package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
)

// Normalizer turns a landed payload into a document and the identities it mentions.
type Normalizer interface {
	Normalize(payload json.RawMessage) (store.Document, []store.Identity, error)
}

// Processor drains raw_items. A failure releases the row for a later attempt.
// A crash after Claim and before Finish leaves the row in `processing`; the
// next claim reclaims it once the lease expires.
type Processor struct {
	Store       *store.Store
	Embedder    embed.Embedder
	Normalizers map[string]Normalizer
	Lease       time.Duration
	MaxAttempts int
	Batch       int

	// RatePerMinute caps how many items are processed in any rolling minute.
	// Zero means no cap (the CLI jobs); the worker sets the operator's value
	// (worker.RateGate: VM metadata context-processor-rate, else
	// DefaultRatePerMinute).
	RatePerMinute int

	// DeferRetries makes Drain return after a batch that had failures instead
	// of re-claiming the failed rows at once, so the caller's backoff spaces
	// the retries. The worker sets it.
	DeferRetries bool

	// Test hooks. Nil means the real clock.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	window []time.Time // start times of the last RatePerMinute items
}

// DefaultRatePerMinute is the conservative fallback cap on process calls per
// minute, used when no valid operator value is configured. Terraform sets the
// live value (var.processor_rate_per_minute, default 120); see
// docs/RUNBOOK.md "Processor rate".
const DefaultRatePerMinute = 20

// MaxRatePerMinute is the highest rate a configuration may ask for; anything
// above falls back to DefaultRatePerMinute. The drain is one serial loop on a
// single connection of a pool of 2. Each item is a normalise, a local hash
// embed and one transaction of about ten statements, which includes an HNSW
// insert on a db-f1-micro (shared core, 614 MB). Even if a cold, large index
// pushes an item to 200 ms, one loop manages 300 a minute, so that is the
// most it can be asked for before the throttle stops being the limit and the
// backfill competes with MCP reads and the bridge for the 25 connections.
const MaxRatePerMinute = 300

// Once processes until the queue is empty or ctx is cancelled.
// It returns how many items were finished.
func (p *Processor) Once(ctx context.Context) (int, error) {
	done, _, err := p.Drain(ctx)
	return done, err
}

// Drain is Once that also reports how many items failed, so the worker loop
// can back off. Logs carry the row id, never the source id (a WhatsApp source
// id holds a JID) and never any payload text.
func (p *Processor) Drain(ctx context.Context) (done, failed int, err error) {
	for {
		if ctx.Err() != nil {
			return done, failed, ctx.Err()
		}
		claimed, err := p.Store.Claim(ctx, p.batch(), p.lease(), p.maxAttempts())
		if err != nil {
			return done, failed, err
		}
		if len(claimed) == 0 {
			return done, failed, nil
		}
		for _, item := range claimed {
			if err := p.throttle(ctx); err != nil {
				// Shutting down. The claimed rows stay processing and the
				// next claim takes them once the lease runs out.
				return done, failed, err
			}
			if err := p.one(ctx, item); err != nil {
				if errors.Is(err, store.ErrLostClaim) {
					slog.Warn("lost processing claim", "source", item.Source, "row", item.ID)
					continue
				}
				failed++
				slog.Error("process failed", "source", item.Source, "row", item.ID, "attempt", item.Attempts, "err", err)
				if ferr := p.Store.Fail(ctx, item, err); ferr != nil {
					slog.Error("record process failure", "err", ferr)
				}
				continue
			}
			done++
		}
		if failed > 0 && p.DeferRetries {
			// Leave the retry to the loop's backoff instead of re-claiming
			// the failed rows straight away.
			return done, failed, nil
		}
	}
}

// throttle blocks until one more item fits in the rolling minute.
func (p *Processor) throttle(ctx context.Context) error {
	if p.RatePerMinute <= 0 {
		return nil
	}
	now, sleep := p.now, p.sleep
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	for {
		t := now()
		keep := p.window[:0]
		for _, w := range p.window {
			if t.Sub(w) < time.Minute {
				keep = append(keep, w)
			}
		}
		p.window = keep
		if len(p.window) < p.RatePerMinute {
			p.window = append(p.window, t)
			return nil
		}
		if err := sleep(ctx, time.Minute-t.Sub(p.window[0])); err != nil {
			return err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (p *Processor) one(ctx context.Context, item store.Claimed) error {
	norm, ok := p.Normalizers[item.Source]
	if !ok {
		return fmt.Errorf("no normalizer for source %q", item.Source)
	}
	doc, ids, err := norm.Normalize(item.Payload)
	if errors.Is(err, store.ErrNoDocument) {
		// An echoed reaction or an approval preview: done, no document. The
		// outbox row was already linked to the raw row at landing.
		return p.Store.FinishNoDocument(ctx, item)
	}
	if err != nil {
		return err
	}
	if p.Embedder != nil {
		text := doc.Title
		if doc.Body != "" {
			if text != "" {
				text += "\n"
			}
			text += doc.Body
		}
		vecs, err := p.Embedder.Embed(ctx, []string{text})
		if err != nil {
			return fmt.Errorf("embed: %w", err)
		}
		if len(vecs) != 1 || len(vecs[0]) != embed.Dimensions {
			return fmt.Errorf("embed: got %d vectors", len(vecs))
		}
		doc.Embedding = vecs[0]
	}
	if err := p.Store.Finish(ctx, item, doc, ids); err != nil {
		return err
	}
	linkOutboxDocument(ctx, p.Store, item)
	return nil
}

func (p *Processor) lease() time.Duration {
	if p.Lease <= 0 {
		return 5 * time.Minute
	}
	return p.Lease
}

func (p *Processor) maxAttempts() int {
	if p.MaxAttempts <= 0 {
		return 8
	}
	return p.MaxAttempts
}

func (p *Processor) batch() int {
	if p.Batch <= 0 {
		return 20
	}
	return p.Batch
}
