package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BUI-25: the MCP service's database open path.
//
// pgx's default context handler only sets a socket deadline and closes the
// client side when a context ends; the Postgres backend keeps running and the
// pool refills the slot with a new backend (Security Reviewer SA-RPT-114 BUI25-M1). The
// MCP pool and its probe therefore send a server-side cancel request as soon
// as a context ends, and every MCP connection carries a 25 s statement_timeout
// as the backstop if a cancel request is lost. Nothing else in the repo sets a
// statement_timeout (TestBUI25ACD4StatementTimeoutOnlyInOpenMCP): workers and
// jobs keep their own configs, and no role default changes.

// mcpStatementTimeoutMS is the per-connection statement_timeout of every MCP
// connection, in milliseconds. Tests lower it through export_test.go.
var mcpStatementTimeoutMS = "25000"

// mcpCancelDeadlineDelay is how long after a cancel request the client gives
// up on the socket (DeadlineDelay of the cancel handler).
const mcpCancelDeadlineDelay = 2 * time.Second

// mcpContextWatcher is the BUI25-M1 handler: send a cancel request at once,
// and close the socket 2 s later if the server has not answered.
func mcpContextWatcher(c *pgconn.PgConn) ctxwatch.Handler {
	return &pgconn.CancelRequestContextWatcherHandler{Conn: c, CancelRequestDelay: 0, DeadlineDelay: mcpCancelDeadlineDelay}
}

// mcpPoolConfig parses url and applies the MCP settings after parsing, so a
// statement_timeout or pool_max_conns in the URL cannot widen them.
func mcpPoolConfig(databaseURL string) (*pgxpool.Config, error) {
	if databaseURL == "" {
		return nil, errors.New("DATABASE_URL is empty")
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if cfg.MaxConns == 0 || cfg.MaxConns > MCPQueryMaxConns {
		cfg.MaxConns = MCPQueryMaxConns
	}
	if cfg.MinConns > cfg.MaxConns {
		cfg.MinConns = cfg.MaxConns
	}
	cfg.ConnConfig.BuildContextWatcherHandler = mcpContextWatcher
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	return cfg, nil
}

// OpenMCP opens the MCP service's query pool (MCPQueryMaxConns connections)
// and its /readyz probe (one more connection, MCPProbeConns). Both use the
// BUI25-M1 cancel-request context handler and statement_timeout 25000 ms,
// set after the URL is parsed. The probe is not started: the caller runs
// Store.Probe.Start once it serves. Only cmd/context's MCP command calls this.
func OpenMCP(ctx context.Context, databaseURL string) (*Store, error) {
	cfg, err := mcpPoolConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = mcpStatementTimeoutMS
	probeCfg := cfg.ConnConfig.Copy()
	probeCfg.RuntimeParams["application_name"] = ProbeApplicationName
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Store{Pool: pool, Probe: NewProbe(probeCfg, pool)}, nil
}

// ProbeApplicationName is the application_name of the /readyz probe
// connection, so an operator can tell it from the query pool.
const ProbeApplicationName = "context-mcp-probe"

// Probe timings (BUI-25, SA-RPT-114 AC-R1/AC-R2, N1).
const (
	ProbeInterval    = 5 * time.Second  // ping period
	ProbePingTimeout = 2 * time.Second  // one ping
	ProbeStaleAfter  = 15 * time.Second // ready only if the last ok ping is newer
	ProbeDialTimeout = 10 * time.Second // reconnect dial, separate from the ping
	ProbeMaxBackoff  = 30 * time.Second // reconnect backoff ceiling
	// PoolWaitWarn is the acquire wait above which a WARN mcp.pool line is
	// logged (counts only).
	PoolWaitWarn = 2 * time.Second
)

// Probe owns one plain connection that answers /readyz. A request reads the
// cached state only; it never touches the query pool, so a saturated pool
// does not look like a database outage. A background goroutine pings every
// Interval; a failed ping drops the connection and marks the probe not ready
// at once, and the next dial waits an exponential backoff up to MaxBackoff.
type Probe struct {
	Interval    time.Duration
	PingTimeout time.Duration
	StaleAfter  time.Duration
	DialTimeout time.Duration
	MaxBackoff  time.Duration

	cfg  *pgx.ConnConfig
	pool *pgxpool.Pool // stats only, for the mcp.pool line; never acquired

	mu   sync.Mutex // guards conn
	conn *pgx.Conn

	lastOK atomic.Int64 // unix nanos of the last ok ping; 0 = not ready
	dials  atomic.Int64 // dial attempts, for tests and nothing else

	startOnce sync.Once
	stopOnce  sync.Once
	cancel    context.CancelFunc
	done      chan struct{}

	// pool wait accounting, touched only by the loop goroutine
	lastWait  time.Duration
	lastEmpty int64
}

// NewProbe returns an unstarted probe over cfg. pool may be nil.
func NewProbe(cfg *pgx.ConnConfig, pool *pgxpool.Pool) *Probe {
	return &Probe{
		Interval: ProbeInterval, PingTimeout: ProbePingTimeout, StaleAfter: ProbeStaleAfter,
		DialTimeout: ProbeDialTimeout, MaxBackoff: ProbeMaxBackoff,
		cfg: cfg, pool: pool, done: make(chan struct{}),
	}
}

// Ready reports whether the last successful ping is newer than StaleAfter.
// It is false before the first successful ping and after a failed one.
func (p *Probe) Ready() bool {
	if p == nil {
		return false
	}
	ok := p.lastOK.Load()
	return ok != 0 && time.Since(time.Unix(0, ok)) <= p.StaleAfter
}

// Start runs the ping loop until ctx ends or Close is called. Calling it
// more than once has no effect.
func (p *Probe) Start(ctx context.Context) {
	p.startOnce.Do(func() {
		ctx, p.cancel = context.WithCancel(ctx)
		go p.loop(ctx)
	})
}

// Close stops the loop, waits for it, and closes the connection.
func (p *Probe) Close() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		started := false
		p.startOnce.Do(func() { close(p.done) }) // never started: nothing to wait for
		if p.cancel != nil {
			started = true
			p.cancel()
		}
		if started {
			<-p.done
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.conn != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = p.conn.Close(ctx)
			cancel()
			p.conn = nil
		}
		p.lastOK.Store(0)
	})
}

