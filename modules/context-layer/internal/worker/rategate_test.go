package worker

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
)

func rateGate(srv *httptest.Server, env func(string) string) RateGate {
	return RateGate{Getenv: env, URL: srv.URL + "/computeMetadata/v1/instance/attributes/" + RateMetadataKey, Timeout: 200 * time.Millisecond}
}

// The worker runs at the rate the operator set in metadata.
func TestRateGateUsesTheMetadataValue(t *testing.T) {
	srv, hits := metadataServer(t, 200, "120")
	if got := rateGate(srv, vmEnv(nil)).PerMinute(context.Background()); got != 120 {
		t.Fatalf("rate = %d, want 120", got)
	}
	if *hits != 1 {
		t.Fatalf("metadata asked %d times, want once", *hits)
	}
}

// A missing key, a dead server or a value that is not a whole number in range
// must leave the worker on the conservative fallback, never on the bad value.
func TestRateGateFallsBackSafely(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"key not set", 404, ""},
		{"server error", 500, "120"},
		{"timeout", 0, ""},
		{"empty", 200, ""},
		{"text", 200, "fast"},
		{"zero", 200, "0"},
		{"negative", 200, "-5"},
		{"fraction", 200, "12.5"},
		{"over the ceiling", 200, "301"},
		{"huge", 200, "99999999999999999999"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, _ := metadataServer(t, c.status, c.body)
			if got := rateGate(srv, vmEnv(nil)).PerMinute(context.Background()); got != ingest.DefaultRatePerMinute {
				t.Fatalf("rate = %d, want the fallback %d", got, ingest.DefaultRatePerMinute)
			}
		})
	}
	// Unreachable server.
	srv, _ := metadataServer(t, 200, "120")
	g := rateGate(srv, vmEnv(nil))
	srv.Close()
	if got := g.PerMinute(context.Background()); got != ingest.DefaultRatePerMinute {
		t.Fatalf("unreachable server: rate = %d, want %d", got, ingest.DefaultRatePerMinute)
	}
}

// The ceiling is inclusive and the floor is 1.
func TestRateGateBounds(t *testing.T) {
	for _, ok := range []string{"1", "300", " 60\n"} {
		if _, valid := ParseRate(ok); !valid {
			t.Errorf("ParseRate(%q) refused a valid rate", ok)
		}
	}
	for _, bad := range []string{"", "0", "301", "-1", "1e2", "0x10", "20 per minute"} {
		if n, valid := ParseRate(bad); valid {
			t.Errorf("ParseRate(%q) = %d, want refused", bad, n)
		}
	}
	if ingest.MaxRatePerMinute != 300 {
		t.Fatalf("MaxRatePerMinute = %d: changing the ceiling needs the reasoning in docs/RUNBOOK.md and the Terraform validation updated", ingest.MaxRatePerMinute)
	}
}

// PROCESSOR_RATE_PER_MINUTE is the local/dev override: it wins when valid; an
// invalid one does not win and does not stop the metadata value applying.
func TestRateGateEnvOverride(t *testing.T) {
	srv, hits := metadataServer(t, 200, "120")
	if got := rateGate(srv, vmEnv(map[string]string{RateEnv: "45"})).PerMinute(context.Background()); got != 45 {
		t.Fatalf("rate = %d, want env 45", got)
	}
	if *hits != 0 {
		t.Fatal("metadata asked although a valid env value was set")
	}
	if got := rateGate(srv, vmEnv(map[string]string{RateEnv: "100000"})).PerMinute(context.Background()); got != 120 {
		t.Fatalf("invalid env: rate = %d, want metadata 120", got)
	}
	local := func(k string) string {
		if k == RateEnv {
			return "oops"
		}
		return ""
	}
	if got := rateGate(srv, local).PerMinute(context.Background()); got != ingest.DefaultRatePerMinute {
		t.Fatalf("invalid env off the VM: rate = %d, want fallback", got)
	}
}

// Off the VM the metadata server is never dialled, so local runs stay hermetic.
func TestRateGateMetadataOnlyOnGCE(t *testing.T) {
	srv, hits := metadataServer(t, 200, "120")
	local := func(string) string { return "" }
	if got := rateGate(srv, local).PerMinute(context.Background()); got != ingest.DefaultRatePerMinute || *hits != 0 {
		t.Fatalf("local run: rate %d, hits %d", got, *hits)
	}
}

func TestRateGateReadsTheTerraformKey(t *testing.T) {
	if !strings.HasSuffix(RateMetadataURL, "/computeMetadata/v1/instance/attributes/context-processor-rate") ||
		!strings.HasPrefix(RateMetadataURL, "http://metadata.google.internal/") {
		t.Fatalf("RateMetadataURL = %s", RateMetadataURL)
	}
}

// Logs carry the number the worker settled on and where it came from, never
// the raw metadata text.
func TestRateGateLogsNoRawValue(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	srv, _ := metadataServer(t, 200, "SECRET-LOOKING-VALUE")
	rateGate(srv, vmEnv(nil)).PerMinute(context.Background())
	if strings.Contains(buf.String(), "SECRET-LOOKING-VALUE") {
		t.Fatalf("log carries the metadata text: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "processor_rate_invalid") {
		t.Fatalf("log = %s, want processor_rate_invalid", buf.String())
	}
}
