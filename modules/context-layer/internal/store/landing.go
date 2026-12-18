package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LandResult describes an idempotent landing.
type LandResult struct {
	ID      uuid.UUID
	Changed bool
}

// ErrMessageIDCollision means a different message arrived under a Message-ID
// that already has a raw row (MS-11b AC a). The Message-ID is a header the
// sender writes, so a forged or accidentally reused one must never overwrite
// the original row: the caller quarantines the newcomer and the original row,
// its payload, its state and its document stay as they were.
var ErrMessageIDCollision = errors.New("message-id collision: different content under an existing Message-ID")

// midKeyed reports whether a raw row is keyed by an email Message-ID, the only
// key that a third party can choose. Every other source (notes, WhatsApp,
// Plaud, CalDAV, CardDAV) and the email fallback key (mailbox:uidvalidity:uid)
// keep the update-on-changed-hash behaviour: for them a changed hash is the
// source's own edit of the same item.
func midKeyed(source, sourceID string) bool {
	return source == "email" && strings.HasPrefix(sourceID, "mid:")
}

// Land upserts a raw item keyed by (source, source_id).
//
// A repeat of the same content is a no-op: a row already marked done stays
// done, so re-ingesting after a crash cannot duplicate work or undo it.
// A changed payload resets the row to pending so the new bytes get processed.
func (s *Store) Land(ctx context.Context, source, sourceID string, payload []byte, hash string, receivedAt time.Time) (LandResult, error) {
	return s.LandPriority(ctx, source, sourceID, payload, hash, receivedAt, DefaultPriority(source, false, receivedAt, time.Now()))
}

// LandPriority is Land with an explicit claim band. A changed payload resets
// the row to pending and takes the new band too.
func (s *Store) LandPriority(ctx context.Context, source, sourceID string, payload []byte, hash string, receivedAt time.Time, prio Priority) (LandResult, error) {
	if source == "" || sourceID == "" {
		return LandResult{}, errors.New("land: source and source_id are required")
	}
	// The hash is over the raw bytes, before sanitising, so re-landing the
	// same message stays a no-op (SA-445).
	if hash == "" {
		sum := sha256.Sum256(payload)
		hash = hex.EncodeToString(sum[:])
	}
	payload, err := SanitizeJSON(payload)
	if err != nil {
		return LandResult{}, err
	}
	// The log id is taken before sanitising so it matches the quarantine id.
	logID := LogID(source, sourceID)
	sourceID = SanitizeText(sourceID)
	if receivedAt.IsZero() {
		receivedAt = time.Now().UTC()
	}
	var id uuid.UUID
	if midKeyed(source, sourceID) {
		// Insert-only: an existing row is never rewritten. Same hash is the
		// idempotent no-op; a different hash is a collision.
		err = s.Pool.QueryRow(ctx, `
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, priority)
			VALUES ($1, $2, $3::jsonb, $4, $5, $6)
			ON CONFLICT (source, source_id) DO NOTHING
			RETURNING id`, source, sourceID, payload, hash, receivedAt.UTC(), int16(prio)).Scan(&id)
		if err == nil {
			return LandResult{ID: id, Changed: true}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return LandResult{}, fmt.Errorf("land %s/%s: %w", source, logID, err)
		}
		var have string
		if err := s.Pool.QueryRow(ctx, `SELECT content_hash FROM raw_items WHERE source = $1 AND source_id = $2`,
			source, sourceID).Scan(&have); err != nil {
			return LandResult{}, fmt.Errorf("land %s/%s: %w", source, logID, err)
		}
		if have != hash {
			return LandResult{}, fmt.Errorf("land %s/%s: %w", source, logID, ErrMessageIDCollision)
		}
		return LandResult{Changed: false}, nil
	}
	err = s.Pool.QueryRow(ctx, `
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, priority)
		VALUES ($1, $2, $3::jsonb, $4, $5, $6)
		ON CONFLICT (source, source_id) DO UPDATE
		SET payload = EXCLUDED.payload,
		    content_hash = EXCLUDED.content_hash,
		    received_at = EXCLUDED.received_at,
		    priority = EXCLUDED.priority,
		    process_status = 'pending',
		    process_attempts = 0,
		    process_error = NULL,
		    claimed_at = NULL,
		    claim_token = NULL,
		    processed_at = NULL
		WHERE raw_items.content_hash IS DISTINCT FROM EXCLUDED.content_hash
		RETURNING id
	`, source, sourceID, payload, hash, receivedAt.UTC(), int16(prio)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return LandResult{Changed: false}, nil
	}
	if err != nil {
		// Never the raw source id: it holds a Message-ID or a chat JID and
		// this error reaches logs and source_health (SA-446).
		return LandResult{}, fmt.Errorf("land %s/%s: %w", source, logID, err)
	}
	return LandResult{ID: id, Changed: true}, nil
}

