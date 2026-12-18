package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestNewProcessorAppliesMergeDocMoveLimit(t *testing.T) {
	if got, want := config.DefaultMergeDocMoveLimit, store.DefaultMergeDocMoveLimit; got != want || got != 0 {
		t.Fatalf("defaults mismatch: config=%d store=%d", got, want)
	}
	if got, want := config.MaxMergeDocMoveLimit, store.MaxMergeDocMoveLimit; got != want {
		t.Fatalf("max mismatch: config=%d store=%d", got, want)
	}

	prev := store.MergeDocMoveLimit
	t.Cleanup(func() { _ = store.SetMergeDocMoveLimit(prev) })

	cases := []struct {
		name     string
		env      string
		want     int
		wantFrom string
		wantWarn bool
	}{
		{name: "empty_default", env: "", want: 0, wantFrom: "default"},
		{name: "explicit_zero", env: "0", want: 0, wantFrom: "env"},
		{name: "raised_200", env: "200", want: 200, wantFrom: "env"},
		{name: "invalid_falls_back_to_zero", env: "typo-999999", want: 0, wantFrom: "default", wantWarn: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.MergeDocMoveLimitEnv, tc.env)
			logs := testutil.CaptureLogs(t)
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("config.Load: %v", err)
			}
			_ = newProcessor(nil, nil, cfg)

			if store.MergeDocMoveLimit != tc.want {
				t.Fatalf("store.MergeDocMoveLimit=%d, want %d", store.MergeDocMoveLimit, tc.want)
			}
			out := logs.String()
			if got := strings.Count(out, `"merge_doc_move_limit"`); got != 1 {
				t.Fatalf("merge_doc_move_limit log count=%d, want 1:\n%s", got, out)
			}
			if !strings.Contains(out, fmt.Sprintf(`"limit":%d`, tc.want)) {
				t.Errorf("log missing limit=%d:\n%s", tc.want, out)
			}
			if !strings.Contains(out, `"from":"`+tc.wantFrom+`"`) {
				t.Errorf("log missing from=%q:\n%s", tc.wantFrom, out)
			}
			if tc.wantWarn {
				if !strings.Contains(out, `"merge_doc_move_limit_invalid"`) {
					t.Errorf("missing invalid warning:\n%s", out)
				}
				if strings.Contains(out, tc.env) {
					t.Errorf("log echoed raw invalid env value %q:\n%s", tc.env, out)
				}
			}
		})
	}
}
