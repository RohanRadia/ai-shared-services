package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-25 (Security Reviewer SA-RPT-114): tool deadline, cancel request, outcome,
// /readyz, semaphore. Test names map to the AC ids (TestBUI25AC<id>...).

// bui25Token builds a bearer token at runtime (no token-shaped literal).
func bui25Token(n int) string { return "bui25-" + strconv.Itoa(n*7919) }

// bui25Set lowers a package timing for one test.
func bui25Set(t *testing.T, v *time.Duration, d time.Duration) {
	t.Helper()
	prev := *v
	*v = d
	t.Cleanup(func() { *v = prev })
}

// bui25MCPStore opens the MCP pool through store.OpenMCP as context_mcp,
// tagged with application_name app. The caller holds testutil.Store.
func bui25MCPStore(t *testing.T, app string) *store.Store {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("context_mcp", "context_mcp")
	q := u.Query()
	q.Set("application_name", app)
	u.RawQuery = q.Encode()
	st, err := store.OpenMCP(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

type bui25In struct {
	Query string `json:"query,omitempty"`
}

// bui25Server builds a server whose one client holds tools, with test tools
// registered: bui_slow (blocks until its context ends), bui_sleep (runs
// SELECT pg_sleep(60) on the MCP pool).
func bui25Server(t *testing.T, st *store.Store, tools []string, slowRuns *atomic.Int64, deadlines chan<- time.Duration) (*Server, *httptest.Server, string) {
	t.Helper()
	tok := bui25Token(len(tools) + 1)
	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{
		scopedClient("bui25", tok, Scope{Tools: tools}, time.Time{}),
	}, RatePerMinute: 100000, IPRatePerMinute: 100000})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "bui_slow"}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in bui25In) (*mcpsdk.CallToolResult, any, error) {
		if slowRuns != nil {
			slowRuns.Add(1)
		}
		if dl, ok := ctx.Deadline(); ok && deadlines != nil {
			deadlines <- time.Until(dl)
		}
		<-ctx.Done()
		return nil, nil, errors.New("handler failed with " + in.Query + ": " + ctx.Err().Error())
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "bui_sleep"}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, _ bui25In) (*mcpsdk.CallToolResult, any, error) {
		if _, err := s.Store.Pool.Exec(ctx, `SELECT pg_sleep(60)`); err != nil {
			return nil, nil, err
		}
		return textResult(map[string]any{"slept": true})
	})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return s, srv, tok
}

