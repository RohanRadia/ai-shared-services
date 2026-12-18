package mcp

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
)

// These tests need no database. They prove protect() hands the authenticated
// token name to the handler, and nothing to a rejected request. They fail if the
// AnnotateRequest call is removed from protect().
func TestActorReachesHandlerFromProtect(t *testing.T) {
	sumA := sha256.Sum256([]byte("secret-a"))
	sumB := sha256.Sum256([]byte("secret-b"))
	s := &Server{gate: newGate(AuthConfig{
		LegacyToken: "legacy-secret",
		Clients: []ClientCredential{
			{Name: "alice", Hash: sumA[:], Tools: ExistingTools()},
			{Name: "bob", Hash: sumB[:], Tools: ExistingTools()},
		},
		RatePerMinute:   100,
		IPRatePerMinute: 100,
	})}
	var seen []string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, store.Actor(r.Context()))
		w.WriteHeader(http.StatusOK)
	})
	h := s.protect(next)

	call := func(token string) int {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct{ token, want string }{
		{"secret-a", "alice"},
		{"secret-b", "bob"},
		{"legacy-secret", LegacyClientName},
	} {
		seen = nil
		if code := call(tc.token); code != http.StatusOK {
			t.Fatalf("token for %s: status %d", tc.want, code)
		}
		if len(seen) != 1 || seen[0] != tc.want {
			t.Fatalf("handler saw actor %v, want %q", seen, tc.want)
		}
	}

	seen = nil
	for _, token := range []string{"", "wrong"} {
		if code := call(token); code != http.StatusUnauthorized {
			t.Fatalf("token %q: status %d, want 401", token, code)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("handler ran %d times for rejected requests", len(seen))
	}
}

func TestActorEmptyClientFallsBackToLegacy(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if got := store.Actor(AnnotateRequest(r, "").Context()); got != LegacyClientName {
		t.Fatalf("actor = %q, want %q", got, LegacyClientName)
	}
}
