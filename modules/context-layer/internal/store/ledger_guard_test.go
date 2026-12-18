package store_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// C1 (SA-RPT-20261124-12): context_mcp cannot rewrite a reservation, back-date
// at, reopen a settled row, store a negative actual, or insert a settled or
// back-dated row. These attempts must fail even for columns the role can
// UPDATE (actual_usd, state); dropping llm_spend_guard must fail this test.
func TestVL01LlmSpendGuardRejectsMcpTampering(t *testing.T) {
	admin := testutil.Store(t)
	mcp := openRole(t, baseURL(), "context_mcp", "context_mcp")
	ctx := context.Background()

	var id int64
	if err := mcp.Pool.QueryRow(ctx, `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state)
		VALUES ('embed_query', 'c', 'm', 0.01, 'reserved') RETURNING id`).Scan(&id); err != nil {
		t.Fatalf("seed reserved: %v", err)
	}

	mustFail := func(name, q string, args ...any) {
		t.Helper()
		if _, err := mcp.Pool.Exec(ctx, q, args...); err == nil {
			t.Errorf("%s: succeeded, want denial or trigger error", name)
		}
	}
	mustFail("rewrite reserved to 0",
		`UPDATE llm_spend SET reserved_usd = 0 WHERE id = $1`, id)
	mustFail("back-date at",
		`UPDATE llm_spend SET at = now() - interval '1 day' WHERE id = $1`, id)
	mustFail("negative actual",
		`UPDATE llm_spend SET actual_usd = -0.01, state = 'settled' WHERE id = $1`, id)
	mustFail("insert settled",
		`INSERT INTO llm_spend (purpose, caller, model, reserved_usd, actual_usd, state)
		 VALUES ('embed_query', 'c', 'm', 0.01, 0.01, 'settled')`)
	mustFail("insert back-dated",
		`INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state, at)
		 VALUES ('embed_query', 'c', 'm', 0.01, 'reserved', now() - interval '2 minutes')`)

	if _, err := mcp.Pool.Exec(ctx, `UPDATE llm_spend SET actual_usd = 0.005, state = 'settled' WHERE id = $1`, id); err != nil {
		t.Fatalf("legitimate settle: %v", err)
	}
	mustFail("settled → reserved",
		`UPDATE llm_spend SET state = 'reserved' WHERE id = $1`, id)

	var actual float64
	var state string
	if err := admin.Pool.QueryRow(ctx, `SELECT actual_usd, state FROM llm_spend WHERE id = $1`, id).Scan(&actual, &state); err != nil {
		t.Fatal(err)
	}
	if actual != 0.005 || state != "settled" {
		t.Fatalf("after failed reopen: actual=%v state=%q, want 0.005 settled", actual, state)
	}

	// Column grants: frozen columns are not updatable; actual_usd and state are.
	for _, col := range []string{"id", "at", "purpose", "caller", "model", "run_id", "reserved_usd"} {
		var ok bool
		if err := admin.Pool.QueryRow(ctx, `SELECT has_column_privilege('context_mcp', 'llm_spend', $1, 'UPDATE')
			OR has_column_privilege('context_notes', 'llm_spend', $1, 'UPDATE')`, col).Scan(&ok); err != nil || ok {
			t.Errorf("UPDATE grant on frozen column %s: ok=%v err=%v", col, ok, err)
		}
	}
	for _, role := range []string{"context_mcp", "context_notes"} {
		for _, col := range []string{"actual_usd", "state"} {
			var ok bool
			if err := admin.Pool.QueryRow(ctx, `SELECT has_column_privilege($1, 'llm_spend', $2, 'UPDATE')`, role, col).Scan(&ok); err != nil || !ok {
				t.Errorf("%s missing UPDATE on %s: ok=%v err=%v", role, col, ok, err)
			}
		}
	}
}

// C2: 20 concurrent reserves across two pools must not exceed the cap.
// This kills a SERIALIZABLE → READ COMMITTED mutant of Reserve.
func TestFFVL08_ConcurrentReserveRespectsCap(t *testing.T) {
	admin := testutil.Store(t)
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 1.00
	const n, usd = 20, 0.10
	capUSD := lim.DayGBP * store.GBPToUSD
	a := testutil.OpenRole(t, "context_notes", 10)
	b := testutil.OpenRole(t, "context_notes", 10)
	ledgers := [2]*store.Ledger{{Store: a, Limits: lim}, {Store: b, Limits: lim}}

	var start, wg sync.WaitGroup
	start.Add(1)
	var ok atomic.Int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		l := ledgers[i%2]
		go func(l *store.Ledger) {
			defer wg.Done()
			start.Wait()
			id, err := l.Reserve(context.Background(), store.PurposeEmbedDoc, "n", "m", "", usd)
			if err == nil && id != 0 {
				ok.Add(1)
			}
		}(l)
	}
	start.Done()
	wg.Wait()

	var sum float64
	if err := admin.Pool.QueryRow(context.Background(),
		`SELECT coalesce(sum(coalesce(actual_usd, reserved_usd)), 0)::float8 FROM llm_spend`).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	if sum-capUSD > 1e-9 {
		t.Fatalf("sum of reserved %v exceeds cap %v (successes=%d)", sum, capUSD, ok.Load())
	}
	if ok.Load() == 0 || int(ok.Load()) >= n {
		t.Fatalf("want a mix under the cap, got %d successes of %d (sum=%v cap=%v)", ok.Load(), n, sum, capUSD)
	}
}

