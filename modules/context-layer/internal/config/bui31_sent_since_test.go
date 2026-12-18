package config

import "testing"

func TestIMAPSentSinceDays(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", 45},
		{"   ", 45},
		{"1", 1},
		{"14", 14},
		{"45", 45},
		{" 30 ", 30},
		// Out-of-range or malformed values fall back to 45.
		{"0", 45},
		{"-1", 45},
		{"46", 45},
		{"365", 45},
		{"+10", 45},
		{"abc", 45},
		{"10.5", 45},
	} {
		t.Setenv(IMAPSentSinceDaysEnv, tc.raw)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load(%q): %v", tc.raw, err)
		}
		if cfg.IMAPSentSinceDays != tc.want {
			t.Errorf("IMAP_SENT_SINCE_DAYS=%q -> %d, want %d", tc.raw, cfg.IMAPSentSinceDays, tc.want)
		}
	}
}