func bui25Call(tool, args string) string {
	if args == "" {
		args = "{}"
	}
	return `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
}

// bui25Result returns isError and the text of a tools/call response.
func bui25Result(t *testing.T, body string) (bool, string) {
	t.Helper()
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	if resp.Error != nil {
		return true, resp.Error.Message
	}
	var b strings.Builder
	for _, c := range resp.Result.Content {
		b.WriteString(c.Text)
	}
	return resp.Result.IsError, b.String()
}

func TestBUI25ProductionTimings(t *testing.T) {
	if toolDeadline != 30*time.Second {
		t.Errorf("toolDeadline = %v, want 30s", toolDeadline)
	}
	if embedTimeout != 8*time.Second {
		t.Errorf("embedTimeout = %v, want 8s", embedTimeout)
	}
	if personSearchWait != 2*time.Second {
		t.Errorf("personSearchWait = %v, want 2s", personSearchWait)
	}
	if compensateTimeout != 5*time.Second {
		t.Errorf("compensateTimeout = %v, want 5s", compensateTimeout)
	}
}

// AC-D5: the embed sub-deadline is at most 8 s and an embedder that hangs
// falls back to full text; sync_now's wait fits under the tool deadline.
func TestBUI25ACD5EmbedSubDeadlineAndSyncWait(t *testing.T) {
	if embedTimeout > 8*time.Second {
		t.Fatalf("embedTimeout %v > 8s", embedTimeout)
	}
	if !(syncWaitMax < toolDeadline-3*time.Second) {
		t.Fatalf("syncWaitMax %v must be < toolDeadline %v - 3s", syncWaitMax, toolDeadline)
	}
	st := testutil.Store(t)
	ctx := context.Background()
	if _, err := st.Pool.Exec(ctx, `WITH r AS (
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('email', 'bui25-d5', '{}', 'h', now(), 'done') RETURNING id)
		INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at)
		SELECT r.id, 'email', 'bui25-d5', 'email', 'loft project', 'the loft project plan', now() FROM r`); err != nil {
		t.Fatal(err)
	}
	bui25Set(t, &embedTimeout, 150*time.Millisecond)
	hang := &bui25HangEmbedder{}
	s := New(st, hang, AuthConfig{})
	start := time.Now()
	res, _, err := s.search(ctx, nil, searchIn{Query: "loft project"})
	if err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("search waited %v for the embedder", el)
	}
	if !strings.Contains(res.Content[0].(*mcpsdk.TextContent).Text, "loft project") {
		t.Fatal("full-text fallback returned nothing")
	}
	if d := hang.deadline.Load(); d == 0 || time.Duration(d) > embedTimeout+50*time.Millisecond {
		t.Fatalf("embedder ctx deadline %v, want <= embedTimeout", time.Duration(d))
	}
}

type bui25HangEmbedder struct{ deadline atomic.Int64 }

func (h *bui25HangEmbedder) Dimensions() int { return 768 }
func (h *bui25HangEmbedder) Embed(ctx context.Context, _ []string) ([][]float32, error) {
	if dl, ok := ctx.Deadline(); ok {
		h.deadline.Store(int64(time.Until(dl)))
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// AC-D1: the deadline is applied in scopeMiddleware after the permission
// check and to tools/call only; render() runs inside the handler on the
// same context.
func TestBUI25ACD1DeadlineAfterPermissionCoversHandler(t *testing.T) {
	bui25Set(t, &toolDeadline, 300*time.Millisecond)
	var runs atomic.Int64
	dl := make(chan time.Duration, 4)
	// Client holds only source_health: bui_slow is refused before any deadline.
	_, srv, tok := bui25Server(t, nil, []string{"source_health"}, &runs, dl)
	status, body := rpc(t, srv.URL, tok, bui25Call("bui_slow", ""))
	if status != http.StatusForbidden || !strings.Contains(body, errToolNotPermitted) || runs.Load() != 0 {
		t.Fatalf("refused call: status %d, runs %d, body %s", status, runs.Load(), body)
	}
	// SDK layer alone (no HTTP check): still refused, handler never ran.
	s2 := New(nil, embed.Hash{}, AuthConfig{})
	called := false
	next := func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		called = true
		return nil, nil
	}
	_, err := s2.scopeMiddleware(next)(context.Background(), "tools/call", &mcpsdk.CallToolRequest{Params: &mcpsdk.CallToolParamsRaw{Name: "bui_slow"}})
	if err == nil || called {
		t.Fatal("an unpermitted call reached the handler")
	}
	// tools/list gets no deadline.
	var listDeadline bool
	s2.scopeMiddleware(func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		_, listDeadline = ctx.Deadline()
		return &mcpsdk.ListToolsResult{}, nil
	})(context.Background(), "tools/list", &mcpsdk.ListToolsRequest{})
	if listDeadline {
		t.Fatal("tools/list got the tool deadline")
	}
	// A permitted call: the handler's context carries the deadline.
	_, srv2, tok2 := bui25Server(t, nil, []string{"bui_slow"}, &runs, dl)
	start := time.Now()
	_, body = rpc(t, srv2.URL, tok2, bui25Call("bui_slow", ""))
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("call took %v with a 300 ms deadline", el)
	}
	select {
	case d := <-dl:
		if d <= 0 || d > toolDeadline {
			t.Fatalf("handler deadline %v, want within %v", d, toolDeadline)
		}
	default:
		t.Fatal("handler context had no deadline")
	}
	if isErr, text := bui25Result(t, body); !isErr || text != "timed out" {
		t.Fatalf("got %v %q, want tool error \"timed out\"", isErr, text)
	}
}

// AC-D6: a timeout logs outcome=timeout and neither the error text nor the
// arguments; ok, tool_error and the refused path log their fixed values.
func TestBUI25ACD6TimeoutAuditOutcome(t *testing.T) {
	bui25Set(t, &toolDeadline, 200*time.Millisecond)
	buf := captureLogs(t)
	st := testutil.Store(t)
	_, srv, tok := bui25Server(t, st, []string{"bui_slow", "source_health", "get_document"}, nil, nil)
	_, body := rpc(t, srv.URL, tok, bui25Call("bui_slow", `{"query":"`+secretArg+`"}`))
	if strings.Contains(body, secretArg) || strings.Contains(body, "deadline") {
		t.Fatalf("timeout result leaked handler text: %s", body)
	}
	rpc(t, srv.URL, tok, bui25Call("source_health", ""))
	rpc(t, srv.URL, tok, bui25Call("get_document", `{"id":"not-a-uuid"}`))
	rpc(t, srv.URL, tok, bui25Call("search", `{"query":"x"}`)) // not permitted: 403
	want := map[string]string{"bui_slow": outcomeTimeout, "source_health": outcomeOK, "get_document": outcomeToolError, "search": outcomeToolError}
	lines := auditLines(t, buf)
	if len(lines) != 4 {
		t.Fatalf("%d audit lines: %s", len(lines), buf.String())
	}
	for _, l := range lines {
		tool, _ := l["tool"].(string)
		if l["outcome"] != want[tool] {
			t.Errorf("%s: outcome %v, want %s", tool, l["outcome"], want[tool])
		}
		for k := range l {
			switch k {
			case "time", "level", "msg", "client", "tool", "status", "result_bytes", "remote_ip", "duration_ms", "outcome":
			default:
				t.Errorf("unexpected audit field %q", k)
			}
		}
	}
	log := buf.String()
	for _, bad := range []string{secretArg, "deadline exceeded", "handler failed", "not-a-uuid"} {
		if strings.Contains(log, bad) {
			t.Fatalf("log carries %q: %s", bad, log)
		}
	}
}

// bui25Backends counts the MCP pool's backends (context_mcp, tagged app)
// and how many of them run pg_sleep.
func bui25Backends(t *testing.T, admin *store.Store, app string) (total, sleeping int) {
	t.Helper()
	if err := admin.Pool.QueryRow(context.Background(), `
		SELECT count(*), count(*) FILTER (WHERE state = 'active' AND query LIKE '%pg_sleep(60)%')
		FROM pg_stat_activity WHERE usename = 'context_mcp' AND application_name = $1`, app).Scan(&total, &sleeping); err != nil {
		t.Fatal(err)
	}
	return total, sleeping
}

// AC-D2 (M1): a tool call stuck in pg_sleep(60) returns at the deadline and
// its backend is gone within 3 s: the cancel request reached the server.
// The control half shows pgx's default handler leaves the backend running.
func TestBUI25ACD2CancelRequestStopsBackend(t *testing.T) {
	admin := testutil.Store(t)
	bui25Set(t, &toolDeadline, time.Second)
	st := bui25MCPStore(t, "bui25-d2")
	_, srv, tok := bui25Server(t, st, []string{"bui_sleep"}, nil, nil)
	newBefore := st.Pool.Stat().NewConnsCount()
	start := time.Now()
	_, body := rpc(t, srv.URL, tok, bui25Call("bui_sleep", ""))
	el := time.Since(start)
	if isErr, text := bui25Result(t, body); !isErr || text != "timed out" {
		t.Fatalf("got %v %q, want \"timed out\"", isErr, text)
	}
	if el > 4*time.Second {
		t.Fatalf("call returned after %v with a 1 s deadline", el)
	}
	gone := false
	for i := 0; i < 30; i++ {
		if _, n := bui25Backends(t, admin, "bui25-d2"); n == 0 {
			gone = true
			t.Logf("M1: pg_sleep backend gone %v after the call returned", time.Since(start)-el)
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !gone {
		t.Fatal("the pg_sleep backend outlived the cancelled call by 3 s: no cancel request")
	}
	// The statement was cancelled on the live connection: the pool kept it
	// and needed no new backend (the default handler destroys it instead).
	var one int
	if err := st.Pool.QueryRow(context.Background(), `SELECT 1`).Scan(&one); err != nil {
		t.Fatal(err)
	}
	if n := st.Pool.Stat().NewConnsCount() - newBefore; n != 0 {
		t.Fatalf("the cancelled call cost %d new connection(s); the cancel-request handler keeps the connection", n)
	}

	// Control: the default pgx handler (store.OpenMax) only closes the socket.
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	u, _ := url.Parse(base)
	u.User = url.UserPassword("context_mcp", "context_mcp")
	q := u.Query()
	q.Set("application_name", "bui25-d2-default")
	u.RawQuery = q.Encode()
	def, err := store.OpenMax(context.Background(), u.String(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer def.Close()
	defBefore := def.Pool.Stat().NewConnsCount()
	cctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_, _ = def.Pool.Exec(cctx, `SELECT pg_sleep(60)`)
	cancel()
	time.Sleep(3 * time.Second)
	_, orphan := bui25Backends(t, admin, "bui25-d2-default")
	_ = def.Pool.QueryRow(context.Background(), `SELECT 1`).Scan(new(int))
	// pgx v5.13.0's default path closes the connection and, from its
	// asyncClose goroutine, also sends a cancel request; the pool then dials a
	// replacement. Logged as evidence, not asserted.
	t.Logf("M1 control (default handler): %d pg_sleep backend(s) left after 3 s; new connections needed: %d",
		orphan, def.Pool.Stat().NewConnsCount()-defBefore)
	if _, err := admin.Pool.Exec(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE application_name = 'bui25-d2-default'`); err != nil {
		t.Fatal(err)
	}
}

