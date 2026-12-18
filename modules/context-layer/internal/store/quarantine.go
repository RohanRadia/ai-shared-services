package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// RowSQLState reports whether err is a failure of this one row's data rather
// than of the database or the connection, and returns its SQLSTATE. Only such
// an error may be quarantined: a data exception (class 22, which includes
// 22P05 and 22021), a program limit such as an index row too large (class
// 54), or a payload that is not JSON. A connection loss or permission error
// is not row-specific and must keep failing the pull so nothing is skipped.
func RowSQLState(err error) (string, bool) {
	if errors.Is(err, ErrInvalidPayload) {
		return "22P02", true
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && len(pg.Code) == 5 {
		switch pg.Code[:2] {
		case "22", "54":
			return pg.Code, true
		}
	}
	return "", false
}

// Quarantine is one item that could not be landed. It holds no content.
type Quarantine struct {
	Source   string
	ItemID   string // 12 lowercase hex
	Mailbox  string // mail only
	UID      uint32 // mail only
	SQLState string
}

// RecordQuarantine upserts the quarantine row and, the first time this item
// is seen, adds one to source_health.quarantined.
func (s *Store) RecordQuarantine(ctx context.Context, q Quarantine) error {
	var mailbox *string
	var uid *int64
	if q.Mailbox != "" {
		m := SanitizeText(q.Mailbox)
		mailbox = &m
	}
	if q.UID != 0 {
		u := int64(q.UID)
		uid = &u
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var inserted bool
		err := tx.QueryRow(ctx, `
			INSERT INTO ingest_quarantine (source, item_id, mailbox, uid, sqlstate)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (source, item_id) DO UPDATE SET
				mailbox = EXCLUDED.mailbox,
				uid = EXCLUDED.uid,
				sqlstate = EXCLUDED.sqlstate,
				last_seen_at = now(),
				attempts = ingest_quarantine.attempts + 1
			RETURNING (xmax = 0)
		`, q.Source, q.ItemID, mailbox, uid, q.SQLState).Scan(&inserted)
		if err != nil {
			return fmt.Errorf("quarantine %s: %w", q.Source, err)
		}
		if !inserted {
			return nil
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO source_health (source, status, quarantined, updated_at)
			VALUES ($1, 'unknown', 1, now())
			ON CONFLICT (source) DO UPDATE SET
				quarantined = source_health.quarantined + 1,
				updated_at = now()
		`, q.Source)
		if err != nil {
			return fmt.Errorf("quarantine count %s: %w", q.Source, err)
		}
		return nil
	})
}

// ListQuarantine returns the quarantine rows of one source, oldest first.
func (s *Store) ListQuarantine(ctx context.Context, source string) ([]Quarantine, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT source, item_id, coalesce(mailbox, ''), coalesce(uid, 0), sqlstate
		FROM ingest_quarantine WHERE source = $1 ORDER BY first_seen_at, item_id
	`, source)
	if err != nil {
		return nil, fmt.Errorf("list quarantine %s: %w", source, err)
	}
	defer rows.Close()
	var out []Quarantine
	for rows.Next() {
		var q Quarantine
		var uid int64
		if err := rows.Scan(&q.Source, &q.ItemID, &q.Mailbox, &uid, &q.SQLState); err != nil {
			return nil, err
		}
		q.UID = uint32(uid)
		out = append(out, q)
	}
	return out, rows.Err()
}

// HaltForQuarantine stops a source: too many items were quarantined, so
// skipping more would be a silent mass skip. The status is error and the halt
// stays until ClearQuarantineHalt; a later successful run does not clear it.
func (s *Store) HaltForQuarantine(ctx context.Context, source, message string) error {
	if err := s.recordStatus(ctx, source, "error", message); err != nil {
		return err
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE source_health SET quarantine_halted_at = coalesce(quarantine_halted_at, now()), updated_at = now()
		WHERE source = $1
	`, source)
	if err != nil {
		return fmt.Errorf("quarantine halt %s: %w", source, err)
	}
	return nil
}

// QuarantineHaltedAt returns when the source was halted, or nil.
func (s *Store) QuarantineHaltedAt(ctx context.Context, source string) (*time.Time, error) {
	var at *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT quarantine_halted_at FROM source_health WHERE source = $1`, source).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("quarantine halt read %s: %w", source, err)
	}
	return at, nil
}

// ClearQuarantineHalt is the owner's acknowledgement after reviewing the
// quarantine. The count stays as history.
func (s *Store) ClearQuarantineHalt(ctx context.Context, source string) error {
	_, err := s.Pool.Exec(ctx, `
		UPDATE source_health SET quarantine_halted_at = NULL, updated_at = now() WHERE source = $1
	`, source)
	if err != nil {
		return fmt.Errorf("clear quarantine halt %s: %w", source, err)
	}
	return nil
}

// AcknowledgedQuarantine is a reviewed ingest_quarantine row. It holds no
// message content: only the 12-hex id, mailbox and UID.
type AcknowledgedQuarantine struct {
	ItemID  string
	Mailbox string
	UID     int64
}

// ListAcknowledgedQuarantine returns acknowledged rows for a source. Used by
// the email puller to ignore reviewed skipped UIDs; the checkpoint list is
// not pruned.
func (s *Store) ListAcknowledgedQuarantine(ctx context.Context, source string) ([]AcknowledgedQuarantine, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT item_id, coalesce(mailbox, ''), coalesce(uid, 0)
		FROM ingest_quarantine
		WHERE source = $1 AND acknowledged_at IS NOT NULL
	`, source)
	if err != nil {
		return nil, fmt.Errorf("list acknowledged quarantine %s: %w", source, err)
	}
	defer rows.Close()
	var out []AcknowledgedQuarantine
	for rows.Next() {
		var r AcknowledgedQuarantine
		if err := rows.Scan(&r.ItemID, &r.Mailbox, &r.UID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UnacknowledgedQuarantineSources returns each source that still has at least
// one ingest_quarantine row that has not been acknowledged. Observe fails
// those sources (unacked_quarantine) until ops/migrator acknowledges them.
func (s *Store) UnacknowledgedQuarantineSources(ctx context.Context) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT source
		FROM ingest_quarantine
		WHERE acknowledged_at IS NULL
		GROUP BY source
		ORDER BY source
	`)
	if err != nil {
		return nil, fmt.Errorf("unacknowledged quarantine sources: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var src string
		if err := rows.Scan(&src); err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}
