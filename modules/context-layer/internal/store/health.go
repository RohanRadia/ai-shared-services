package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Health is one row of source_health.
type Health struct {
	Source        string
	Status        string
	LastSuccessAt *time.Time
	LastErrorAt   *time.Time
	LastError     string
	LastRunLanded int
	ItemsLanded   int64
	LagSeconds    *int64
	UpdatedAt     time.Time
	// DegradedDetail is set after data was deliberately skipped. It stays until
	// ClearDegraded; a clean run does not reset it.
	DegradedDetail string
	// Quarantined counts items that could not be landed and were passed
	// (SA-445). QuarantineHaltedAt is set when too many were, and the
	// source then refuses to pull until the owner clears it.
	Quarantined        int64
	QuarantineHaltedAt *time.Time
	// PendingUIDs is how many items are deferred and not yet skipped
	// (IMAP listed-but-not-returned or incomplete body). OldestPendingAt
	// is the first_seen of the oldest of those. LastRunDeferred is how
	// many UIDs received a deferral confirmation in the last pull.
	PendingUIDs     int
	OldestPendingAt *time.Time
	LastRunDeferred int
}

// RecordSuccess marks a source healthy and adds landed to the running total.
// A source with a degraded_detail stays degraded.
func (s *Store) RecordSuccess(ctx context.Context, source string, landed int) error {
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO source_health (source, status, last_success_at, last_error, last_run_landed, items_landed, lag_seconds, updated_at)
		VALUES ($1, 'ok', now(), NULL, $2::integer, $2::integer, 0, now())
		ON CONFLICT (source) DO UPDATE SET
			status = CASE WHEN source_health.degraded_detail IS NULL THEN 'ok' ELSE 'degraded' END,
			last_success_at = now(),
			last_error = NULL,
			last_run_landed = EXCLUDED.last_run_landed,
			items_landed = source_health.items_landed + EXCLUDED.last_run_landed,
			lag_seconds = 0,
			updated_at = now()
	`, source, landed)
	if err != nil {
		return fmt.Errorf("record success %s: %w", source, err)
	}
	return nil
}

// RecordPending stores the deferred-UID view for a source after a pull.
// count is the outstanding pending set; deferredThisRun is how many UIDs
// were confirmed or newly deferred in that pull. A nil oldest clears the
// timestamp.
func (s *Store) RecordPending(ctx context.Context, source string, count int, oldest *time.Time, deferredThisRun int) error {
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO source_health (source, status, pending_uids, oldest_pending_at, last_run_deferred, updated_at)
		VALUES ($1, 'unknown', $2, $3, $4, now())
		ON CONFLICT (source) DO UPDATE SET
			pending_uids = EXCLUDED.pending_uids,
			oldest_pending_at = EXCLUDED.oldest_pending_at,
			last_run_deferred = EXCLUDED.last_run_deferred,
			updated_at = now()
	`, source, count, oldest, deferredThisRun)
	if err != nil {
		return fmt.Errorf("record pending %s: %w", source, err)
	}
	return nil
}

