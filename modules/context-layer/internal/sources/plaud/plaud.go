// Package plaud is the v0 adapter for Plaud recordings.
//
// Plaud's official MCP is https://mcp.plaud.ai/mcp and signs in with OAuth.
// This package does not perform that OAuth flow yet. It records a checkpoint
// shape (last file id and time) and returns ingest.ErrNotConfigured until
// PLAUD_ACCESS_TOKEN is a real token, at which point Pull returns a clear
// not-implemented error rather than pretending to sync. The processor already
// normalises payload.Plaud, so the client can be filled in without a schema change.
package plaud

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/ingest"
)

// Cursor is the resume point once a client exists.
type Cursor struct {
	LastFileID string    `json:"last_file_id,omitempty"`
	LastTime   time.Time `json:"last_time,omitempty"`
}

// Source is the Plaud puller stub.
type Source struct {
	AccessToken string
}

// FromConfig builds a source from process configuration.
func FromConfig(cfg config.Config) *Source {
	return &Source{AccessToken: cfg.PlaudAccessToken}
}

// Name implements ingest.Puller.
func (s *Source) Name() string { return "plaud" }

// Pull implements ingest.Puller.
func (s *Source) Pull(_ context.Context, cursor json.RawMessage, _ func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	if !realToken(s.AccessToken) {
		return cursor, fmt.Errorf("%w: Plaud OAuth is not set up; the official MCP is https://mcp.plaud.ai/mcp and v0 does not call it yet", ingest.ErrNotConfigured)
	}
	// TODO: OAuth against https://mcp.plaud.ai/mcp, list recordings newer than
	// Cursor.LastTime / LastFileID, emit payload.Plaud rows, and return the
	// advanced cursor. Do not attribute speakers below a confidence threshold;
	// the normaliser stores names as unconfirmed identities.
	return cursor, fmt.Errorf("plaud: access token is set but the API client is not implemented (MCP https://mcp.plaud.ai/mcp)")
}

func realToken(tok string) bool {
	tok = strings.TrimSpace(tok)
	switch tok {
	case "", "REPLACE_ME", "unused", "changeme":
		return false
	default:
		return true
	}
}
