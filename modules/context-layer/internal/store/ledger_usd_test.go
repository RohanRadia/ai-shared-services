package store

import (
	"math"
	"testing"
)

func TestUSDRejectedAndUnusableTotals(t *testing.T) {
	if usdRejected(0) || usdRejected(0.01) || usdRejected(10) {
		t.Fatal("finite non-negative amounts must be accepted")
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.01} {
		if !usdRejected(v) {
			t.Errorf("usdRejected(%v) = false, want true", v)
		}
	}
	if spendTotalsUnusable(0, 0, 0) || spendTotalsUnusable(1.2, 0.3, 0) {
		t.Fatal("finite totals must be usable")
	}
	if !spendTotalsUnusable(math.NaN(), 0, 0) || !spendTotalsUnusable(0, math.NaN(), 0) ||
		!spendTotalsUnusable(0, 0, math.Inf(1)) {
		t.Fatal("NaN or Inf totals must be unusable")
	}
}

func TestCeilUSDAtLeastOneScaleUnitForPositive(t *testing.T) {
	for _, v := range []float64{1e-16, 1e-12, 1e-9, 4e-6, 0.000004} {
		got := CeilUSD(v)
		if got < 0.00001 {
			t.Errorf("CeilUSD(%g)=%g, want at least 1e-5", v, got)
		}
	}
	if CeilUSD(0.00001) != 0.00001 || CeilUSD(0.1) != 0.1 {
		t.Fatalf("on-grid values changed: %g %g", CeilUSD(0.00001), CeilUSD(0.1))
	}
	if CeilUSD(0) != 0 || !math.IsNaN(CeilUSD(math.NaN())) {
		t.Fatal("non-positive / NaN path changed")
	}
}

func TestReservedUSDMaxIsMonthlyHardCap(t *testing.T) {
	want := CeilUSD(CodedMonthHardGBP * GBPToUSD)
	if ReservedUSDMax != want || ReservedUSDMax != 13.0958 {
		t.Fatalf("ReservedUSDMax=%g, want %g (13.0958)", ReservedUSDMax, want)
	}
}
