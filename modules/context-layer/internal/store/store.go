package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrLostClaim means another worker took the row before we finished.
// The caller must not mark the row failed: the new owner will process it.
var ErrLostClaim = errors.New("processing claim lost")

// Store is the Postgres access layer.
type Store struct {
	Pool *pgxpool.Pool
	// Probe is the MCP service's /readyz connection (OpenMCP only; nil
	// elsewhere). It is separate from Pool.
	Probe *Probe

	// classAElig is the dispatcher's claim-time eligibility check (AC13).
	classAElig ClassAEligibility
}

// Pool ceilings. Cloud SQL db-f1-micro allows 25 connections (about 22 usable
// after the reserved ones) across every Cloud Run instance and the worker VM.
// internal/fit checks that the sum of these maxima stays at or below 22:
//
//	5 always-on VM pools x WorkerPoolMaxConns
//	+ 2 MCP instances x (MCPQueryMaxConns + MCPProbeConns)
//	+ NotesPoolMaxConns (the VL-02 notes-sync pool) + DispatcherPoolMaxConns
//	(the MS-03/04 dispatcher pool, budgeted in MS-01, not yet opened)
//	+ JobMaxConns (one housekeeping job at a time) + MigrateMaxConns
//
// The five always-on pools are WhatsApp, processor, IMAP IDLE, sync_now and
// the calendar/contacts poller. `context pair` also opens a pool, but only
// while the session is unpaired (when the WhatsApp task has closed its store)
// or for --stay after pairing; it is not in the steady-state budget.
const (
	// DefaultMaxConns is the default pool size and the ceiling for any
	// explicit override. The MCP service no longer uses it (BUI-25): see
	// MCPQueryMaxConns and MCPProbeConns.
	DefaultMaxConns = 3
	// MCPQueryMaxConns is the MCP service's query pool (BUI-25, OpenMCP), per
	// instance, up to 2 instances.
	MCPQueryMaxConns = 2
	// MCPProbeConns is the MCP service's dedicated /readyz probe connection
	// (BUI-25, Probe), per instance. It never serves a tool call.
	MCPProbeConns = 1
	// WorkerPoolMaxConns is the default per-pool size on the worker VM.
	WorkerPoolMaxConns = 2
	// NotesPoolMaxConns is the context_notes pool the notes-sync task holds
	// when NOTES_ENABLED=true. It is counted separately from the five always-on
	// WorkerPoolMaxConns pools so the budget stays at 20.
	NotesPoolMaxConns = 2
	// DispatcherPoolMaxConns is the context_dispatcher pool the one send
	// process will hold (MS-03 mail, MS-04 WhatsApp: one process, two logical
	// channels). It is budgeted by MS-01 so the formula is 22 of 25; no code
	// opens it until MS-03/04, and it is counted separately from the five
	// always-on WorkerPoolMaxConns pools.
	DispatcherPoolMaxConns = 2
	// ApprovalPoolMaxConns is the context_approval pool of the Option P approval
	// service (MS-10): one connection, one Cloud Run instance (max_instance_count = 1).
	// Counted in the budget (23 of 25) although the service does not exist until a
	// reviewed enablement (count-gated Terraform, default off).
	ApprovalPoolMaxConns = 1
	// JobMaxConns is the ingest, process and health shapes. They are
	// sequential and need one connection.
	JobMaxConns = 1
	// MigrateMaxConns is the migrate job.
	MigrateMaxConns = 1
)

// OpenReady opens url with a pool of at most maxConns and waits up to wait for
// the database to answer `SELECT 1`. Unlike the migrator-aware open path in
// cmd/context it never calls migrations.Ensure, so a role with no privilege on
// schema_migrations (context_approval, context_r_gate, context_ops, context_dispatcher) can start.
// Only a connection failure is retried; a privilege or any other SQL error is
// returned at once, so a misconfigured role fails fast instead of looping.
func OpenReady(ctx context.Context, url string, maxConns int32, wait time.Duration) (*Store, error) {
	return openReady(ctx, wait, func() (*Store, error) { return OpenMax(ctx, url, maxConns) })
}

// OpenReadyConfig is OpenReady over a parsed pool config (the ops jobs set a
// BeforeConnect hook that supplies a Cloud SQL IAM login token as the password).
func OpenReadyConfig(ctx context.Context, cfg *pgxpool.Config, maxConns int32, wait time.Duration) (*Store, error) {
	return openReady(ctx, wait, func() (*Store, error) { return openConfig(ctx, cfg, maxConns) })
}

func openReady(ctx context.Context, wait time.Duration, open func() (*Store, error)) (*Store, error) {
	deadline := time.Now().Add(wait)
	for {
		st, err := open()
		if err == nil {
			var one int
			if err = st.Pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err == nil {
				return st, nil
			}
			st.Close()
			err = fmt.Errorf("ready: %w", err)
		}
		if !readyRetryable(err) || wait <= 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// readyRetryable is true only for a failure to reach the server, a server
// that is starting up (57P03) or out of connection slots (53300). Every other
// SQLSTATE (42501 included) is returned at once.
func readyRetryable(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "57P03" || pe.Code == "53300"
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return true
	}
	s := err.Error()
	return strings.HasPrefix(s, "connect:") || strings.HasPrefix(s, "ping:")
}

func openConfig(ctx context.Context, cfg *pgxpool.Config, max int32) (*Store, error) {
	if max <= 0 {
		max = DefaultMaxConns
	}
	if cfg.MaxConns == 0 || cfg.MaxConns > max {
		cfg.MaxConns = max
	}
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
	return &Store{Pool: pool}, nil
}

// Open connects and checks the database is reachable.
func Open(ctx context.Context, databaseURL string) (*Store, error) {
	return OpenMax(ctx, databaseURL, DefaultMaxConns)
}

// OpenMax is Open with an explicit pool ceiling. A URL pool_max_conns below
// max is honoured; anything above it is lowered to max.
func OpenMax(ctx context.Context, databaseURL string, max int32) (*Store, error) {
	if databaseURL == "" {
		return nil, errors.New("DATABASE_URL is empty")
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if max <= 0 {
		max = DefaultMaxConns
	}
	if cfg.MaxConns == 0 || cfg.MaxConns > max {
		cfg.MaxConns = max
	}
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
	return &Store{Pool: pool}, nil
}

// Close releases the pool.
func (s *Store) Close() {
	if s == nil {
		return
	}
	s.Probe.Close()
	if s.Pool != nil {
		s.Pool.Close()
	}
}

func (s *Store) withTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}
