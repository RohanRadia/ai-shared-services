package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestMergeDocMoveLimitEnv(t *testing.T) {
	if DefaultMergeDocMoveLimit != 0 {
		t.Fatalf("DefaultMergeDocMoveLimit=%d, want 0", DefaultMergeDocMoveLimit)
	}

	cases := []struct {
		name     string
		env      string
		set      bool
		want     int
		wantFrom string
		wantWarn bool
	}{
		{name: "unset", set: false, want: 0, wantFrom: "default"},
		{name: "empty", env: "", set: true, want: 0, wantFrom: "default"},
		{name: "whitespace", env: "   ", set: true, want: 0, wantFrom: "default"},
		{name: "zero", env: "0", set: true, want: 0, wantFrom: "env"},
		{name: "two_hundred", env: "200", set: true, want: 200, wantFrom: "env"},
		{name: "trimmed", env: " 200 ", set: true, want: 200, wantFrom: "env"},
		{name: "max", env: "20000", set: true, want: MaxMergeDocMoveLimit, wantFrom: "env"},
		{name: "negative", env: "-1", set: true, want: 0, wantFrom: "default", wantWarn: true},
		{name: "negative_zero", env: "-0", set: true, want: 0, wantFrom: "default", wantWarn: true},
		{name: "plus_sign", env: "+5", set: true, want: 0, wantFrom: "default", wantWarn: true},
		{name: "over_max", env: "20001", set: true, want: 0, wantFrom: "default", wantWarn: true},
		{name: "non_numeric_typo", env: "not-a-number-huge-typo-999999", set: true, want: 0, wantFrom: "default", wantWarn: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(MergeDocMoveLimitEnv, tc.env)
			} else {
				t.Setenv(MergeDocMoveLimitEnv, "")
			}
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{
				Level: slog.LevelDebug,
				ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
					if a.Key == slog.TimeKey {
						return slog.Attr{}
					}
					return a
				},
			})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load err: %v", err)
			}
			if cfg.MergeDocMoveLimit != tc.want || cfg.MergeDocMoveLimitFrom != tc.wantFrom {
				t.Fatalf("got limit=%d from=%q, want limit=%d from=%q",
					cfg.MergeDocMoveLimit, cfg.MergeDocMoveLimitFrom, tc.want, tc.wantFrom)
			}
			out := buf.String()
			hasWarn := strings.Contains(out, `"merge_doc_move_limit_invalid"`)
			if hasWarn != tc.wantWarn {
				t.Fatalf("warn=%v, want %v; logs:\n%s", hasWarn, tc.wantWarn, out)
			}
			if tc.wantWarn && strings.Contains(out, tc.env) {
				t.Fatalf("warning log echoed raw env value %q:\n%s", tc.env, out)
			}
		})
	}
}
