package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestSmokeCompose talks to a stack started with docker compose.
// Run it with SMOKE=1 after the stack is up.
func TestSmokeCompose(t *testing.T) {
	if os.Getenv("SMOKE") == "" {
		t.Skip("set SMOKE=1 to hit the docker compose stack")
	}
	base := os.Getenv("MCP_URL")
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	token := os.Getenv("MCP_AUTH_TOKEN")
	if token == "" {
		token = "local-dev-token"
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		resp, err := http.Get(base + "/healthz")
		if err == nil && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			break
		}
		if resp != nil {
			resp.Body.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("mcp health: %v", err)
		}
		time.Sleep(2 * time.Second)
	}

	ctx := context.Background()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "smoke", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint:             base + "/mcp",
		DisableStandaloneSSE: true,
		HTTPClient:           &http.Client{Transport: bearer(token)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	var text string
	deadline = time.Now().Add(90 * time.Second)
	for {
		result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
			Name:      "search",
			Arguments: map[string]any{"query": "loft project"},
		})
		if err != nil {
			t.Fatal(err)
		}
		text = resultText(t, result)
		var payload struct {
			Documents []struct {
				Title string `json:"title"`
			} `json:"documents"`
		}
		if err := json.Unmarshal([]byte(text), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Documents) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("search did not see the fixture mail yet: %s", text)
		}
		time.Sleep(3 * time.Second)
	}
	if !strings.Contains(text, "Loft") {
		t.Fatalf("unexpected search body: %s", text)
	}
}
