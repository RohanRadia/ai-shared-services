package notes

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
)

// ErrNeverSent means the model was not invoked. The ledger wrapper Fails
// the reservation instead of settling it.
var ErrNeverSent = errors.New("notes: model was never sent")

// LedgerEmbedder wraps an embedder with reserve-before-call. Hash embedders
// should not use this wrapper (no model is invoked). A cap hit or a reserve
// failure does not call the inner embedder: the corresponding slot is a nil
// vector (stored as embedding=NULL).
type LedgerEmbedder struct {
	Inner      embed.Embedder
	Ledger     *store.Ledger
	Caller     string
	Model      string
	RunID      string
	Purpose    string
	ReserveUSD float64
	// Disabled is set per cycle when the kill switch is on (env or secret).
	Disabled bool

	Reserves       int
	Settles        int
	SettleUnknowns int
	Fails          int
	Calls          int
	CapHits        int
	Skipped        int
	// ReserveAttempts counts every Ledger.Reserve call, including the ones
	// refused by a cap (BUI-23: tests bound it after a cap hit).
	ReserveAttempts int

	// capErr is the cycle latch (BUI-23 / SA-RPT-110 AC-A). It is set the
	// first time a reservation is refused by a cap or embedding is disabled;
	// while set, embedOne returns it at once and never calls Reserve or the
	// inner embedder. The indexer clears it at the start of every cycle
	// (ResetCap via applyLedgerCycleState), so it is never sticky.
	capErr  error
	capName string
}

// CapHit reports whether a cap hit or the disable switch has latched this
// embedder for the rest of the cycle.
func (e *LedgerEmbedder) CapHit() bool { return e != nil && e.capErr != nil }

// CapName is the latched cap ("run_embed", "day", ..., or "disabled"); empty
// when not latched. It is a fixed label, never note text or a token.
func (e *LedgerEmbedder) CapName() string {
	if e == nil {
		return ""
	}
	return e.capName
}

// ResetCap clears the cycle latch. Only the start of a cycle calls it.
func (e *LedgerEmbedder) ResetCap() {
	if e == nil {
		return
	}
	e.capErr = nil
	e.capName = ""
}

// latch records the first cap or disable error of the cycle.
func (e *LedgerEmbedder) latch(err error) {
	if e.capErr != nil {
		return
	}
	e.capErr = err
	var ce *store.CapHitError
	switch {
	case errors.As(err, &ce) && ce.Cap != "":
		e.capName = ce.Cap
	case errors.Is(err, ErrEmbeddingDisabled):
		e.capName = "disabled"
	default:
		e.capName = "cap"
	}
}

// ForCaller returns a shallow copy with Caller set. The inner embedder and
// ledger are shared; this is safe for a single request on a server.
func (e *LedgerEmbedder) ForCaller(caller string) *LedgerEmbedder {
	if e == nil {
		return nil
	}
	c := *e
	c.Caller = caller
	// A per-request copy starts unlatched; it never inherits a latch.
	c.capErr = nil
	c.capName = ""
	return &c
}

func (e *LedgerEmbedder) Dimensions() int {
	if e.Inner != nil {
		return e.Inner.Dimensions()
	}
	return embed.Dimensions
}

// Embed reserves, then calls the inner embedder, one text at a time, and
// settles with the contract: Fail only when the model was never sent;
// SettleUnknown for timeout/5xx/unknown; Settle for a known actual.
func (e *LedgerEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec, err := e.embedOne(ctx, text)
		if err != nil {
			// A cap hit stores a nil vector and continues (FF-VL-18). Any
			// other error stops the batch so the file can go to notes_pending
			// if the caller chooses; already-settled items in this batch stay.
			if errors.Is(err, store.ErrCapHit) || errors.Is(err, ErrEmbeddingDisabled) {
				e.CapHits++
				e.Skipped++
				continue
			}
			return out, err
		}
		out[i] = vec
	}
	return out, nil
}

// ErrEmbeddingDisabled means the infra kill path (or NOTES_EMBEDDING_DISABLED)
// has turned Vertex/costed embedding off. Callers treat it like a cap hit:
// keep the text, store embedding=NULL, and do not reserve.
var ErrEmbeddingDisabled = errors.New("notes: embedding disabled")

