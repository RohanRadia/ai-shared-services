package worker

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Notes enable switch (step 10). The notes-sync task registers only when the
// VM metadata attribute context-notes-enabled is "true" (Terraform
// var.notes_enabled, default false). Read once at process start, like
// context-dav-enabled: flip it, apply (in-place metadata update), then
// `systemctl restart context-worker`.
//
// It is never set in context-worker.service or startup.sh.tftpl: both render
// into metadata_startup_script, which is ForceNew and would replace the VM.
const (
	NotesMetadataKey = "context-notes-enabled"
	NotesMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + NotesMetadataKey

	// NotesEnabledEnv overrides the metadata key for local and dev runs.
	NotesEnabledEnv = "NOTES_ENABLED"
)

// NotesGate decides whether the notes-sync task starts. Zero fields take the
// production values, so tests inject Getenv, Client and URL.
type NotesGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// Enabled returns true only for an explicit yes. In order:
//
//  1. NOTES_ENABLED set: that value wins (true/1/yes/on); any other non-empty
//     value is off.
//  2. Metadata not in use (not on the VM, or WORKER_METADATA=off): off.
//  3. The metadata attribute is exactly "true": on. A 404, any other status,
//     a timeout or an unreachable server: off.
func (g NotesGate) Enabled(ctx context.Context) bool {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(NotesEnabledEnv))); v != "" {
		on := v == "true" || v == "1" || v == "yes" || v == "on"
		slog.Info("notes_gate", "enabled", on, "from", "env")
		return on
	}
	if !useMetadata(getenv) {
		slog.Info("notes_gate", "enabled", false, "from", "default")
		return false
	}
	url := g.URL
	if url == "" {
		url = NotesMetadataURL
	}
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	if !ok {
		slog.Info("notes_gate_metadata_unavailable")
	}
	on := val == "true"
	slog.Info("notes_gate", "enabled", on, "from", "metadata")
	return on
}
