package worker

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// DAV enable switch (SA-14.11 (e)). The CalDAV and CardDAV pollers start when
// the VM metadata attribute context-dav-enabled is "true" (Terraform
// var.dav_enabled, default false). It is read once, at process start, so a
// flip takes effect on `systemctl restart context-worker`.
//
// The key is read here, in Go, and not in context-worker.service: the unit
// reaches the VM through startup.sh.tftpl, i.e. metadata_startup_script, which
// is ForceNew on google_compute_instance. Changing the unit would replace the
// VM. The metadata map itself updates in place.
const (
	DAVMetadataKey = "context-dav-enabled"
	DAVMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + DAVMetadataKey

	// DAVEnabledEnv overrides the metadata key for local and dev runs.
	DAVEnabledEnv = "DAV_ENABLED"
	// MetadataEnv selects whether the metadata server is asked: "gce" always,
	// "off" never. Unset means ask only when WORKER_SECRETS=secretmanager,
	// which is how the VM unit runs (it is the only GCE shape of the worker).
	MetadataEnv = "WORKER_METADATA"

	davMetadataTimeout = 3 * time.Second
)

// DAVGate decides whether the DAV pollers start. Zero fields take the
// production values, so tests inject Getenv, Client and URL.
type DAVGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// Enabled returns true only for an explicit yes. In order:
//
//  1. DAV_ENABLED set: that value wins (true/1/yes/on); any other non-empty
//     value is off.
//  2. Metadata not in use (not on the VM, or WORKER_METADATA=off): off.
//  3. The metadata attribute is exactly "true": on. A 404, any other status,
//     a timeout or an unreachable server: off.
//
// Logs carry the event name, the decision and where it came from, never the
// metadata body or an error text.
func (g DAVGate) Enabled(ctx context.Context) bool {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(DAVEnabledEnv))); v != "" {
		on := v == "true" || v == "1" || v == "yes" || v == "on"
		slog.Info("dav_gate", "enabled", on, "from", "env")
		return on
	}
	if !useMetadata(getenv) {
		slog.Info("dav_gate", "enabled", false, "from", "default")
		return false
	}
	on, ok := g.readMetadata(ctx)
	if !ok {
		slog.Info("dav_gate_metadata_unavailable")
	}
	slog.Info("dav_gate", "enabled", on, "from", "metadata")
	return on
}

func useMetadata(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(MetadataEnv))) {
	case "gce":
		return true
	case "off":
		return false
	}
	return getenv(SecretsEnv) == SecretsFromManager
}

// readMetadata returns (value is "true", the server answered 200 or 404).
func (g DAVGate) readMetadata(ctx context.Context) (bool, bool) {
	url := g.URL
	if url == "" {
		url = DAVMetadataURL
	}
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	return val == "true", ok
}

// readAttribute GETs one instance attribute from the metadata server. It
// returns (value, answered): answered is true for a 200 from the metadata
// server and for a 404 (key not set, value ""), false for a timeout, an
// unreachable server, any other status, or a reply that is not from Google's
// metadata server. The value is trimmed and capped at 64 bytes.
func readAttribute(ctx context.Context, client *http.Client, url string, timeout time.Duration) (string, bool) {
	if timeout <= 0 {
		timeout = davMetadataTimeout
	}
	if client == nil {
		client = &http.Client{}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		// Key not set: no value, and the server is reachable.
		return "", true
	default:
		return "", false
	}
	// The metadata server answers this header; a proxy or captive page does not.
	if resp.Header.Get("Metadata-Flavor") != "Google" {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}
