package notes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestLedgerCallSitesFailSettleAndSettleUnknown(t *testing.T) {
	admin := testutil.Store(t)
	_ = admin
	st := testutil.OpenRole(t, "context_notes", 2)
	lim := store.DefaultLedgerLimits()
	lg := &store.Ledger{Store: st, Limits: lim}
	ctx := context.Background()

	t.Run("success uses Settle", func(t *testing.T) {
		inner := &CostingEmbedder{Mode: "success", Inner: embed.Hash{}}
		w := &LedgerEmbedder{Inner: inner, Ledger: lg, Caller: "notes-sync", Model: "m", RunID: "s1", ReserveUSD: 0.0001}
		if _, err := w.Embed(ctx, []string{"hello"}); err != nil {
			t.Fatal(err)
		}
		if inner.Invoked != 1 || w.Settles != 1 || w.Fails != 0 || w.SettleUnknowns != 0 {
			t.Fatalf("invoked=%d settles=%d fails=%d unknown=%d", inner.Invoked, w.Settles, w.Fails, w.SettleUnknowns)
		}
		var state string
		var actual float64
		if err := st.Pool.QueryRow(ctx, `SELECT state, actual_usd FROM llm_spend WHERE run_id='s1'`).Scan(&state, &actual); err != nil {
			t.Fatal(err)
		}
		if state != "settled" || actual <= 0 {
			t.Fatalf("row state=%s actual=%v", state, actual)
		}
	})

	t.Run("never sent uses Fail", func(t *testing.T) {
		inner := &CostingEmbedder{Mode: "never"}
		w := &LedgerEmbedder{Inner: inner, Ledger: lg, Caller: "notes-sync", Model: "m", RunID: "s2", ReserveUSD: 0.0001}
		_, err := w.Embed(ctx, []string{"hello"})
		if !errors.Is(err, ErrNeverSent) {
			t.Fatalf("err=%v", err)
		}
		if inner.Invoked != 0 || w.Fails != 1 || w.Settles != 0 {
			t.Fatalf("invoked=%d fails=%d settles=%d", inner.Invoked, w.Fails, w.Settles)
		}
		var state string
		var actual float64
		if err := st.Pool.QueryRow(ctx, `SELECT state, actual_usd FROM llm_spend WHERE run_id='s2'`).Scan(&state, &actual); err != nil {
			t.Fatal(err)
		}
		if state != "failed" || actual != 0 {
			t.Fatalf("row state=%s actual=%v", state, actual)
		}
	})

	t.Run("timeout uses SettleUnknown", func(t *testing.T) {
		inner := &CostingEmbedder{Mode: "timeout"}
		w := &LedgerEmbedder{Inner: inner, Ledger: lg, Caller: "notes-sync", Model: "m", RunID: "s3", ReserveUSD: 0.0002}
		_, err := w.Embed(ctx, []string{"hello"})
		if !errors.Is(err, errTimeout) {
			t.Fatalf("err=%v", err)
		}
		if inner.Invoked != 1 || w.SettleUnknowns != 1 || w.Fails != 0 {
			t.Fatalf("invoked=%d unknown=%d fails=%d", inner.Invoked, w.SettleUnknowns, w.Fails)
		}
		var state string
		var actual, reserved float64
		if err := st.Pool.QueryRow(ctx, `SELECT state, actual_usd, reserved_usd FROM llm_spend WHERE run_id='s3'`).Scan(&state, &actual, &reserved); err != nil {
			t.Fatal(err)
		}
		if state != "settled" || actual < reserved {
			t.Fatalf("row state=%s actual=%v reserved=%v", state, actual, reserved)
		}
	})

	t.Run("5xx uses SettleUnknown", func(t *testing.T) {
		inner := &CostingEmbedder{Mode: "5xx"}
		w := &LedgerEmbedder{Inner: inner, Ledger: lg, Caller: "notes-sync", Model: "m", RunID: "s4", ReserveUSD: 0.0001}
		_, err := w.Embed(ctx, []string{"hello"})
		if !errors.Is(err, errFiveXX) {
			t.Fatalf("err=%v", err)
		}
		if w.SettleUnknowns != 1 || w.Fails != 0 {
			t.Fatalf("unknown=%d fails=%d", w.SettleUnknowns, w.Fails)
		}
	})
}

func TestShouldAuditAt0330London(t *testing.T) {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 11, 25, 0, 0, 0, 0, loc)
	if ShouldAudit(day.Add(3*time.Hour+29*time.Minute), time.Time{}) {
		t.Fatal("before 03:30 should not audit")
	}
	if !ShouldAudit(day.Add(3*time.Hour+30*time.Minute), time.Time{}) {
		t.Fatal("at 03:30 should audit")
	}
	already := day.Add(4 * time.Hour)
	if ShouldAudit(already, already) {
		t.Fatal("already audited today")
	}
}