// RecordDegraded stores the degraded detail (UIDs only). A source that is
// currently in error keeps that status; the next clean run shows degraded.
func (s *Store) RecordDegraded(ctx context.Context, source, detail string) error {
	if len(detail) > 2000 {
		detail = detail[:2000]
	}
	detail = SanitizeText(detail)
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO source_health (source, status, degraded_detail, updated_at)
		VALUES ($1, 'degraded', $2, now())
		ON CONFLICT (source) DO UPDATE SET
			degraded_detail = EXCLUDED.degraded_detail,
			status = CASE WHEN source_health.status IN ('ok', 'unknown', 'degraded') THEN 'degraded' ELSE source_health.status END,
			updated_at = now()
	`, source, detail)
	if err != nil {
		return fmt.Errorf("record degraded %s: %w", source, err)
	}
	return nil
}

// ClearDegraded clears degraded_detail and, if the status is only
// degraded, sets it back to ok. It does not touch the checkpoint.
// Called by a successful pull with no unacknowledged skipped UIDs, and
// by the reviewed ops/migrator acknowledgement SQL. --reset-checkpoint
// also calls it, but that path additionally zeroes UIDs and is not used
// to acknowledge historical skips.
func (s *Store) ClearDegraded(ctx context.Context, source string) error {
	_, err := s.Pool.Exec(ctx, `
		UPDATE source_health SET
			degraded_detail = NULL,
			status = CASE WHEN status = 'degraded' THEN 'ok' ELSE status END,
			updated_at = now()
		WHERE source = $1
	`, source)
	if err != nil {
		return fmt.Errorf("clear degraded %s: %w", source, err)
	}
	return nil
}

// RecordFailure marks a source as failed without clearing last_success_at.
func (s *Store) RecordFailure(ctx context.Context, source, message string) error {
	return s.recordStatus(ctx, source, "error", message)
}

// RecordStatus writes a non-success status such as not_configured or disconnected.
func (s *Store) RecordStatus(ctx context.Context, source, status, message string) error {
	return s.recordStatus(ctx, source, status, message)
}

func (s *Store) recordStatus(ctx context.Context, source, status, message string) error {
	if len(message) > 2000 {
		message = message[:2000]
	}
	// An error text can quote a NUL-bearing id; a cut can split a rune.
	message = SanitizeText(message)
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO source_health (source, status, last_error, last_error_at, lag_seconds, updated_at)
		VALUES ($1, $2, $3, now(), NULL, now())
		ON CONFLICT (source) DO UPDATE SET
			status = EXCLUDED.status,
			last_error = EXCLUDED.last_error,
			last_error_at = now(),
			lag_seconds = CASE
				WHEN source_health.last_success_at IS NULL THEN NULL
				ELSE EXTRACT(EPOCH FROM (now() - source_health.last_success_at))::bigint
			END,
			updated_at = now()
	`, source, status, message)
	if err != nil {
		return fmt.Errorf("record status %s: %w", source, err)
	}
	return nil
}

// EmailSentHealthSource is the source_health key for the bounded iCloud Sent
// folder sync (BUI-31). context_writer updates it and context_mcp reads it.
const EmailSentHealthSource = "email_sent"

