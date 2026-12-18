package mcp_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/mcp"
)

func TestHashTokenKnownVector(t *testing.T) {
	if got := mcp.HashToken("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("hash %s", got)
	}
}

func TestParseTokenRegistry(t *testing.T) {
	raw := `{"tokens":[{"name":"cursor","hash":"` + mcp.HashToken("one") + `","created_at":"2026-01-01T00:00:00Z"}]}`
	clients, err := mcp.ParseTokenRegistry(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 || clients[0].Name != "cursor" || len(clients[0].Hash) != 32 {
		t.Fatalf("clients %+v", clients)
	}
	if _, err := mcp.ParseTokenRegistry(`{"tokens":[{"name":"x","hash":"abcd"}]}`); err == nil {
		t.Fatal("short hash should fail")
	}
}

func TestMultiTokenAuth(t *testing.T) {
	auth := mcp.AuthConfig{
		Clients: []mcp.ClientCredential{
			{Name: "cursor", Hash: mustHash(t, "cursor-token")},
			{Name: "claude", Hash: mustHash(t, "claude-token"), ExpiresAt: time.Now().Add(time.Hour)},
			{Name: "old", Hash: mustHash(t, "expired-token"), ExpiresAt: time.Now().Add(-time.Hour)},
		},
		LegacyToken:     "legacy-token",
		RatePerMinute:   100,
		IPRatePerMinute: 100,
	}
	srv := httptest.NewServer(mcp.New(nil, embed.Hash{}, auth).Handler())
	t.Cleanup(srv.Close)

	ok := []string{"cursor-token", "claude-token", "legacy-token"}
	for _, token := range ok {
		if status := postMCP(t, srv.URL, token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); status == http.StatusUnauthorized {
			t.Fatalf("token %s rejected", token)
		}
	}
	for _, token := range []string{"expired-token", "nope", "cursor", ""} {
		if status := postMCP(t, srv.URL, token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); status != http.StatusUnauthorized {
			t.Fatalf("token %q status %d, want 401", token, status)
		}
	}
}

func TestLegacyTokenRejectedWhenUnset(t *testing.T) {
	auth := mcp.AuthConfig{
		Clients: []mcp.ClientCredential{
			{Name: "cursor", Hash: mustHash(t, "named-token")},
		},
		RatePerMinute:   20,
		IPRatePerMinute: 20,
	}
	srv := httptest.NewServer(mcp.New(nil, embed.Hash{}, auth).Handler())
	t.Cleanup(srv.Close)
	if status := postMCP(t, srv.URL, "old-legacy-token", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); status != http.StatusUnauthorized {
		t.Fatalf("legacy token status %d, want 401", status)
	}
	if status := postMCP(t, srv.URL, "named-token", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); status == http.StatusUnauthorized {
		t.Fatal("named token rejected")
	}
}

func TestRateLimit(t *testing.T) {
	auth := mcp.AuthConfig{
		LegacyToken:     "tok",
		RatePerMinute:   2,
		IPRatePerMinute: 100,
	}
	srv := httptest.NewServer(mcp.New(nil, embed.Hash{}, auth).Handler())
	t.Cleanup(srv.Close)
	for i := 0; i < 2; i++ {
		status := postMCP(t, srv.URL, "tok", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		if status == http.StatusTooManyRequests || status == http.StatusUnauthorized {
			t.Fatalf("request %d status %d", i, status)
		}
	}
	status := postMCP(t, srv.URL, "tok", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", status)
	}
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz %d during client limit", resp.StatusCode)
	}
}

func TestRequestSizeLimit(t *testing.T) {
	auth := mcp.AuthConfig{LegacyToken: "tok", MaxBodyBytes: 32, RatePerMinute: 10, IPRatePerMinute: 10}
	srv := httptest.NewServer(mcp.New(nil, embed.Hash{}, auth).Handler())
	t.Cleanup(srv.Close)
	status := postMCP(t, srv.URL, "tok", strings.Repeat("a", 64))
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", status)
	}
}

func TestAuthFailureDoesNotLogToken(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	auth := mcp.AuthConfig{LegacyToken: "tok", RatePerMinute: 10, IPRatePerMinute: 10}
	srv := httptest.NewServer(mcp.New(nil, embed.Hash{}, auth).Handler())
	t.Cleanup(srv.Close)
	secret := "presented-secret-value"
	postMCP(t, srv.URL, secret, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if strings.Contains(buf.String(), secret) {
		t.Fatalf("auth log leaked the bearer token: %s", buf.String())
	}
}

func mustHash(t *testing.T, token string) []byte {
	t.Helper()
	clients, err := mcp.ParseTokenRegistry(`{"tokens":[{"name":"n","hash":"` + mcp.HashToken(token) + `"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	return clients[0].Hash
}

func postMCP(t *testing.T, base, token, body string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}