func (p *Probe) loop(ctx context.Context) {
	defer close(p.done)
	backoff := time.Duration(0)
	var nextDial time.Time
	t := time.NewTicker(p.Interval)
	defer t.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if !time.Now().Before(nextDial) {
			if p.tick(ctx) {
				backoff = 0
				nextDial = time.Time{}
			} else {
				if backoff == 0 {
					backoff = time.Second
				} else {
					backoff *= 2
				}
				if backoff > p.MaxBackoff {
					backoff = p.MaxBackoff
				}
				nextDial = time.Now().Add(backoff)
			}
		}
		p.poolWait()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// tick pings, dialling first if there is no connection. It reports success.
func (p *Probe) tick(ctx context.Context) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil {
		p.dials.Add(1)
		dctx, cancel := context.WithTimeout(ctx, p.DialTimeout)
		c, err := pgx.ConnectConfig(dctx, p.cfg)
		cancel()
		if err != nil {
			p.lastOK.Store(0)
			slog.Warn("mcp.probe", "result", "dial_failed")
			return false
		}
		p.conn = c
	}
	pctx, cancel := context.WithTimeout(ctx, p.PingTimeout)
	err := p.conn.Ping(pctx)
	cancel()
	if err != nil {
		p.lastOK.Store(0)
		cctx, ccancel := context.WithTimeout(context.Background(), time.Second)
		_ = p.conn.Close(cctx)
		ccancel()
		p.conn = nil
		if ctx.Err() == nil {
			slog.Warn("mcp.probe", "result", "ping_failed")
		}
		return false
	}
	p.lastOK.Store(time.Now().UnixNano())
	return true
}

// poolWait logs WARN mcp.pool (counts only) when callers waited for a query
// connection for more than PoolWaitWarn on average since the last tick.
func (p *Probe) poolWait() {
	if p.pool == nil {
		return
	}
	st := p.pool.Stat()
	wait, empty := st.EmptyAcquireWaitTime(), st.EmptyAcquireCount()
	dw, de := wait-p.lastWait, empty-p.lastEmpty
	p.lastWait, p.lastEmpty = wait, empty
	if de > 0 && dw/time.Duration(de) > PoolWaitWarn {
		slog.Warn("mcp.pool",
			"acquired", st.AcquiredConns(),
			"total", st.TotalConns(),
			"max", st.MaxConns(),
			"waits", de,
			"avg_wait_ms", (dw / time.Duration(de)).Milliseconds(),
		)
	}
}
