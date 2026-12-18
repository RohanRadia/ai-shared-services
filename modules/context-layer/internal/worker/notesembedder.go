package worker

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Notes embedder switch (step 11). The notes-sync task (and, on Cloud Run,
// MCP's NOTES_EMBEDDER) uses Vertex only when this is "vertex". Read once at
// process start, like context-notes-enabled: flip it, apply (in-place
// metadata update), then `systemctl restart context-worker`.
//
// It is never set in context-worker.service or startup.sh.tftpl: both render
// into metadata_startup_script, which is ForceNew and would replace the VM.
const (
	NotesEmbedderMetadataKey = "context-notes-embedder"
	NotesEmbedderMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + NotesEmbedderMetadataKey

	// NotesEmbedderEnv overrides the metadata key for local and dev runs.
	NotesEmbedderEnv = "NOTES_EMBEDDER"

	NotesEmbedderHash   = "hash"
	NotesEmbedderVertex = "vertex"
)

// NotesEmbedderGate decides which notes embedder to start. Zero fields take
// the production values, so tests inject Getenv, Client and URL.
type NotesEmbedderGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// Name returns a closed set: "hash" or "vertex". In order:
//
//  1. NOTES_EMBEDDER set: that value wins if it is hash or vertex (any
//     other non-empty value is returned as-is so NewEmbedder can fail
//     closed). Empty is ignored.
//  2. Metadata not in use (not on the VM, or WORKER_METADATA=off): hash.
//  3. The metadata attribute is hash or vertex: that value. A 404, empty,
//     any other status, a timeout or an unreachable server: hash
//     (backward compatible). An unknown non-empty metadata value is
//     returned as-is so NewEmbedder can fail closed.
func (g NotesEmbedderGate) Name(ctx context.Context) (string, string) {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(NotesEmbedderEnv))); v != "" {
		slog.Info("notes_embedder_gate", "name", v, "from", "env")
		return v, "env"
	}
	if !useMetadata(getenv) {
		slog.Info("notes_embedder_gate", "name", NotesEmbedderHash, "from", "default")
		return NotesEmbedderHash, "default"
	}
	url := g.URL
	if url == "" {
		url = NotesEmbedderMetadataURL
	}
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	if !ok {
		slog.Info("notes_embedder_gate_metadata_unavailable")
		return NotesEmbedderHash, "default"
	}
	v := strings.ToLower(strings.TrimSpace(val))
	if v == "" {
		slog.Info("notes_embedder_gate", "name", NotesEmbedderHash, "from", "metadata")
		return NotesEmbedderHash, "metadata"
	}
	slog.Info("notes_embedder_gate", "name", v, "from", "metadata")
	return v, "metadata"
}