// GetCheckpoint returns the stored cursor, or nil when the source has never run.
func (s *Store) GetCheckpoint(ctx context.Context, source string) (json.RawMessage, error) {
	var cur json.RawMessage
	err := s.Pool.QueryRow(ctx, `SELECT cursor FROM checkpoints WHERE source = $1`, source).Scan(&cur)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get checkpoint %s: %w", source, err)
	}
	return cur, nil
}

// SaveCheckpoint upserts the cursor. Callers must do this only after the
// items that cursor covers have been landed.
func (s *Store) SaveCheckpoint(ctx context.Context, source string, cursor json.RawMessage) error {
	cursor, err := SanitizeJSON(cursor)
	if err != nil {
		return errors.New("save checkpoint: cursor is not json")
	}
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO checkpoints (source, cursor, updated_at)
		VALUES ($1, $2::jsonb, now())
		ON CONFLICT (source) DO UPDATE
		SET cursor = EXCLUDED.cursor, updated_at = now()
	`, source, cursor)
	if err != nil {
		return fmt.Errorf("save checkpoint %s: %w", source, err)
	}
	return nil
}

// Claimed is a raw row owned by this worker until the lease expires.
type Claimed struct {
	ID         uuid.UUID
	Source     string
	SourceID   string
	Payload    json.RawMessage
	ReceivedAt time.Time
	Attempts   int
	Token      uuid.UUID
}

// Claim takes up to limit rows that are pending, retryable failures, or
// processing rows whose lease has expired (a worker died mid-item). Rows go
// by band first (Priority: live, email, DAV, WhatsApp history) and by
// landed_at inside a band, so a large backfill never holds up fresh items.
func (s *Store) Claim(ctx context.Context, limit int, lease time.Duration, maxAttempts int) ([]Claimed, error) {
	if limit <= 0 {
		limit = 10
	}
	if lease <= 0 {
		lease = 5 * time.Minute
	}
	if maxAttempts <= 0 {
		maxAttempts = 8
	}
	token := uuid.New()
	rows, err := s.Pool.Query(ctx, `
		WITH next AS (
			SELECT id
			FROM raw_items
			WHERE process_status = 'pending'
			   OR (process_status = 'failed' AND process_attempts < $3)
			   OR (process_status = 'processing' AND claimed_at < now() - ($2::int * interval '1 second'))
			ORDER BY priority, landed_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE raw_items AS r
		SET process_status = 'processing',
		    claimed_at = now(),
		    claim_token = $4,
		    process_attempts = r.process_attempts + 1
		FROM next
		WHERE r.id = next.id
		RETURNING r.id, r.source, r.source_id, r.payload, r.received_at, r.process_attempts
	`, limit, int(lease.Seconds()), maxAttempts, token)
	if err != nil {
		return nil, fmt.Errorf("claim: %w", err)
	}
	defer rows.Close()
	var out []Claimed
	for rows.Next() {
		var c Claimed
		c.Token = token
		if err := rows.Scan(&c.ID, &c.Source, &c.SourceID, &c.Payload, &c.ReceivedAt, &c.Attempts); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Fail records a processing error and releases the claim when we still hold it.
func (s *Store) Fail(ctx context.Context, c Claimed, cause error) error {
	msg := cause.Error()
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	msg = SanitizeText(msg)
	_, err := s.Pool.Exec(ctx, `
		UPDATE raw_items
		SET process_status = 'failed',
		    process_error = $3,
		    claim_token = NULL
		WHERE id = $1 AND claim_token = $2
	`, c.ID, c.Token, msg)
	if err != nil {
		return fmt.Errorf("fail %s: %w", c.ID, err)
	}
	return nil
}

// ForceClaimedAt moves a claim into the past. Tests use it to simulate a
// worker that died without releasing the row.
func (s *Store) ForceClaimedAt(ctx context.Context, id uuid.UUID, at time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE raw_items SET claimed_at = $2 WHERE id = $1`, id, at)
	return err
}

