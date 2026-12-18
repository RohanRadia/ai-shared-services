package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Reserve-before-call spend ledger (VL-01, Security Reviewer SA-006, vector-layer.md
// 7.8). A caller reserves the worst-case cost of a model call, makes the
// call only if Reserve returned an id, then Settles with the real cost,
// uses SettleUnknown for a timeout/5xx/unknown outcome at max(reserved, reported),
// or Fails only when the model was never invoked. A crash leaves state
// 'reserved', which still counts in full through COALESCE(actual_usd,
// reserved_usd). Every error path fails closed: no id, no call.

// GBPToUSD is the documented rate (£1 = US$1.30958). Ledger columns are USD;
// the caps below are written in GBP and converted with it.
const GBPToUSD = 1.30958

// usdScale is the 10^5 scale of llm_spend's numeric(10,5) columns.
const usdScale = 100000.0

// CeilUSD rounds a USD amount up to five decimal places so a positive
// reservation cannot store as 0 (numeric(10,5) would otherwise store
// $0.000004 as 0). Values already on the grid are left unchanged.
func CeilUSD(v float64) float64 {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return v
	}
	scaled := v * usdScale
	var out float64
	if math.Abs(scaled-math.Round(scaled)) < 1e-9 {
		out = math.Round(scaled) / usdScale
	} else {
		out = math.Ceil(scaled) / usdScale
	}
	// A positive amount must store as at least one numeric(10,5) unit.
	if out < 1/usdScale {
		return 1 / usdScale
	}
	return out
}

// ReservedUSDMax is the per-row upper bound on reserved_usd: one reservation
// cannot exceed the coded £10 monthly hard cap, converted at GBPToUSD.
// Enforced in Reserve and by the 018 CHECK.
var ReservedUSDMax = CeilUSD(CodedMonthHardGBP * GBPToUSD)

// usdRejected is true for NaN, Inf, and negatives. IEEE NaN fails v >= 0, but
// +Inf would pass a v > 0 check, so Infinity is excluded explicitly.
func usdRejected(v float64) bool {
	return !(v >= 0) || math.IsInf(v, 0)
}

// spendTotalsUnusable is true when a ledger total cannot be compared to a cap
// (NaN or Inf). A NULL scan is already an error in reserveOnce; this covers
// a NaN sum, which coalesce does not replace.
func spendTotalsUnusable(month, day, runEmbed float64) bool {
	return usdRejected(month) || usdRejected(day) || usdRejected(runEmbed)
}

// Spend purposes, as in the llm_spend CHECK.
const (
	PurposeEmbedDoc   = "embed_doc"
	PurposeEmbedQuery = "embed_query"
	PurposeJudge      = "judge"
)

// Cap names reported in llm_cap_hit.
const (
	CapRunEmbed     = "run_embed"
	CapRunJudge     = "run_judge_calls"
	CapDay          = "day"
	CapQueryDay     = "embed_query_day"
	CapMonthHard    = "month_hard"
	CapMonthSoft    = "month_soft"
	CapCorruptTotal = "totals_invalid"
	ledgerRetries   = 5
)

// ErrCapHit is returned (wrapped in *CapHitError) when a reservation would
// pass a blocking cap. No row is inserted. It is not an incident.
var ErrCapHit = errors.New("llm spend cap hit")

// CapHitError names the cap. It carries no note text, token or amount of a
// note.
type CapHitError struct{ Cap string }

func (e *CapHitError) Error() string   { return "llm spend cap hit: " + e.Cap }
func (e *CapHitError) Is(t error) bool { return t == ErrCapHit }

// LedgerLimits are the blocking caps and the soft target.
type LedgerLimits struct {
	RunEmbedGBP       float64 // L2: embed reservations per run
	RunJudgeCalls     int     // L2: judge calls per run
	DayGBP            float64 // L3: all purposes per UK day
	QueryPerCallerDay int     // L3: embed_query calls per caller per UK day
	MonthSoftGBP      float64 // L4: record only
	MonthHardGBP      float64 // L5: block everything
}

// DefaultLedgerLimits are the values in vector-layer.md 7.8.
func DefaultLedgerLimits() LedgerLimits {
	return LedgerLimits{
		RunEmbedGBP: 0.35, RunJudgeCalls: 90, DayGBP: 1.00,
		QueryPerCallerDay: 2000, MonthSoftGBP: 2.50, MonthHardGBP: CodedMonthHardGBP,
	}
}

// CodedMonthHardGBP is the L5 coded cutoff in GBP (vector-layer.md §7.8).
// NOTES_LLM_MONTHLY_GBP_CAP may only lower this value, never raise it.
const CodedMonthHardGBP = 10.00

