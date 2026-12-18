package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// MS-11c: mailbox sync. The puller compares the server's UID set with the live
// locations here. Nothing in this file deletes a row: a location is closed
// (moved_at or deleted_at) and the retention role hard-deletes it two years
// after deleted_at (SelectorDeletedMail).

// DeletedMailRetentionYears is how long a message that iCloud deleted is kept
// after deleted_at (the owner, 2026-11-30).
const DeletedMailRetentionYears = 2

// LiveLocation is a location that is current: not superseded, moved or deleted.
type LiveLocation struct {
	ID        int64
	RawItemID uuid.UUID
	UID       uint32
	// MessageID is the Message-ID taken from the raw row's source_id
	// ("mid:<id>"). Empty when the message has no Message-ID (it cannot be
	// matched across folders and is never closed by the sync).
	MessageID string
}

// LiveLocationsInFolder returns the live locations of folder under one
// UIDVALIDITY. Rows under any other UIDVALIDITY are not returned: a changed
// UIDVALIDITY must never read as a delete.
func (s *Store) LiveLocationsInFolder(ctx context.Context, folder string, uidValidity uint32) ([]LiveLocation, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT l.id, l.raw_item_id, l.uid, r.source_id
		  FROM email_locations l JOIN raw_items r ON r.id = l.raw_item_id
		 WHERE l.folder = $1 AND l.uidvalidity = $2
		   AND l.superseded_at IS NULL AND l.moved_at IS NULL AND l.deleted_at IS NULL
		 ORDER BY l.uid`, SanitizeText(folder), int64(uidValidity))
	if err != nil {
		return nil, fmt.Errorf("live locations: %w", err)
	}
	defer rows.Close()
	var out []LiveLocation
	for rows.Next() {
		var l LiveLocation
		var uid int64
		var sid string
		if err := rows.Scan(&l.ID, &l.RawItemID, &uid, &sid); err != nil {
			return nil, err
		}
		l.UID = uint32(uid)
		if rest, ok := strings.CutPrefix(sid, "mid:"); ok {
			l.MessageID = rest
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// OtherLiveLocation reports whether the message of location id is live in
// another location. It is how a move is recognised once the destination landed.
func (s *Store) OtherLiveLocation(ctx context.Context, id int64) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM email_locations o JOIN email_locations l ON l.raw_item_id = o.raw_item_id
		   WHERE l.id = $1 AND o.id <> l.id
		     AND o.superseded_at IS NULL AND o.moved_at IS NULL AND o.deleted_at IS NULL)`, id).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("other live location: %w", err)
	}
	return ok, nil
}

// Location close reasons.
const (
	CloseMoved   = "moved"
	CloseDeleted = "deleted"
)

// CloseLocation marks one live location moved or deleted. The row is kept. A
// row that is no longer live is left as it was and reported as false.
func (s *Store) CloseLocation(ctx context.Context, id int64, reason string) (bool, error) {
	var col string
	switch reason {
	case CloseMoved:
		col = "moved_at"
	case CloseDeleted:
		col = "deleted_at"
	default:
		return false, errors.New("close location: unknown reason")
	}
	tag, err := s.Pool.Exec(ctx, `
		UPDATE email_locations SET `+col+` = now()
		 WHERE id = $1 AND superseded_at IS NULL AND moved_at IS NULL AND deleted_at IS NULL`, id)
	if err != nil {
		return false, fmt.Errorf("close location: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SelectorDeletedMail is the PurgeRequest kind for mail iCloud deleted at least
// DeletedMailRetentionYears ago (OlderThan is the cutoff for deleted_at).
const SelectorDeletedMail = "deleted_mail"

// PurgeDeletedMail hard-deletes, as the retention role, every email whose
// deleted_at is older than two years before now, with its derived data (see
// Purge). apply=false counts only.
func (s *Store) PurgeDeletedMail(ctx context.Context, now time.Time, apply bool) (PurgeCounts, error) {
	cutoff := now.AddDate(-DeletedMailRetentionYears, 0, 0)
	return s.Purge(ctx, PurgeRequest{Kind: SelectorDeletedMail, OlderThan: &cutoff, Apply: apply})
}