// EmbeddingDisabled reports NOTES_EMBEDDING_DISABLED (and, at runtime, the
// notes-embedding-disabled secret is expected to be surfaced as that env by
// the worker or a future reader).
func EmbeddingDisabled(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch strings.ToLower(strings.TrimSpace(getenv("NOTES_EMBEDDING_DISABLED"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (e *LedgerEmbedder) embedOne(ctx context.Context, text string) ([]float32, error) {
	// Defence in depth (AC-A 5): once latched, no Reserve and no inner call
	// for the rest of the cycle, even if a caller forgets to stop.
	if e.capErr != nil {
		return nil, e.capErr
	}
	if e.Disabled || EmbeddingDisabled(nil) {
		e.latch(ErrEmbeddingDisabled)
		return nil, ErrEmbeddingDisabled
	}
	if e.Ledger == nil {
		return nil, errors.New("notes: ledger embedder has no ledger")
	}
	usd := e.ReserveUSD
	if usd <= 0 {
		usd = 0.00001
	}
	caller, model, run := e.Caller, e.Model, e.RunID
	if caller == "" {
		caller = "notes-sync"
	}
	if model == "" {
		model = "test-embedder"
	}
	purpose := e.Purpose
	if purpose == "" {
		purpose = store.PurposeEmbedDoc
	}
	e.ReserveAttempts++
	id, err := e.Ledger.Reserve(ctx, purpose, caller, model, run, usd)
	if err != nil {
		if errors.Is(err, store.ErrCapHit) {
			e.latch(err)
		}
		return nil, err
	}
	e.Reserves++
	// The model has not been invoked yet. A cancelled context here is Fail.
	if ctx.Err() != nil {
		e.Fails++
		_ = e.Ledger.Fail(context.WithoutCancel(ctx), id)
		return nil, ctx.Err()
	}
	if e.Inner == nil {
		e.Fails++
		_ = e.Ledger.Fail(context.WithoutCancel(ctx), id)
		return nil, ErrNeverSent
	}
	e.Calls++
	vecs, callErr := e.Inner.Embed(ctx, []string{text})
	if callErr == nil {
		e.Settles++
		if err := e.Ledger.Settle(context.WithoutCancel(ctx), id, usd); err != nil {
			return nil, err
		}
		if len(vecs) == 0 {
			return nil, nil
		}
		return vecs[0], nil
	}
	return nil, e.settleCallError(ctx, id, callErr)
}

func (e *LedgerEmbedder) settleCallError(ctx context.Context, id int64, callErr error) error {
	switch {
	case errors.Is(callErr, ErrNeverSent) || errors.Is(callErr, embed.ErrNeverSent):
		e.Fails++
		_ = e.Ledger.Fail(context.WithoutCancel(ctx), id)
	case isTimeoutOrUnknown(callErr):
		e.SettleUnknowns++
		_ = e.Ledger.SettleUnknown(context.WithoutCancel(ctx), id, 0)
	default:
		// An unexpected but known failure after the call was made: do not
		// Fail (that would claim the model was never sent). Count at least
		// the reservation.
		e.SettleUnknowns++
		_ = e.Ledger.SettleUnknown(context.WithoutCancel(ctx), id, 0)
	}
	return callErr
}

func isTimeoutOrUnknown(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var se *StatusError
	if errors.As(err, &se) && (se.Status >= 500 || se.Status == 0 || se.Status == 429) {
		return true
	}
	var es *embed.StatusError
	if errors.As(err, &es) && (es.Status >= 500 || es.Status == 0 || es.Status == 429) {
		return true
	}
	if errors.Is(err, errTimeout) || errors.Is(err, errFiveXX) || errors.Is(err, errUnknown) {
		return true
	}
	return false
}

// Security Reviewer errors used by the test costing embedder.
var (
	errTimeout = errors.New("notes: embed timeout")
	errFiveXX  = errors.New("notes: embed 5xx")
	errUnknown = errors.New("notes: embed unknown")
)

// CostingEmbedder is a test-only embedder that can succeed, time out, return
// 5xx, return unknown, or refuse to send. Production never uses it.
type CostingEmbedder struct {
	Mode    string // success, timeout, 5xx, unknown, never
	Invoked int
	Inner   embed.Embedder
}

func (c *CostingEmbedder) Dimensions() int { return embed.Dimensions }

func (c *CostingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if c.Mode == "never" {
		return nil, ErrNeverSent
	}
	c.Invoked++
	switch c.Mode {
	case "timeout":
		return nil, errTimeout
	case "5xx":
		return nil, errFiveXX
	case "unknown":
		return nil, errUnknown
	default:
		inner := c.Inner
		if inner == nil {
			inner = embed.Hash{}
		}
		return inner.Embed(ctx, texts)
	}
}

// CountingEmbedder counts Embed calls for FF-VL-03.
type CountingEmbedder struct {
	Inner embed.Embedder
	Calls int
	Texts int
}

func (c *CountingEmbedder) Dimensions() int {
	if c.Inner != nil {
		return c.Inner.Dimensions()
	}
	return embed.Dimensions
}

func (c *CountingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	c.Calls++
	c.Texts += len(texts)
	inner := c.Inner
	if inner == nil {
		inner = embed.Hash{}
	}
	return inner.Embed(ctx, texts)
}

var _ embed.Embedder = (*LedgerEmbedder)(nil)
var _ embed.Embedder = (*CostingEmbedder)(nil)
var _ embed.Embedder = (*CountingEmbedder)(nil)