// AC-D3 (M1): after 10 deadline-cancelled calls the MCP pool holds at most
// 3 backends and none is still sleeping. The 57014 backstop half is
// TestBUI25ACD3StatementTimeoutBackstop57014 in internal/store.
func TestBUI25ACD3TenCancelledCallsKeepBackendsBounded(t *testing.T) {
	admin := testutil.Store(t)
	bui25Set(t, &toolDeadline, time.Second)
	st := bui25MCPStore(t, "bui25-d3")
	_, srv, tok := bui25Server(t, st, []string{"bui_sleep"}, nil, nil)
	var wg sync.WaitGroup
	var timedOut atomic.Int64
	for round := 0; round < 2; round++ {
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, body := rpc(t, srv.URL, tok, bui25Call("bui_sleep", ""))
				if isErr, text := bui25Result(t, body); isErr && text == "timed out" {
					timedOut.Add(1)
				}
			}()
		}
		wg.Wait()
	}
	if timedOut.Load() != 10 {
		t.Fatalf("%d of 10 calls timed out", timedOut.Load())
	}
	time.Sleep(3 * time.Second)
	total, sleeping := bui25Backends(t, admin, "bui25-d3")
	t.Logf("AC-D3: %d context_mcp backends, %d sleeping after 10 cancelled calls", total, sleeping)
	if total > 3 || sleeping != 0 {
		t.Fatalf("backends %d (sleeping %d), want <= 3 and 0", total, sleeping)
	}
}

