package store_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// bui25RoleURL is the test database URL as role (local password = role
// name) with an application_name tag, plus extra query parameters.
func bui25RoleURL(t *testing.T, role, app string, extra map[string]string) string {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, role)
	q := u.Query()
	q.Set("application_name", app)
	for k, v := range extra {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func TestBUI25ProductionStoreTimings(t *testing.T) {
	if got := store.MCPStatementTimeoutMS(); got != "25000" {
		t.Errorf("MCP statement_timeout = %s, want 25000", got)
	}
	if store.MCPQueryMaxConns != 2 || store.MCPProbeConns != 1 || store.DefaultMaxConns != 3 {
		t.Errorf("pool constants %d/%d/%d, want 2/1/3", store.MCPQueryMaxConns, store.MCPProbeConns, store.DefaultMaxConns)
	}
	if store.ProbeInterval != 5*time.Second || store.ProbePingTimeout != 2*time.Second ||
		store.ProbeStaleAfter != 15*time.Second || store.ProbeDialTimeout < 10*time.Second ||
		store.ProbeMaxBackoff != 30*time.Second || store.PoolWaitWarn != 2*time.Second {
		t.Error("probe timings differ from SA-RPT-114 (5 s / 2 s / 15 s / >=10 s dial / 30 s backoff / 2 s pool warn)")
	}
	want := `SELECT set_config('statement_timeout', '20000', true), set_config('plan_cache_mode', 'force_custom_plan', true)`
	if store.SearchTxSettingsSQL != want {
		t.Errorf("search tx settings = %q", store.SearchTxSettingsSQL)
	}
}

// AC-D4 / M1: OpenMCP's settings win over the URL, on the pool and on the
// probe connection, and the cancel-request handler is installed.
func TestBUI25ACD4OpenMCPOverridesURLAndSetsHandler(t *testing.T) {
	_ = testutil.Store(t)
	ctx := context.Background()
	u := bui25RoleURL(t, "context_mcp", "bui25-d4", map[string]string{"statement_timeout": "99999", "pool_max_conns": "9"})
	cfg, err := store.MCPPoolConfig(u)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != store.MCPQueryMaxConns {
		t.Errorf("MaxConns = %d, want %d", cfg.MaxConns, store.MCPQueryMaxConns)
	}
	if h := cfg.ConnConfig.BuildContextWatcherHandler(nil); h == nil {
		t.Fatal("no handler")
	} else if _, ok := h.(*pgconn.CancelRequestContextWatcherHandler); !ok {
		t.Fatalf("handler %T, want *pgconn.CancelRequestContextWatcherHandler", h)
	} else if c := h.(*pgconn.CancelRequestContextWatcherHandler); c.CancelRequestDelay != 0 || c.DeadlineDelay != 2*time.Second {
		t.Fatalf("handler delays %v/%v, want 0/2s", c.CancelRequestDelay, c.DeadlineDelay)
	}
	st, err := store.OpenMCP(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var got string
	if err := st.Pool.QueryRow(ctx, `SHOW statement_timeout`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "25s" {
		t.Errorf("pool statement_timeout = %s, want 25s (URL said 99999)", got)
	}
	if st.Pool.Config().MaxConns != store.MCPQueryMaxConns {
		t.Errorf("pool max %d", st.Pool.Config().MaxConns)
	}
	st.Probe.Interval = 100 * time.Millisecond
	st.Probe.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !st.Probe.Ready() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !st.Probe.Ready() {
		t.Fatal("probe never ready")
	}
	admin := testutil.OpenRole(t, "context", 1)
	var n int
	if err := admin.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
		WHERE application_name = $1 AND usename = 'context_mcp'`, store.ProbeApplicationName).Scan(&n); err != nil || n != 1 {
		t.Fatalf("probe backends = %d (%v), want 1", n, err)
	}
	pc := store.ProbeConfig(st.Probe)
	if pc.RuntimeParams["statement_timeout"] != "25000" {
		t.Errorf("probe statement_timeout = %q, want 25000", pc.RuntimeParams["statement_timeout"])
	}
	if _, ok := pc.BuildContextWatcherHandler(nil).(*pgconn.CancelRequestContextWatcherHandler); !ok {
		t.Error("probe connection lacks the cancel-request handler")
	}
}

// AC-D3 (second half): with no client-side cancel at all, the server's
// statement_timeout ends the statement with SQLSTATE 57014. The timeout is
// lowered for the test; TestBUI25ProductionStoreTimings pins 25000.
func TestBUI25ACD3StatementTimeoutBackstop57014(t *testing.T) {
	_ = testutil.Store(t)
	restore := store.SetMCPStatementTimeoutForTest("1500")
	defer restore()
	st, err := store.OpenMCP(context.Background(), bui25RoleURL(t, "context_mcp", "bui25-d3b", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Now()
	// context.Background: the cancel-request path never fires, only the
	// server-side backstop can stop this statement.
	_, err = st.Pool.Exec(context.Background(), `SELECT pg_sleep(60)`)
	el := time.Since(start)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "57014" {
		t.Fatalf("err = %v, want SQLSTATE 57014", err)
	}
	if el < time.Second || el > 10*time.Second {
		t.Fatalf("statement ended after %v, want about 1.5 s", el)
	}
	// The pool connection survives a statement timeout.
	var one int
	if err := st.Pool.QueryRow(context.Background(), `SELECT 1`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("pool unusable after 57014: %v", err)
	}
}

// AC-R1 (store half): not ready before the first ping, ready after it, and
// not ready once the last success is older than StaleAfter.
func TestBUI25ACR1ProbeReadyBeforeFirstPingAndStale(t *testing.T) {
	_ = testutil.Store(t)
	ctx := context.Background()
	st, err := store.OpenMCP(ctx, bui25RoleURL(t, "context_mcp", "bui25-r1s", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := st.Probe
	if p.Ready() {
		t.Fatal("ready before the first ping")
	}
	p.Interval = time.Hour // one ping, then none
	p.StaleAfter = 400 * time.Millisecond
	p.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !p.Ready() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !p.Ready() {
		t.Fatal("not ready after the first ping")
	}
	time.Sleep(600 * time.Millisecond)
	if p.Ready() {
		t.Fatal("still ready with the last success older than StaleAfter")
	}
	var nilProbe *store.Probe
	if nilProbe.Ready() {
		t.Fatal("a nil probe is ready")
	}
}

// AC-R2: the loop stops on Close and on ctx cancel (no goroutine left), and
// a failing dial backs off exponentially instead of dialling every tick.
func TestBUI25ACR2ProbeStopsAndBacksOff(t *testing.T) {
	_ = testutil.Store(t)
	settle := func() int {
		runtime.GC()
		time.Sleep(200 * time.Millisecond)
		return runtime.NumGoroutine()
	}
	base := settle()

	ctx := context.Background()
	for i, stop := range []string{"close", "ctx"} {
		cfg, err := pgx.ParseConfig(bui25RoleURL(t, "context_mcp", "bui25-r2", nil))
		if err != nil {
			t.Fatal(err)
		}
		p := store.NewProbe(cfg, nil)
		p.Interval = 20 * time.Millisecond
		cctx, cancel := context.WithCancel(ctx)
		p.Start(cctx)
		p.Start(cctx) // idempotent
		deadline := time.Now().Add(5 * time.Second)
		for !p.Ready() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !p.Ready() {
			t.Fatalf("%d: never ready", i)
		}
		if stop == "ctx" {
			cancel()
			time.Sleep(100 * time.Millisecond)
		}
		p.Close()
		p.Close() // idempotent
		cancel()
		if p.Ready() {
			t.Fatalf("%s: ready after Close", stop)
		}
	}
	// A probe that was never started closes at once.
	cfg, _ := pgx.ParseConfig(bui25RoleURL(t, "context_mcp", "bui25-r2", nil))
	store.NewProbe(cfg, nil).Close()

	if got := settle(); got > base {
		t.Fatalf("goroutines %d after stop, %d before: the probe leaked", got, base)
	}

	// Backoff: an unreachable server with a 20 ms tick dials at t=0, then
	// after 1 s, then after 2 s more: at most 3 dials in 2.5 s, not ~125.
	bad, err := pgx.ParseConfig("postgres://u:p@127.0.0.1:1/x?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	p := store.NewProbe(bad, nil)
	p.Interval = 20 * time.Millisecond
	p.Start(ctx)
	time.Sleep(2500 * time.Millisecond)
	p.Close()
	if n := store.ProbeDials(p); n < 2 || n > 3 {
		t.Fatalf("%d dials in 2.5 s, want 2-3 (exponential backoff from 1 s)", n)
	}
	if p.Ready() {
		t.Fatal("ready against an unreachable server")
	}
	if p.DialTimeout != 10*time.Second || p.PingTimeout != 2*time.Second || p.DialTimeout <= p.PingTimeout {
		t.Fatal("the dial must use its own timeout (>= 10 s), not the 2 s ping timeout")
	}
}
