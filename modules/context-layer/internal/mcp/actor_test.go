package mcp_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/mcp"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

const (
	tokenA = "token-for-alice-0123456789abcdef"
	tokenB = "token-for-bob-0123456789abcdef"
)

// actorServer serves MCP with two named tokens and returns its base URL.
func actorServer(t *testing.T, st *store.Store) string {
	t.Helper()
	sumA := sha256.Sum256([]byte(tokenA))
	sumB := sha256.Sum256([]byte(tokenB))
	auth := mcp.AuthConfig{Clients: []mcp.ClientCredential{
		{Name: "alice", Hash: sumA[:], Tools: mcp.ExistingTools()},
		{Name: "bob", Hash: sumB[:], Tools: mcp.ExistingTools()},
	}}
	httpSrv := &http.Server{Handler: mcp.New(st, embed.Hash{}, auth).Handler()}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shut)
	})
	return "http://" + ln.Addr().String() + "/mcp"
}

func actorSession(t *testing.T, endpoint, token string) *mcpsdk.ClientSession {
	t.Helper()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "actor-test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &mcpsdk.StreamableClientTransport{
		Endpoint:             endpoint,
		DisableStandaloneSSE: true,
		HTTPClient:           &http.Client{Transport: bearer(token)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool(t *testing.T, s *mcpsdk.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s returned an error result: %s", name, resultText(t, res))
	}
	return resultText(t, res)
}

func taskID(t *testing.T, text string) string {
	t.Helper()
	var task struct {
		ID string `json:"ID"`
	}
	if err := json.Unmarshal([]byte(text), &task); err != nil || task.ID == "" {
		t.Fatalf("task result %q: %v", text, err)
	}
	return task.ID
}

func createdBy(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	var got *string
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT created_by FROM tasks WHERE id = $1::uuid`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		return ""
	}
	return *got
}

// The database row, not the request context, is what must carry the token name.
// This fails if protect() stops calling AnnotateRequest: created_by is then NULL.
func TestActorCreateTaskStoresTokenName(t *testing.T) {
	st := testutil.Store(t)
	endpoint := actorServer(t, st)

	idA := taskID(t, callTool(t, actorSession(t, endpoint, tokenA), "create_task", map[string]any{"title": "from alice"}))
	idB := taskID(t, callTool(t, actorSession(t, endpoint, tokenB), "create_task", map[string]any{"title": "from bob"}))

	if got := createdBy(t, st, idA); got != "alice" {
		t.Fatalf("task created with token A has created_by=%q, want alice", got)
	}
	if got := createdBy(t, st, idB); got != "bob" {
		t.Fatalf("task created with token B has created_by=%q, want bob", got)
	}
	var client string
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT coalesce(client, '') FROM task_events WHERE task_id = $1::uuid`, idA).Scan(&client); err != nil {
		t.Fatal(err)
	}
	if client != "alice" {
		t.Fatalf("creation event client=%q, want alice", client)
	}
}

func TestActorUpdateTaskEventNamesTheCaller(t *testing.T) {
	st := testutil.Store(t)
	endpoint := actorServer(t, st)

	id := taskID(t, callTool(t, actorSession(t, endpoint, tokenA), "create_task", map[string]any{"title": "shared"}))
	callTool(t, actorSession(t, endpoint, tokenB), "update_task", map[string]any{"id": id, "state": "accepted"})

	rows, err := st.Pool.Query(context.Background(),
		`SELECT to_state, coalesce(client, '') FROM task_events WHERE task_id = $1::uuid ORDER BY created_at`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var state, client string
		if err := rows.Scan(&state, &client); err != nil {
			t.Fatal(err)
		}
		got = append(got, state+":"+client)
	}
	if want := "proposed:alice,accepted:bob"; strings.Join(got, ",") != want {
		t.Fatalf("task events = %v, want %s", got, want)
	}
	if by := createdBy(t, st, id); by != "alice" {
		t.Fatalf("created_by changed to %q after bob's update, want alice", by)
	}
}

func TestActorUnauthenticatedRequestNeverReachesHandler(t *testing.T) {
	st := testutil.Store(t)
	endpoint := actorServer(t, st)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_task","arguments":{"title":"should not exist"}}}`
	for name, header := range map[string]string{
		"no header":    "",
		"wrong token":  "Bearer not-a-real-token",
		"empty token":  "Bearer ",
		"wrong scheme": "Basic " + tokenA,
	} {
		req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401", name, resp.StatusCode)
		}
	}
	for _, table := range []string{"tasks", "task_events", "change_log"} {
		var n int
		if err := st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s has %d rows after rejected requests, want 0", table, n)
		}
	}
}
