package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// EmailLocation is one place a stored email was seen (MS-11).
type EmailLocation struct {
	Folder      string
	UIDValidity uint32
	UID         uint32
	FirstSeen   time.Time
	LastSeen    time.Time
}

// ErrLocationConflict means (folder, uidvalidity, uid) already names a
// different message, or a location the store has superseded. The original row
// is kept as it was (fail closed); the caller counts it and carries on.
var ErrLocationConflict = errors.New("email location conflict")

// EmailFolderRoles are the values email_locations.role accepts (035).
var EmailFolderRoles = map[string]bool{"inbox": true, "sent": true, "archive": true, "user": true}

// RecordEmailLocation notes that the email whose raw row has this source_id was
// seen at (folder, uidvalidity, uid) in a folder of this role (inbox, sent,
// archive, user; empty stores NULL, which readers treat as unknown). The raw row
// must already be landed. It is idempotent. Writing a location under a newer
// UIDVALIDITY stamps the folder's rows under older UIDVALIDITY values
// superseded (they no longer name a message).
//
// Integrity (MS-11b): an existing (folder, uidvalidity, uid) row is never
// re-pointed to another raw item, never has its role rewritten, and a
// superseded row is never revived. Either case returns ErrLocationConflict
// with the original row untouched. The folder name is stored; it is never
// logged.
func (s *Store) RecordEmailLocation(ctx context.Context, sourceID, folder, role string, uidValidity, uid uint32) error {
	if folder == "" || uidValidity == 0 || uid == 0 {
		return errors.New("email location: folder, uidvalidity and uid are required")
	}
	if role != "" && !EmailFolderRoles[role] {
		return errors.New("email location: unknown folder role")
	}
	sourceID = SanitizeText(sourceID)
	folder = SanitizeText(folder)
	var roleArg *string
	if role != "" {
		roleArg = &role
	}
	var conflict bool
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var raw uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM raw_items WHERE source = 'email' AND source_id = $1`, sourceID).Scan(&raw); err != nil {
			return fmt.Errorf("email location %s: %w", LogID("email", sourceID), err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE email_locations SET superseded_at = now()
			 WHERE folder = $1 AND uidvalidity < $2 AND superseded_at IS NULL`, folder, int64(uidValidity)); err != nil {
			return fmt.Errorf("email location supersede: %w", err)
		}
		var inserted uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO email_locations (raw_item_id, folder, role, uidvalidity, uid)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (folder, uidvalidity, uid) DO NOTHING
			RETURNING raw_item_id`,
			raw, folder, roleArg, int64(uidValidity), int64(uid)).Scan(&inserted)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("email location %s: %w", LogID("email", sourceID), err)
		}
		// The key exists. Touch it only when it is the same message and still
		// current; anything else is kept exactly as it was.
		tag, err := tx.Exec(ctx, `
			UPDATE email_locations SET last_seen_at = now()
			 WHERE folder = $1 AND uidvalidity = $2 AND uid = $3
			   AND raw_item_id = $4 AND superseded_at IS NULL`,
			folder, int64(uidValidity), int64(uid), raw)
		if err != nil {
			return fmt.Errorf("email location %s: %w", LogID("email", sourceID), err)
		}
		conflict = tag.RowsAffected() == 0
		return nil
	})
	if err != nil {
		return err
	}
	if conflict {
		return fmt.Errorf("email location %s: %w", LogID("email", sourceID), ErrLocationConflict)
	}
	return nil
}

// EmailLocations returns the current locations (not superseded) of a document,
// oldest first. A message seen in INBOX and Archive has two.
func (s *Store) EmailLocations(ctx context.Context, documentID uuid.UUID) ([]EmailLocation, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT l.folder, l.uidvalidity, l.uid, l.first_seen_at, l.last_seen_at
		  FROM email_locations l JOIN documents d ON d.raw_item_id = l.raw_item_id
		 WHERE d.id = $1 AND l.superseded_at IS NULL AND l.moved_at IS NULL AND l.deleted_at IS NULL
		 ORDER BY l.first_seen_at, l.id`, documentID)
	if err != nil {
		return nil, fmt.Errorf("email locations: %w", err)
	}
	defer rows.Close()
	var out []EmailLocation
	for rows.Next() {
		var l EmailLocation
		var uv, uid int64
		if err := rows.Scan(&l.Folder, &uv, &uid, &l.FirstSeen, &l.LastSeen); err != nil {
			return nil, err
		}
		l.UIDValidity, l.UID = uint32(uv), uint32(uid)
		out = append(out, l)
	}
	return out, rows.Err()
}