// AC-R1: /readyz is 503 before the first ping, 200 in < 100 ms while both
// query connections are held and 80 calls are queued, 503 within 15 s of the
// probe backend being terminated, then 200 again. Probe timings are the
// production values.
func TestBUI25ACR1ReadyzIndependentOfQueryPool(t *testing.T) {
	admin := testutil.Store(t)
	bui25Set(t, &toolDeadline, 5*time.Second)
	st := bui25MCPStore(t, "bui25-r1")
	_, srv, tok := bui25Server(t, st, []string{"source_health"}, nil, nil)
	ready := func() (int, time.Duration) {
		start := time.Now()
		resp, err := http.Get(srv.URL + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, time.Since(start)
	}
	if code, _ := ready(); code != http.StatusServiceUnavailable {
		t.Fatalf("before the first ping: %d, want 503", code)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	st.Probe.Start(ctx)
	waitFor := func(want int, within time.Duration) time.Duration {
		start := time.Now()
		for time.Since(start) < within {
			if code, _ := ready(); code == want {
				return time.Since(start)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("/readyz never returned %d within %v", want, within)
		return 0
	}
	waitFor(http.StatusOK, 5*time.Second)

	// Hold both query connections, then queue 80 calls behind them.
	hold, release := context.WithCancel(context.Background())
	var holders sync.WaitGroup
	for i := 0; i < store.MCPQueryMaxConns; i++ {
		holders.Add(1)
		go func() { defer holders.Done(); _, _ = st.Pool.Exec(hold, `SELECT pg_sleep(60)`) }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for st.Pool.Stat().AcquiredConns() < store.MCPQueryMaxConns && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	var queued sync.WaitGroup
	for i := 0; i < 80; i++ {
		queued.Add(1)
		go func() { defer queued.Done(); rpc(t, srv.URL, tok, bui25Call("source_health", "")) }()
	}
	time.Sleep(500 * time.Millisecond)
	var worst time.Duration
	for i := 0; i < 10; i++ {
		code, el := ready()
		if code != http.StatusOK {
			t.Fatalf("saturated pool: /readyz %d, want 200", code)
		}
		worst = max(worst, el)
	}
	if worst >= 100*time.Millisecond {
		t.Fatalf("saturated pool: /readyz took %v, want < 100 ms", worst)
	}
	t.Logf("AC-R1: pool %d/%d acquired, 80 queued, /readyz 200 worst %v", st.Pool.Stat().AcquiredConns(), store.MCPQueryMaxConns, worst)
	release()
	holders.Wait()
	queued.Wait()

	// Terminate the probe backend.
	var killed int
	if err := admin.Pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE pg_terminate_backend(pid))
		FROM pg_stat_activity WHERE usename = 'context_mcp' AND application_name = $1`, store.ProbeApplicationName).Scan(&killed); err != nil || killed != 1 {
		t.Fatalf("terminated %d probe backends (%v), want 1", killed, err)
	}
	t.Logf("AC-R1: 503 %v after the probe backend was terminated", waitFor(http.StatusServiceUnavailable, 15*time.Second))
	t.Logf("AC-R1: 200 again %v after that (reconnect)", waitFor(http.StatusOK, 20*time.Second))
}

// AC-B2: one person-filtered search per instance; a second gets busy within
// personSearchWait (logged outcome=busy); an unfiltered search is not held.
func TestBUI25ACB2OnePersonSearchPerInstance(t *testing.T) {
	bui25Set(t, &personSearchWait, 200*time.Millisecond)
	buf := captureLogs(t)
	st := testutil.Store(t)
	s, srv, tok := bui25Server(t, st, []string{"search"}, nil, nil)
	pid := uuid.New().String()
	s.personSem <- struct{}{} // a person-filtered search is in flight
	start := time.Now()
	_, body := rpc(t, srv.URL, tok, bui25Call("search", `{"query":"loft","person_id":"`+pid+`"}`))
	el := time.Since(start)
	if isErr, text := bui25Result(t, body); !isErr || text != "busy" {
		t.Fatalf("second person search: %v %q, want busy", isErr, text)
	}
	if el > 2*time.Second {
		t.Fatalf("busy after %v, want <= 2 s", el)
	}
	if _, body := rpc(t, srv.URL, tok, bui25Call("search", `{"query":"loft"}`)); strings.Contains(body, "busy") {
		t.Fatal("an unfiltered search was held by the person semaphore")
	}
	<-s.personSem
	if isErr, text := bui25Result(t, func() string {
		_, b := rpc(t, srv.URL, tok, bui25Call("search", `{"query":"loft","person_id":"`+pid+`"}`))
		return b
	}()); isErr {
		t.Fatalf("person search after release: %q", text)
	}
	if len(s.personSem) != 0 {
		t.Fatal("the semaphore was not released")
	}
	var outs []string
	for _, l := range auditLines(t, buf) {
		outs = append(outs, l["outcome"].(string))
	}
	if strings.Join(outs, ",") != "busy,ok,ok" {
		t.Fatalf("outcomes %v, want busy,ok,ok", outs)
	}
	// Two real concurrent person searches never overlap.
	var inFlight, peak atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := s.acquirePersonSearch(context.Background())
			if err != nil {
				return
			}
			if n := inFlight.Add(1); n > peak.Load() {
				peak.Store(n)
			}
			time.Sleep(20 * time.Millisecond)
			inFlight.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if peak.Load() != 1 {
		t.Fatalf("peak concurrent person searches %d, want 1", peak.Load())
	}
}

// AC-D7: the route-failure withdrawal runs on a context detached from an
// expired tool deadline, and actually cancels the draft.
func TestBUI25ACD7CompensationRunsAfterDeadline(t *testing.T) {
	_ = testutil.Store(t)
	mcpStore := testutil.OpenRole(t, "context_mcp", 2)
	d, err := mcpStore.CreateDraft(context.Background(), "bui25-drafter", "bui25-d7", "email", "email_new", "A",
		json.RawMessage(`{"to":"bui25"}`), json.RawMessage(`{"text":"x"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithTimeout(store.WithActor(context.Background(), "bui25-drafter"), time.Nanosecond)
	defer cancel()
	<-expired.Done()
	var sawErr error
	var sawActor string
	var sawDeadline time.Duration
	compensate(expired, func(c context.Context) {
		sawErr = c.Err()
		sawActor = store.Actor(c)
		if dl, ok := c.Deadline(); ok {
			sawDeadline = time.Until(dl)
		}
		if _, err := mcpStore.CancelDraft(c, d.ID, "bui25-drafter"); err != nil {
			t.Errorf("cancel: %v", err)
		}
	})
	if sawErr != nil || sawActor != "bui25-drafter" || sawDeadline <= 0 || sawDeadline > compensateTimeout {
		t.Fatalf("compensation ctx err=%v actor=%q deadline=%v", sawErr, sawActor, sawDeadline)
	}
	got, found, err := mcpStore.GetDraft(context.Background(), d.ID, "bui25-drafter")
	if err != nil || !found || got.State != "cancelled" {
		t.Fatalf("draft state %q found=%v err=%v, want cancelled", got.State, found, err)
	}
	src, err := os.ReadFile("draft.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "compensate(ctx, func(cctx context.Context) { _, _ = s.Store.CancelDraft(cctx, dr.ID, client) })") ||
		strings.Contains(string(src), "s.Store.CancelDraft(ctx, dr.ID, client)") {
		t.Fatal("draft.go: the route-failure CancelDraft must go through compensate")
	}
}