func TestFFVL08_SettleUnknownUsesMaxOfReservedAndReported(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 10
	l, admin := newLedger(t, "context_notes", lim)
	ctx := context.Background()

	low, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.05)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SettleUnknown(ctx, low, 0.01); err != nil {
		t.Fatal(err)
	}
	var actual, counted float64
	var state string
	if err := admin.Pool.QueryRow(ctx, `SELECT actual_usd, state, COALESCE(actual_usd, reserved_usd) FROM llm_spend WHERE id = $1`, low).
		Scan(&actual, &state, &counted); err != nil {
		t.Fatal(err)
	}
	if actual != 0.05 || state != "settled" || counted != 0.05 {
		t.Fatalf("reported below reserved: actual=%v state=%q counted=%v, want 0.05 settled", actual, state, counted)
	}

	high, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.05)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SettleUnknown(ctx, high, 0.08); err != nil {
		t.Fatal(err)
	}
	if err := admin.Pool.QueryRow(ctx, `SELECT actual_usd, state FROM llm_spend WHERE id = $1`, high).Scan(&actual, &state); err != nil {
		t.Fatal(err)
	}
	if actual != 0.08 || state != "settled" {
		t.Fatalf("reported above reserved: actual=%v state=%q, want 0.08 settled", actual, state)
	}

	// Known cheaper success still uses Settle (not max).
	known, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.05)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Settle(ctx, known, 0.01); err != nil {
		t.Fatal(err)
	}
	if err := admin.Pool.QueryRow(ctx, `SELECT actual_usd FROM llm_spend WHERE id = $1`, known).Scan(&actual); err != nil {
		t.Fatal(err)
	}
	if actual != 0.01 {
		t.Fatalf("Settle known actual=%v, want 0.01", actual)
	}

	if err := l.SettleUnknown(ctx, known, 0.09); !errors.Is(err, store.ErrNotReserved) {
		t.Fatalf("SettleUnknown on settled: %v", err)
	}
	if err := l.Fail(ctx, high); !errors.Is(err, store.ErrNotReserved) {
		t.Fatalf("Fail after SettleUnknown: %v", err)
	}
}

func TestFFVL08_ReserveRoundsUpToNumericScale(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 10
	l, admin := newLedger(t, "context_notes", lim)
	ctx := context.Background()
	id, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.000004)
	if err != nil {
		t.Fatal(err)
	}
	var reserved float64
	if err := admin.Pool.QueryRow(ctx, `SELECT reserved_usd FROM llm_spend WHERE id = $1`, id).Scan(&reserved); err != nil {
		t.Fatal(err)
	}
	want := store.CeilUSD(0.000004)
	if reserved != want || reserved != 0.00001 {
		t.Fatalf("reserved_usd=%v, want 0.00001 (CeilUSD=%v)", reserved, want)
	}
	if store.CeilUSD(0.1) != 0.1 || store.CeilUSD(0.00001) != 0.00001 {
		t.Fatalf("CeilUSD changed an on-grid amount: 0.1=%v 0.00001=%v", store.CeilUSD(0.1), store.CeilUSD(0.00001))
	}
}

