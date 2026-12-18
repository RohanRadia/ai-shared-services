package worker

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
)

// Processor rate (c-13). The worker's cap on items processed per minute is an
// operator setting, not a constant: the VM metadata attribute
// context-processor-rate (Terraform var.processor_rate_per_minute), read once
// at process start like context-dav-enabled, so a change takes effect on
// `systemctl restart context-worker`. It lives in the instance metadata map
// (an in-place update), never in startup.sh.tftpl or the unit file, which feed
// metadata_startup_script (ForceNew).
const (
	RateMetadataKey = "context-processor-rate"
	RateMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + RateMetadataKey

	// RateEnv overrides the metadata key for local and dev runs.
	RateEnv = "PROCESSOR_RATE_PER_MINUTE"
)

// RateGate resolves the processor rate. Zero fields take production values, so
// tests inject Getenv, Client and URL.
type RateGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// ParseRate accepts a whole number from 1 to ingest.MaxRatePerMinute.
func ParseRate(v string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > ingest.MaxRatePerMinute {
		return 0, false
	}
	return n, true
}

// PerMinute returns the rate to run at. In order:
//
//  1. PROCESSOR_RATE_PER_MINUTE set: that value if valid.
//  2. On the VM (see useMetadata): the context-processor-rate attribute if
//     valid.
//  3. Otherwise ingest.DefaultRatePerMinute, the conservative fallback.
//
// A value that is not a whole number in 1..ingest.MaxRatePerMinute is never
// used: it is logged (the fact, never the text) and the next source applies, so
// a typo or a rate that would overrun the db-f1-micro cannot reach the worker.
func (g RateGate) PerMinute(ctx context.Context) int {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.TrimSpace(getenv(RateEnv)); v != "" {
		if n, ok := ParseRate(v); ok {
			slog.Info("processor_rate", "per_minute", n, "from", "env")
			return n
		}
		slog.Warn("processor_rate_invalid", "from", "env", "max", ingest.MaxRatePerMinute)
	}
	if useMetadata(getenv) {
		url := g.URL
		if url == "" {
			url = RateMetadataURL
		}
		val, answered := readAttribute(ctx, g.Client, url, g.Timeout)
		switch {
		case !answered:
			slog.Warn("processor_rate_metadata_unavailable")
		case val == "":
			// Key not set (an older apply): fall through to the fallback.
		default:
			if n, ok := ParseRate(val); ok {
				slog.Info("processor_rate", "per_minute", n, "from", "metadata")
				return n
			}
			slog.Warn("processor_rate_invalid", "from", "metadata", "max", ingest.MaxRatePerMinute)
		}
	}
	slog.Info("processor_rate", "per_minute", ingest.DefaultRatePerMinute, "from", "default")
	return ingest.DefaultRatePerMinute
}
