package mcp

import (
	"net/http"

	"github.com/example-org/ai-context-layer/internal/store"
)

// LegacyClientName is the client recorded for the single MCP_AUTH_TOKEN.
// The named-token gate uses the same name for that legacy secret.
const LegacyClientName = "legacy"

// AnnotateRequest stores the authenticated client on the request context.
// Task writes read it back from the tool context. The named-token gate should
// call this with the token's client name after authenticate succeeds:
//
//	next.ServeHTTP(rec, AnnotateRequest(r, client))
func AnnotateRequest(r *http.Request, client string) *http.Request {
	if client == "" {
		client = LegacyClientName
	}
	return r.WithContext(store.WithActor(r.Context(), client))
}