func TestVL01LlmSpendRejectsNaNForBothRoles(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	rows, err := admin.Pool.Query(ctx, `SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'llm_spend'::regclass AND contype = 'c'`)
	if err != nil {
		t.Fatal(err)
	}
	defs := map[string]string{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		defs[name] = def
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	reserved, ok := defs["llm_spend_reserved_usd_check"]
	if !ok || !strings.Contains(reserved, "reserved_usd >") || !strings.Contains(reserved, "<> 'NaN'") {
		t.Fatalf("llm_spend_reserved_usd_check = %q, want > 0 AND <> 'NaN'", reserved)
	}
	actual, ok := defs["llm_spend_actual_usd_check"]
	if !ok || !strings.Contains(actual, "actual_usd >=") || !strings.Contains(actual, "<> 'NaN'") {
		t.Fatalf("llm_spend_actual_usd_check = %q, want >= 0 AND <> 'NaN'", actual)
	}

	for _, role := range []string{"context_notes", "context_mcp"} {
		st := openRole(t, baseURL(), role, role)
		purpose := "embed_doc"
		if role == "context_mcp" {
			purpose = "embed_query"
		}
		if _, err := st.Pool.Exec(ctx, `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state)
			VALUES ($1, 'c', 'm', 'NaN', 'reserved')`, purpose); err == nil {
			t.Errorf("%s inserted reserved_usd='NaN'", role)
		}
		var id int64
		if err := st.Pool.QueryRow(ctx, `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state)
			VALUES ($1, 'c', 'm', 0.01, 'reserved') RETURNING id`, purpose).Scan(&id); err != nil {
			t.Fatalf("%s seed reserved: %v", role, err)
		}
		if _, err := st.Pool.Exec(ctx, `UPDATE llm_spend SET actual_usd = 'NaN', state = 'settled' WHERE id = $1`, id); err == nil {
			t.Errorf("%s updated actual_usd='NaN'", role)
		}
	}
}

func TestFFVL08_ReserveAndSettleRejectNaNAndInf(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 10
	l, admin := newLedger(t, "context_notes", lim)
	ctx := context.Background()
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.01, 0} {
		id, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", v)
		if err == nil || id != 0 {
			t.Errorf("Reserve(%v): id=%d err=%v, want error and no id", v, id, err)
		}
	}
	if n := count(t, admin, `SELECT count(*) FROM llm_spend`); n != 0 {
		t.Fatalf("rows after rejected reserves = %d", n)
	}
	id, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.05)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.01} {
		if err := l.Settle(ctx, id, v); err == nil {
			t.Errorf("Settle(%v) succeeded", v)
		}
		if err := l.SettleUnknown(ctx, id, v); err == nil {
			t.Errorf("SettleUnknown(%v) succeeded", v)
		}
	}
	var state string
	if err := admin.Pool.QueryRow(ctx, `SELECT state FROM llm_spend WHERE id = $1`, id).Scan(&state); err != nil || state != "reserved" {
		t.Fatalf("row after rejected settles: state=%q err=%v", state, err)
	}
	if err := l.Settle(ctx, id, 0); err != nil {
		t.Fatalf("Settle(0): %v", err)
	}
}

func TestFFVL08_NaNTotalIsCapHit(t *testing.T) {
	admin := testutil.Store(t)
	lim := store.DefaultLedgerLimits()
	lim.DayGBP = 10
	l := &store.Ledger{Store: openRole(t, baseURL(), "context_notes", "context_notes"), Limits: lim}
	ctx := context.Background()

	if _, err := admin.Pool.Exec(ctx, `ALTER TABLE llm_spend DISABLE TRIGGER llm_spend_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `ALTER TABLE llm_spend DROP CONSTRAINT llm_spend_reserved_usd_check`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `ALTER TABLE llm_spend DROP CONSTRAINT IF EXISTS llm_spend_reserved_usd_max`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx := context.Background()
		_, _ = admin.Pool.Exec(cctx, `DELETE FROM llm_spend`)
		_, _ = admin.Pool.Exec(cctx, `ALTER TABLE llm_spend ADD CONSTRAINT llm_spend_reserved_usd_check CHECK (reserved_usd > 0 AND reserved_usd <> 'NaN')`)
		_, _ = admin.Pool.Exec(cctx, `ALTER TABLE llm_spend ADD CONSTRAINT llm_spend_reserved_usd_max CHECK (reserved_usd <= 13.09580)`)
		_, _ = admin.Pool.Exec(cctx, `ALTER TABLE llm_spend ENABLE TRIGGER llm_spend_guard`)
	})
	if _, err := admin.Pool.Exec(ctx, `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state)
		VALUES ('embed_doc', 'poison', 'm', 'NaN', 'reserved')`); err != nil {
		t.Fatalf("inject NaN as owner: %v", err)
	}
	id, err := l.Reserve(ctx, store.PurposeEmbedDoc, "n", "m", "", 0.01)
	var ch *store.CapHitError
	if id != 0 || !errors.Is(err, store.ErrCapHit) || !errors.As(err, &ch) || ch.Cap != store.CapCorruptTotal {
		t.Fatalf("Reserve with NaN total: id=%d err=%v, want CapCorruptTotal", id, err)
	}
	if n := count(t, admin, `SELECT count(*) FROM llm_spend`); n != 1 {
		t.Fatalf("rows = %d, want only the injected NaN row", n)
	}
}

func TestReserveRejectsAbovePerRowMaximum(t *testing.T) {
	lim := store.DefaultLedgerLimits()
	l, _ := newLedger(t, "context_notes", lim)
	_, err := l.Reserve(context.Background(), store.PurposeEmbedDoc, "n", "m", "", store.ReservedUSDMax+0.00001)
	if err == nil || !strings.Contains(err.Error(), "per-row maximum") {
		t.Fatalf("err=%v, want per-row maximum", err)
	}
}
