package store_test

import (
	"math"
	"os"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
)

// Architect condition on PR #23: NOTES_LLM_MONTHLY_GBP_CAP may only lower the
// coded £10 cutoff. Unset, invalid, non-positive, NaN, Inf, or a value
// above £10 all fall back to £10.
func TestLedgerLimitsFromEnvClampsMonthlyCap(t *testing.T) {
	coded := store.CodedMonthHardGBP
	if coded != 10 {
		t.Fatalf("CodedMonthHardGBP = %v, want 10", coded)
	}
	cases := []struct {
		name string
		env  *string // nil means unset
		want float64
	}{
		{name: "unset", env: nil, want: coded},
		{name: "lower", env: strPtr("5"), want: 5},
		{name: "equal", env: strPtr("10"), want: coded},
		{name: "higher", env: strPtr("50"), want: coded},
		{name: "garbage", env: strPtr("nope"), want: coded},
		{name: "negative", env: strPtr("-1"), want: coded},
		{name: "zero", env: strPtr("0"), want: coded},
		{name: "NaN", env: strPtr("NaN"), want: coded},
		{name: "Inf", env: strPtr("Inf"), want: coded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env == nil {
				t.Setenv("NOTES_LLM_MONTHLY_GBP_CAP", "placeholder")
				if err := os.Unsetenv("NOTES_LLM_MONTHLY_GBP_CAP"); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("NOTES_LLM_MONTHLY_GBP_CAP", *tc.env)
			}
			got := store.LedgerLimitsFromEnv().MonthHardGBP
			if math.IsNaN(got) || got != tc.want {
				t.Fatalf("MonthHardGBP = %v, want %v", got, tc.want)
			}
		})
	}
}

func strPtr(s string) *string { return &s }
