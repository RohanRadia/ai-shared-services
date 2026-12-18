package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"
)

// outboxItemStateColumns is the exact set of named columns returned by
// outbox.outbox_item_state(). The command prints only these; it never
// selects bodies, recipients, raw MIME, Message-ID or secrets.
var outboxItemStateColumns = []string{
	"slot", "state", "result_code", "consumed_at",
	"created_at", "bound_at", "approved_at", "claimed_at",
	"sent_at", "terminal_at", "lease_until", "hash",
}

const outboxItemStateQuery = `SELECT slot, state, result_code, consumed_at, created_at, bound_at, approved_at, claimed_at, sent_at, terminal_at, lease_until, hash FROM outbox.outbox_item_state()`

type outboxItemStateRow struct {
	Slot       int16      `json:"slot"`
	State      *string    `json:"state"`
	ResultCode *string    `json:"result_code"`
	ConsumedAt *time.Time `json:"consumed_at"`
	CreatedAt  *time.Time `json:"created_at"`
	BoundAt    *time.Time `json:"bound_at"`
	ApprovedAt *time.Time `json:"approved_at"`
	ClaimedAt  *time.Time `json:"claimed_at"`
	SentAt     *time.Time `json:"sent_at"`
	TerminalAt *time.Time `json:"terminal_at"`
	LeaseUntil *time.Time `json:"lease_until"`
	Hash       *string    `json:"hash"`
}

// cmdOutboxItemState is a SELECT-only command. It connects as
// context_retention via DATABASE_URL_RETENTION (same resolver as
// housekeeping --mode=retention) and prints the named columns of
// outbox.outbox_item_state(). It does not purge, enable, or migrate.
//
// Invoke on the existing housekeeping-retain job (which already mounts
// database-url-retention/latest) with an args override, for example:
//
//	gcloud run jobs execute housekeeping-retain --region europe-west2 --args=outbox-item-state --wait
//
// Never run housekeeping-retain with its default args for this check:
// those are `housekeeping --mode=retention` and would purge.
func cmdOutboxItemState(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("outbox-item-state", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("outbox-item-state: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("outbox-item-state: unexpected arguments")
	}
	st, err := openRetentionStore(ctx)
	if err != nil {
		return fmt.Errorf("outbox-item-state: needs DATABASE_URL_RETENTION (context_retention): %w", err)
	}
	defer st.Close()
	rows, err := st.Pool.Query(ctx, outboxItemStateQuery)
	if err != nil {
		return fmt.Errorf("outbox-item-state: %w", err)
	}
	defer rows.Close()
	var outRows []outboxItemStateRow
	for rows.Next() {
		var r outboxItemStateRow
		if err := rows.Scan(&r.Slot, &r.State, &r.ResultCode, &r.ConsumedAt, &r.CreatedAt, &r.BoundAt, &r.ApprovedAt, &r.ClaimedAt, &r.SentAt, &r.TerminalAt, &r.LeaseUntil, &r.Hash); err != nil {
			return fmt.Errorf("outbox-item-state: %w", err)
		}
		outRows = append(outRows, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("outbox-item-state: %w", err)
	}
	if outRows == nil {
		outRows = []outboxItemStateRow{}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(outRows)
}

func cmdOutboxItemStateStdout(ctx context.Context, args []string) error {
	return cmdOutboxItemState(ctx, args, os.Stdout)
}
