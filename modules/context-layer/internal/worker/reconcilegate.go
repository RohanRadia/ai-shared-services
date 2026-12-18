package worker

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Reconcile (tidy-up judge) enable switch, VL-05. The judge runs inside the
// notes-sync task only when the VM metadata attribute
// context-reconcile-enabled is "true" (Terraform var.reconcile_enabled,
// default false). It is read once when notes-sync starts, so a flip takes
// effect on `systemctl restart context-worker`. Like context-dav-enabled it
// is never set in context-worker.service or startup.sh.tftpl (both render
// into metadata_startup_script, which is ForceNew). The key is on the bridge
// alert deny-list, so a flip always emails.
const (
	ReconcileMetadataKey = "context-reconcile-enabled"
	ReconcileMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + ReconcileMetadataKey

	// ReconcileEnabledEnv overrides the metadata key for local and dev runs.
	ReconcileEnabledEnv = "RECONCILE_ENABLED"
)

// ReconcileGate decides whether the reconcile judge runs. Zero fields take
// the production values.
type ReconcileGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// Enabled returns true only for an explicit yes: RECONCILE_ENABLED when set
// (true/1/yes/on; anything else is off), else the metadata attribute exactly
// "true" on the VM. Off for a 404, any other status, a timeout, or an
// unreachable metadata server.
func (g ReconcileGate) Enabled(ctx context.Context) bool {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(ReconcileEnabledEnv))); v != "" {
		on := v == "true" || v == "1" || v == "yes" || v == "on"
		slog.Info("reconcile_gate", "enabled", on, "from", "env")
		return on
	}
	if !useMetadata(getenv) {
		slog.Info("reconcile_gate", "enabled", false, "from", "default")
		return false
	}
	url := g.URL
	if url == "" {
		url = ReconcileMetadataURL
	}
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	if !ok {
		slog.Info("reconcile_gate_metadata_unavailable")
	}
	on := val == "true"
	slog.Info("reconcile_gate", "enabled", on, "from", "metadata")
	return on
}
