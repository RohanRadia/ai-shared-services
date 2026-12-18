package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// BUI-25 test hooks. Only the store's own tests see these.

var (
	SearchSQL           = searchSQL
	SearchByPersonSQL   = searchByPersonSQL
	SearchTxSettingsSQL = searchTxSettingsSQL
)

// MCPStatementTimeoutMS returns the production statement_timeout of the MCP
// pool (asserted as 25000).
func MCPStatementTimeoutMS() string { return mcpStatementTimeoutMS }

// SetMCPStatementTimeoutForTest lowers the MCP statement_timeout and returns
// a restore function.
func SetMCPStatementTimeoutForTest(ms string) func() {
	prev := mcpStatementTimeoutMS
	mcpStatementTimeoutMS = ms
	return func() { mcpStatementTimeoutMS = prev }
}

// MCPPoolConfig exposes the parsed MCP pool config (handler and limits).
var MCPPoolConfig = mcpPoolConfig

// ProbeDials is the number of dial attempts the probe made.
func ProbeDials(p *Probe) int64 { return p.dials.Load() }

// ProbeConfig is the probe's connection config.
func ProbeConfig(p *Probe) *pgx.ConnConfig { return p.cfg }

// RollbackBounded is the bounded deferred rollback used by search.
func RollbackBounded(ctx context.Context, tx interface {
	Rollback(context.Context) error
}) {
	rollbackBounded(ctx, tx)
}

// SetRollbackTimeoutForTest changes the rollback bound and returns a restore
// function.
func SetRollbackTimeoutForTest(d time.Duration) func() {
	prev := rollbackTimeout
	rollbackTimeout = d
	return func() { rollbackTimeout = prev }
}
