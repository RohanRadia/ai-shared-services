package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/example-org/ai-context-layer/internal/bridge"
)

// SA-447: a pairing run whose QR codes ran out must exit non-zero, with the
// status the RUNBOOK loop restarts on (75); other failures exit 1 so the loop
// stops; a clean SIGTERM or the end of --stay after pairing exits 0.
func TestPairExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		// Retryable: the loop starts a fresh run with fresh codes.
		{"qr timeout", bridge.ErrPairTimeout, 75},
		{"qr timeout wrapped", fmt.Errorf("pair: %w", bridge.ErrPairTimeout), 75},
		// Non-zero but not retryable: the loop must stop, not spin.
		{"other pairing failure", fmt.Errorf("%w: err-client-outdated", bridge.ErrPairFailed), 1},
		{"already paired", errors.New("pair: this session is already paired"), 1},
		{"session held by the unit", bridge.ErrSessionInUse, 1},
		// Success.
		{"paired, --stay elapsed", nil, 0},
		{"SIGTERM", context.Canceled, 0},
	} {
		if got := exitCode(tc.err); got != tc.want {
			t.Errorf("%s: exit = %d, want %d", tc.name, got, tc.want)
		}
	}
}