// RawStatus is the processing state of one landed row, for tests and health.
type RawStatus struct {
	Status   string
	Attempts int
	Hash     string
}

// RawBySourceID returns the processing state of one landed row.
func (s *Store) RawBySourceID(ctx context.Context, source, sourceID string) (RawStatus, error) {
	var st RawStatus
	err := s.Pool.QueryRow(ctx, `
		SELECT process_status, process_attempts, content_hash
		FROM raw_items WHERE source = $1 AND source_id = $2
	`, source, sourceID).Scan(&st.Status, &st.Attempts, &st.Hash)
	if err != nil {
		return RawStatus{}, err
	}
	return st, nil
}

// CountRaw returns how many raw rows a source has.
func (s *Store) CountRaw(ctx context.Context, source string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM raw_items WHERE source = $1`, source).Scan(&n)
	return n, err
}

// TombstoneSourceItem removes the raw row and document for one calendar or
// contacts item that the server reported deleted, and records an id-and-time
// tombstone. It calls tombstone_source_item, a SECURITY DEFINER function owned
// by context_retention, so the writer role needs no DELETE (SA-316, SA-311).
// It reports whether a row existed.
func (s *Store) TombstoneSourceItem(ctx context.Context, source, sourceID string) (bool, error) {
	var found bool
	if err := s.Pool.QueryRow(ctx, `SELECT tombstone_source_item($1, $2)`, source, sourceID).Scan(&found); err != nil {
		return false, fmt.Errorf("tombstone %s: %w", source, err)
	}
	return found, nil
}

// LandIfAbsent inserts a raw item only if (source, source_id) has no row. It
// never rewrites an existing row, whatever its hash, so the WhatsApp
// dispatcher's own copy of a message it sent can never overwrite the echo's
// payload (v2 section 10.2). The id of the row that now holds the key is
// returned either way; Changed is true only when this call created it. The
// same sanitising as LandPriority applies.
func (s *Store) LandIfAbsent(ctx context.Context, source, sourceID string, payload []byte, hash string, receivedAt time.Time, prio Priority) (LandResult, error) {
	if source == "" || sourceID == "" {
		return LandResult{}, errors.New("land: source and source_id are required")
	}
	if hash == "" {
		sum := sha256.Sum256(payload)
		hash = hex.EncodeToString(sum[:])
	}
	payload, err := SanitizeJSON(payload)
	if err != nil {
		return LandResult{}, err
	}
	logID := LogID(source, sourceID)
	sourceID = SanitizeText(sourceID)
	if receivedAt.IsZero() {
		receivedAt = time.Now().UTC()
	}
	var id uuid.UUID
	err = s.Pool.QueryRow(ctx, `
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, priority)
		VALUES ($1, $2, $3::jsonb, $4, $5, $6)
		ON CONFLICT (source, source_id) DO NOTHING
		RETURNING id
	`, source, sourceID, payload, hash, receivedAt.UTC(), int16(prio)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := s.Pool.QueryRow(ctx, `SELECT id FROM raw_items WHERE source = $1 AND source_id = $2`, source, sourceID).Scan(&id); err != nil {
			return LandResult{}, fmt.Errorf("land %s/%s: %w", source, logID, err)
		}
		return LandResult{ID: id, Changed: false}, nil
	}
	if err != nil {
		return LandResult{}, fmt.Errorf("land %s/%s: %w", source, logID, err)
	}
	return LandResult{ID: id, Changed: true}, nil
}