// RecordSentSyncHealth mirrors the email puller's Sent sync state into
// source_health under source = 'email_sent'. When enabled is false, any
// existing row is marked 'not_configured' (no row is inserted for INBOX-only
// setups). When enabled and status is "ok", last_success_at is updated and
// degraded_detail is cleared; when degraded, degraded_detail records the code
// while preserving any prior last_success_at.
//
// coverageStart (the date-truncated UTC boundary used by the Sent sync; may
// advance only to a later boundary when a rescan or UIDVALIDITY change
// re-applies the bound, never earlier) is persisted as Unix epoch seconds in
// lag_seconds because context_mcp has SELECT on source_health (and
// intentionally no grant on checkpoints), migration 066 adds partial indexes only
// (no new columns or grants), and housekeeping observe ignores lag_seconds.
func (s *Store) RecordSentSyncHealth(ctx context.Context, enabled bool, status, reason string, lastOKAt, coverageStart time.Time) error {
	if !enabled {
		_, err := s.Pool.Exec(ctx, `
			UPDATE source_health
			SET status = 'not_configured',
			    degraded_detail = NULL,
			    last_error = NULL,
			    updated_at = now()
			WHERE source = $1
		`, EmailSentHealthSource)
		if err != nil {
			return fmt.Errorf("record sent health disabled: %w", err)
		}
		return nil
	}
	var covUnix *int64
	if !coverageStart.IsZero() {
		u := coverageStart.UTC().Unix()
		if u > 0 {
			covUnix = &u
		}
	}
	if status == "ok" {
		if lastOKAt.IsZero() {
			lastOKAt = time.Now().UTC()
		}
		_, err := s.Pool.Exec(ctx, `
			INSERT INTO source_health (source, status, last_success_at, last_error, degraded_detail, lag_seconds, updated_at)
			VALUES ($1, 'ok', $2, NULL, NULL, $3, now())
			ON CONFLICT (source) DO UPDATE SET
				status = 'ok',
				last_success_at = EXCLUDED.last_success_at,
				last_error = NULL,
				degraded_detail = NULL,
				lag_seconds = GREATEST(NULLIF(source_health.lag_seconds, 0), EXCLUDED.lag_seconds),
				updated_at = now()
		`, EmailSentHealthSource, lastOKAt.UTC(), covUnix)
		if err != nil {
			return fmt.Errorf("record sent health ok: %w", err)
		}
		return nil
	}
	reason = SanitizeText(reason)
	if len(reason) > 2000 {
		reason = reason[:2000]
	}
	var lastOK *time.Time
	if !lastOKAt.IsZero() {
		t := lastOKAt.UTC()
		lastOK = &t
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO source_health (source, status, last_success_at, degraded_detail, lag_seconds, updated_at)
		VALUES ($1, 'degraded', $2, $3, $4, now())
		ON CONFLICT (source) DO UPDATE SET
			status = 'degraded',
			last_success_at = COALESCE(EXCLUDED.last_success_at, source_health.last_success_at),
			degraded_detail = EXCLUDED.degraded_detail,
			lag_seconds = GREATEST(NULLIF(source_health.lag_seconds, 0), EXCLUDED.lag_seconds),
			updated_at = now()
	`, EmailSentHealthSource, lastOK, reason, covUnix)
	if err != nil {
		return fmt.Errorf("record sent health degraded: %w", err)
	}
	return nil
}

// HealthStatus reads one source_health row's status. found is false when the
// source has no row yet. It reads nothing else (BUI-23: the processor seeds
// its backlog reporter from it; context_processor already has SELECT).
func (s *Store) HealthStatus(ctx context.Context, source string) (string, bool, error) {
	var status string
	err := s.Pool.QueryRow(ctx, `SELECT status FROM source_health WHERE source = $1`, source).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("health status %s: %w", source, err)
	}
	return status, true, nil
}

// ListHealth returns every source health row.
func (s *Store) ListHealth(ctx context.Context) ([]Health, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT source, status, last_success_at, last_error_at, coalesce(last_error, ''),
		       last_run_landed, items_landed, lag_seconds, updated_at, coalesce(degraded_detail, ''),
		       quarantined, quarantine_halted_at, pending_uids, oldest_pending_at, last_run_deferred
		FROM source_health
		ORDER BY source
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Health
	for rows.Next() {
		var h Health
		if err := rows.Scan(&h.Source, &h.Status, &h.LastSuccessAt, &h.LastErrorAt, &h.LastError,
			&h.LastRunLanded, &h.ItemsLanded, &h.LagSeconds, &h.UpdatedAt, &h.DegradedDetail,
			&h.Quarantined, &h.QuarantineHaltedAt, &h.PendingUIDs, &h.OldestPendingAt, &h.LastRunDeferred); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// Backlog is the unfinished part of raw_items. Counts only: no payloads.
type Backlog struct {
	Unfinished   int           // pending, processing, or failed
	OldestAge    time.Duration // age of the oldest unfinished row by landed_at
	StuckForOver int           // unfinished rows older than the poison age passed in
}

// ProcessingBacklog reads the queue state the processor reports on. poison is
// the age after which an unfinished row is called stuck.
func (s *Store) ProcessingBacklog(ctx context.Context, poison time.Duration) (Backlog, error) {
	var b Backlog
	var oldest *float64
	err := s.Pool.QueryRow(ctx, `
		SELECT count(*)::int,
		       EXTRACT(EPOCH FROM (now() - min(landed_at)))::float8,
		       count(*) FILTER (WHERE landed_at < now() - ($1::float8 * interval '1 second'))::int
		FROM raw_items WHERE process_status <> 'done'
	`, poison.Seconds()).Scan(&b.Unfinished, &oldest, &b.StuckForOver)
	if err != nil {
		return Backlog{}, fmt.Errorf("processing backlog: %w", err)
	}
	if oldest != nil {
		b.OldestAge = time.Duration(*oldest * float64(time.Second))
	}
	return b, nil
}