// LedgerLimitsFromEnv applies NOTES_LLM_MONTHLY_GBP_CAP to the defaults.
// The env var can only LOWER the coded £10 cutoff. Unset, invalid, non-positive,
// NaN, Inf, or a value above £10 all fall back to CodedMonthHardGBP (the
// existing style: keep the default, no error). The project £35 billing hard
// stop is likewise only-lower-by-env (BILLING_CAP_HARD_STOP_GBP) in the
// billing-cap function and the Terraform variable billing_cap_hard_stop_gbp.
func LedgerLimitsFromEnv() LedgerLimits {
	l := DefaultLedgerLimits()
	l.MonthHardGBP = CodedMonthHardGBP
	raw := os.Getenv("NOTES_LLM_MONTHLY_GBP_CAP")
	if raw == "" {
		return l
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > CodedMonthHardGBP {
		return l
	}
	l.MonthHardGBP = v
	return l
}

// Ledger reserves and settles spend through the store's pool (context_notes
// for embed_doc and judge, context_mcp for embed_query).
type Ledger struct {
	Store  *Store
	Limits LedgerLimits
}

// NewLedger returns a ledger with LedgerLimitsFromEnv.
func NewLedger(s *Store) *Ledger { return &Ledger{Store: s, Limits: LedgerLimitsFromEnv()} }

const ledgerTotals = `
WITH b AS (
  SELECT (date_trunc('day',   now() AT TIME ZONE 'Europe/London') AT TIME ZONE 'Europe/London') AS day_start,
         (date_trunc('month', now() AT TIME ZONE 'Europe/London') AT TIME ZONE 'Europe/London') AS month_start
)
SELECT
  coalesce(sum(coalesce(l.actual_usd, l.reserved_usd)) FILTER (WHERE l.at >= b.month_start), 0)::float8,
  coalesce(sum(coalesce(l.actual_usd, l.reserved_usd)) FILTER (WHERE l.at >= b.day_start), 0)::float8,
  coalesce(sum(coalesce(l.actual_usd, l.reserved_usd)) FILTER (WHERE $1::text <> '' AND l.run_id = $1 AND l.purpose = 'embed_doc'), 0)::float8,
  count(*) FILTER (WHERE $1::text <> '' AND l.run_id = $1 AND l.purpose = 'judge'),
  count(*) FILTER (WHERE l.purpose = 'embed_query' AND l.caller = $2 AND l.at >= b.day_start)
FROM llm_spend l, b
WHERE l.at >= b.month_start OR ($1::text <> '' AND l.run_id = $1)`

// Reserve checks every cap and, only if all pass, inserts a 'reserved' row
// and returns its id. The checks and the insert share one SERIALIZABLE
// transaction (retried on a serialization failure). A cap hit returns
// *CapHitError (errors.Is(err, ErrCapHit)) and inserts nothing. Any other
// error, including an unreachable database, also returns no id.
func (l *Ledger) Reserve(ctx context.Context, purpose, caller, model, runID string, reservedUSD float64) (int64, error) {
	switch purpose {
	case PurposeEmbedDoc, PurposeEmbedQuery, PurposeJudge:
	default:
		return 0, fmt.Errorf("llm ledger: unknown purpose %q", purpose)
	}
	if caller == "" || model == "" {
		return 0, errors.New("llm ledger: caller and model are required")
	}
	if usdRejected(reservedUSD) || !(reservedUSD > 0) {
		return 0, errors.New("llm ledger: reservation must be a finite positive amount")
	}
	reservedUSD = CeilUSD(reservedUSD)
	if reservedUSD > ReservedUSDMax {
		return 0, fmt.Errorf("llm ledger: reservation %g exceeds per-row maximum %g", reservedUSD, ReservedUSDMax)
	}
	var lastErr error
	for attempt := 0; attempt < ledgerRetries; attempt++ {
		id, capName, err := l.reserveOnce(ctx, purpose, caller, model, runID, reservedUSD)
		if err == nil && capName == "" {
			return id, nil
		}
		if err == nil {
			l.recordCapHit(ctx, purpose, caller, capName)
			return 0, &CapHitError{Cap: capName}
		}
		lastErr = err
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "40001" || ctx.Err() != nil {
			break
		}
	}
	return 0, fmt.Errorf("llm ledger unavailable: %w", lastErr)
}

func (l *Ledger) reserveOnce(ctx context.Context, purpose, caller, model, runID string, usd float64) (int64, string, error) {
	tx, err := l.Store.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var month, day, runEmbed float64
	var runJudge, queryToday int
	if err := tx.QueryRow(ctx, ledgerTotals, runID, caller).Scan(&month, &day, &runEmbed, &runJudge, &queryToday); err != nil {
		return 0, "", err
	}
	if spendTotalsUnusable(month, day, runEmbed) {
		return 0, CapCorruptTotal, nil
	}
	lim := l.Limits
	switch {
	case month+usd > lim.MonthHardGBP*GBPToUSD:
		return 0, CapMonthHard, nil
	case day+usd > lim.DayGBP*GBPToUSD:
		return 0, CapDay, nil
	case purpose == PurposeEmbedDoc && runID != "" && runEmbed+usd > lim.RunEmbedGBP*GBPToUSD:
		return 0, CapRunEmbed, nil
	case purpose == PurposeJudge && runID != "" && runJudge+1 > lim.RunJudgeCalls:
		return 0, CapRunJudge, nil
	case purpose == PurposeEmbedQuery && queryToday+1 > lim.QueryPerCallerDay:
		return 0, CapQueryDay, nil
	}
	var run any
	if runID != "" {
		run = runID
	}
	var id int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO llm_spend (purpose, caller, model, run_id, reserved_usd, state)
		VALUES ($1, $2, $3, $4, $5, 'reserved') RETURNING id`,
		purpose, caller, model, run, usd).Scan(&id); err != nil {
		return 0, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, "", err
	}
	if month+usd > lim.MonthSoftGBP*GBPToUSD {
		// L4 is a record, never a block.
		slog.Info("llm_soft_cap_exceeded", "purpose", purpose, "caller", caller, "cap", CapMonthSoft)
		_, _ = l.Store.Pool.Exec(context.WithoutCancel(ctx), `SELECT record_llm_cap_hit($1)`, CapMonthSoft)
	}
	return id, "", nil
}

// recordCapHit logs llm_cap_hit and stamps source_health 'llm_spend' without
// changing its status (a cap hit is the control working, not an incident).
// Neither the log line nor the row carries note text or tokens.
func (l *Ledger) recordCapHit(ctx context.Context, purpose, caller, capName string) {
	slog.Warn("llm_cap_hit", "purpose", purpose, "caller", caller, "cap", capName)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := l.Store.Pool.Exec(rctx, `SELECT record_llm_cap_hit($1)`, capName); err != nil {
		slog.Error("llm_cap_hit record failed", "cap", capName, "err", err)
	}
}

// ErrNotReserved means Settle or Fail found no open reservation with that id.
var ErrNotReserved = errors.New("llm spend: no open reservation")

// Settle records the known real cost of a reserved call. The actual may be
// lower than the reservation. Callers that only have a timeout, 5xx, or
// otherwise unknown outcome must use SettleUnknown, which never under-counts.
func (l *Ledger) Settle(ctx context.Context, id int64, actualUSD float64) error {
	return l.settle(ctx, id, actualUSD, false)
}

// SettleUnknown records the cost of a reserved call whose outcome is
// uncertain (timeout, 5xx, or otherwise unknown). The stored actual is
// max(reserved_usd, reportedUSD) so the row cannot under-count.
// Callers that know the model was never invoked must use Fail instead.
func (l *Ledger) SettleUnknown(ctx context.Context, id int64, reportedUSD float64) error {
	return l.settle(ctx, id, reportedUSD, true)
}

func (l *Ledger) settle(ctx context.Context, id int64, amount float64, atLeastReserved bool) error {
	if usdRejected(amount) {
		return errors.New("llm ledger: actual cost must be a finite non-negative amount")
	}
	q := `UPDATE llm_spend SET actual_usd = $2, state = 'settled' WHERE id = $1 AND state = 'reserved'`
	if atLeastReserved {
		q = `UPDATE llm_spend SET actual_usd = GREATEST(reserved_usd, $2), state = 'settled' WHERE id = $1 AND state = 'reserved'`
	}
	tag, err := l.Store.Pool.Exec(ctx, q, id, amount)
	if err != nil {
		return fmt.Errorf("llm settle %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotReserved
	}
	return nil
}

// Fail releases a reservation only when the model was never invoked. It sets
// actual_usd = 0 so the reservation stops counting. Callers must not call Fail
// after invoking the model, or when the outcome is unknown: those rows must
// stay reserved (crash / in-flight) or be settled at the real or worst-case
// cost, and COALESCE(actual_usd, reserved_usd) keeps counting them in full.
// Fail is a no-op (ErrNotReserved) on a settled or already-failed row, so it
// cannot zero an invoked call that has already been settled.
func (l *Ledger) Fail(ctx context.Context, id int64) error {
	tag, err := l.Store.Pool.Exec(ctx,
		`UPDATE llm_spend SET actual_usd = 0, state = 'failed' WHERE id = $1 AND state = 'reserved'`, id)
	if err != nil {
		return fmt.Errorf("llm fail %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotReserved
	}
	return nil
}

// EmbedQueriesToday returns how many embed_query ledger rows this caller
// already has for the current UK day. Used by search_notes to honour the
// per-client daily ceiling without reserving spend on the hash path.
func (s *Store) EmbedQueriesToday(ctx context.Context, caller string) (int, error) {
	if caller == "" {
		return 0, nil
	}
	var n int
	err := s.Pool.QueryRow(ctx, `
		SELECT count(*) FROM llm_spend
		WHERE purpose = 'embed_query' AND caller = $1
		  AND at >= (date_trunc('day', timezone('Europe/London', now())) AT TIME ZONE 'Europe/London')
	`, caller).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("embed queries today: %w", err)
	}
	return n, nil
}
