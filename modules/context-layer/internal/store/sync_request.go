package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrRateLimited means the database refused a sync request because the
// requester or the table is over its limit (trigger message "rate_limited").
var ErrRateLimited = errors.New("sync request rate limited")

// SyncSources is the legacy iCloud allowlist. The VL-00 "existing" scope
// template is built from it, so it must stay iCloud only: mail clients do not
// gain notes or reconcile sync sources. WhatsApp is deliberately absent.
var SyncSources = []string{"icloud_mail", "icloud_calendar", "icloud_contacts"}

// AllSyncSources is every value the sync_requests.source CHECK accepts:
// the iCloud sources plus notes and reconcile (VL-01). A client still needs
// the source in its own sync_sources scope.
var AllSyncSources = []string{"icloud_mail", "icloud_calendar", "icloud_contacts", "notes", "reconcile"}

// IsSyncSource reports whether s is a valid sync_now source.
func IsSyncSource(s string) bool {
	for _, v := range AllSyncSources {
		if v == s {
			return true
		}
	}
	return false
}

var requesterRE = regexp.MustCompile(`^[a-z0-9_.:-]{1,64}$`)

// ValidRequester matches the table CHECK on sync_requests.requester.
func ValidRequester(s string) bool { return requesterRE.MatchString(s) }

// SyncRequest is one row of sync_requests.
type SyncRequest struct {
	ID          int64
	Source      string
	Requester   string
	RequestedAt time.Time
	Status      string
	StartedAt   *time.Time
	FinishedAt  *time.Time
	ResultCode  string
	ItemsNew    int
}

const syncCols = `id, source, requester, requested_at, status, started_at, finished_at, coalesce(result_code, ''), coalesce(items_new, 0)`

func scanSync(row pgx.Row) (SyncRequest, error) {
	var r SyncRequest
	err := row.Scan(&r.ID, &r.Source, &r.Requester, &r.RequestedAt, &r.Status,
		&r.StartedAt, &r.FinishedAt, &r.ResultCode, &r.ItemsNew)
	return r, err
}

// CreateSyncRequest inserts (source, requester) and nothing else. If a request
// for the source is already open, the open row is returned and coalesced is
// true. A rate-limit refusal from the database is ErrRateLimited.
func (s *Store) CreateSyncRequest(ctx context.Context, source, requester string) (id int64, coalesced bool, err error) {
	err = s.Pool.QueryRow(ctx,
		`INSERT INTO sync_requests (source, requester) VALUES ($1, $2) RETURNING id`,
		source, requester).Scan(&id)
	if err == nil {
		return id, false, nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		if pe.Message == "rate_limited" {
			return 0, false, ErrRateLimited
		}
		if pe.Code == "23505" && pe.ConstraintName == "sync_requests_one_open" {
			qerr := s.Pool.QueryRow(ctx,
				`SELECT id FROM sync_requests WHERE source = $1 AND status IN ('pending','running') ORDER BY id LIMIT 1`,
				source).Scan(&id)
			if qerr == nil {
				return id, true, nil
			}
			if errors.Is(qerr, pgx.ErrNoRows) {
				// The open request finished between the insert and the read.
				// Insert once more rather than report an error.
				return s.createOnce(ctx, source, requester)
			}
			return 0, false, fmt.Errorf("sync request lookup: %w", qerr)
		}
	}
	return 0, false, fmt.Errorf("sync request insert: %w", err)
}

func (s *Store) createOnce(ctx context.Context, source, requester string) (int64, bool, error) {
	var id int64
	err := s.Pool.QueryRow(ctx,
		`INSERT INTO sync_requests (source, requester) VALUES ($1, $2) RETURNING id`,
		source, requester).Scan(&id)
	if err == nil {
		return id, false, nil
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Message == "rate_limited" {
		return 0, false, ErrRateLimited
	}
	return 0, false, fmt.Errorf("sync request insert: %w", err)
}

// GetSyncRequest reads one request by id. It returns pgx.ErrNoRows when absent.
func (s *Store) GetSyncRequest(ctx context.Context, id int64) (SyncRequest, error) {
	return scanSync(s.Pool.QueryRow(ctx, `SELECT `+syncCols+` FROM sync_requests WHERE id = $1`, id))
}

// ClaimSyncRequest takes the oldest pending row with FOR UPDATE SKIP LOCKED and
// marks it running. ok is false when nothing is pending.
func (s *Store) ClaimSyncRequest(ctx context.Context) (req SyncRequest, ok bool, err error) {
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `
			SELECT id FROM sync_requests WHERE status = 'pending'
			ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1`).Scan(&id); err != nil {
			return err
		}
		r, err := scanSync(tx.QueryRow(ctx, `
			UPDATE sync_requests SET status = 'running', started_at = now()
			WHERE id = $1 RETURNING `+syncCols, id))
		if err != nil {
			return err
		}
		req = r
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SyncRequest{}, false, nil
	}
	if err != nil {
		return SyncRequest{}, false, fmt.Errorf("claim sync request: %w", err)
	}
	return req, true, nil
}

// FinishSyncRequest writes the outcome of a running request. Only the columns
// the writer role may update are touched. It is a no-op on a row that is not
// running, so a reaped request is not resurrected.
func (s *Store) FinishSyncRequest(ctx context.Context, id int64, status, resultCode string, itemsNew int) error {
	if status != "done" && status != "failed" {
		return fmt.Errorf("finish sync request: bad status %q", status)
	}
	if itemsNew < 0 {
		itemsNew = 0
	}
	if itemsNew > 100000 {
		itemsNew = 100000
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE sync_requests
		SET status = $2, finished_at = now(), result_code = $3, items_new = $4
		WHERE id = $1 AND status = 'running'`, id, status, resultCode, itemsNew)
	if err != nil {
		return fmt.Errorf("finish sync request %d: %w", id, err)
	}
	return nil
}

// ReapStuckSyncRequests fails rows left 'running' longer than olderThan (a
// worker that died mid-delta), so the one-open-per-source index cannot wedge.
// It returns the number of rows closed.
func (s *Store) ReapStuckSyncRequests(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE sync_requests
		SET status = 'failed', finished_at = now(), result_code = 'source_error', items_new = 0
		WHERE status = 'running' AND started_at < now() - make_interval(secs => $1)`,
		olderThan.Seconds())
	if err != nil {
		return 0, fmt.Errorf("reap sync requests: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Listen runs LISTEN on channel with a dedicated connection and calls hint for
// every notification. The payload is discarded: a notification is only a nudge
// to re-read the table. It blocks until ctx ends or the connection fails.
// Only the worker uses it; the MCP package must not.
func (s *Store) Listen(ctx context.Context, channel string, hint func()) error {
	if !regexp.MustCompile(`^[a-z_]{1,63}$`).MatchString(channel) {
		return fmt.Errorf("listen: bad channel name")
	}
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("listen acquire: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		return fmt.Errorf("listen %s: %w", channel, err)
	}
	for {
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A broken connection must not go back into the pool.
			_ = conn.Conn().Close(context.Background())
			return fmt.Errorf("listen %s: %w", channel, err)
		}
		hint()
	}
}

// PruneSyncRequests deletes finished sync_requests rows requested before cutoff
// and returns how many went. It needs DELETE, which only context_retention has.
// Open (pending or running) rows are never removed.
func (s *Store) PruneSyncRequests(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := s.Pool.Exec(ctx,
		`DELETE FROM sync_requests WHERE requested_at < $1 AND status IN ('done','failed')`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune sync_requests: %w", err)
	}
	return tag.RowsAffected(), nil
}
