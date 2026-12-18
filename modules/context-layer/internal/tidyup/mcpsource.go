package tidyup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPProposals reads and records proposals through the box-reconcile MCP
// scope (list_reconcile_proposals, record_reconcile_decision only).
type MCPProposals struct {
	session *mcpsdk.ClientSession
}

type bearerRT struct {
	token string
	next  http.RoundTripper
}

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// DialMCP connects to the MCP endpoint (base URL without /mcp) with the
// box-reconcile token.
func DialMCP(ctx context.Context, baseURL, token string) (*MCPProposals, error) {
	if !strings.HasPrefix(baseURL, "https://") && !strings.HasPrefix(baseURL, "http://127.0.0.1") {
		return nil, errors.New("tidyup: MCP URL must be https")
	}
	if token == "" {
		return nil, errors.New("tidyup: no MCP token")
	}
	c := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "context-tidy-up", Version: "1"}, nil)
	sess, err := c.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint:             strings.TrimSuffix(baseURL, "/") + "/mcp",
		DisableStandaloneSSE: true,
		HTTPClient:           &http.Client{Timeout: 60 * time.Second, Transport: bearerRT{token: token, next: http.DefaultTransport}},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("tidyup: MCP connect failed")
	}
	return &MCPProposals{session: sess}, nil
}

// Close ends the MCP session.
func (m *MCPProposals) Close() error { return m.session.Close() }

func (m *MCPProposals) call(ctx context.Context, tool string, args map[string]any, out any) error {
	res, err := m.session.CallTool(ctx, &mcpsdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return fmt.Errorf("tidyup: %s failed", tool)
	}
	if res.IsError || len(res.Content) == 0 {
		return fmt.Errorf("tidyup: %s returned an error", tool)
	}
	tc, ok := res.Content[0].(*mcpsdk.TextContent)
	if !ok {
		return fmt.Errorf("tidyup: %s unexpected content", tool)
	}
	return json.Unmarshal([]byte(tc.Text), out)
}

// ListProposed lists proposals with status proposed.
func (m *MCPProposals) ListProposed(ctx context.Context) ([]Proposal, error) {
	var out struct {
		Proposals []Proposal `json:"proposals"`
		Error     string     `json:"error"`
	}
	if err := m.call(ctx, "list_reconcile_proposals", map[string]any{"status": "proposed", "limit": 200}, &out); err != nil {
		return nil, err
	}
	if out.Error != "" {
		return nil, fmt.Errorf("tidyup: list_reconcile_proposals: %s", out.Error)
	}
	return out.Proposals, nil
}

// Record moves one proposal from proposed to applied, rejected or expired.
func (m *MCPProposals) Record(ctx context.Context, id, status, commitURL string) error {
	args := map[string]any{"id": id, "status": status}
	if commitURL != "" {
		args["pr_url"] = commitURL
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := m.call(ctx, "record_reconcile_decision", args, &out); err != nil {
		return err
	}
	if !out.OK {
		return fmt.Errorf("tidyup: record_reconcile_decision: %s", out.Error)
	}
	return nil
}
