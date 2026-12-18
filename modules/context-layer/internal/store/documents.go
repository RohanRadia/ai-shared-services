package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"
)

// Identity is a handle to attach to a person while finishing a raw item.
type Identity struct {
	Kind       string
	Value      string
	Display    string
	Confidence float32
	Confirmed  bool
	Source     string
	Primary    bool
}

// Document is the normalised form of one raw item.
type Document struct {
	ID         uuid.UUID
	RawItemID  uuid.UUID
	Source     string
	SourceID   string
	Kind       string
	ThreadID   string
	Title      string
	Body       string
	OccurredAt time.Time
	PersonID   *uuid.UUID
	Metadata   json.RawMessage
	Embedding  []float32
	Score      float64

	// Join, set by the WhatsApp normaliser, asks Finish to try joining the
	// sender to a contact (MS-00a). It is not stored.
	Join *SenderJoin
}

// Finish links people, writes the document and the change-log row, and marks
// the raw item done, in one transaction. If the claim was lost the transaction
// rolls back and nothing is published.
func (s *Store) Finish(ctx context.Context, c Claimed, doc Document, identities []Identity) error {
	if doc.OccurredAt.IsZero() {
		doc.OccurredAt = c.ReceivedAt
	}
	if doc.Metadata == nil {
		doc.Metadata = json.RawMessage(`{}`)
	}
	doc.Source = c.Source
	doc.SourceID = c.SourceID
	doc.RawItemID = c.ID
	return s.withTx(ctx, func(tx pgx.Tx) error {
		var primary *uuid.UUID
		var primaryKey [2]string
		var claims []*phoneClaim
		for _, ident := range identities {
			personID, claim, err := linkIdentity(ctx, tx, ident)
			if err != nil {
				return err
			}
			if claim != nil {
				claims = append(claims, claim)
			}
			if ident.Primary || primary == nil {
				id := personID
				primary = &id
				primaryKey = [2]string{normKind(ident.Kind), strings.TrimSpace(ident.Value)}
			}
		}
		if doc.Join != nil {
			if _, err := joinSender(ctx, tx, *doc.Join, OriginIngest); err != nil {
				return err
			}
			// The join may have moved the sender's person: read it back.
			var now uuid.UUID
			if err := tx.QueryRow(ctx, `SELECT person_id FROM identities WHERE kind = $1 AND value = $2`,
				primaryKey[0], primaryKey[1]).Scan(&now); err == nil {
				primary = &now
			}
		}
		doc.PersonID = primary
		if doc.Source == "whatsapp" && doc.ThreadID != "" {
			if err := ensureThreadToken(ctx, tx, doc.ThreadID); err != nil {
				return err
			}
		}
		var emb any
		if len(doc.Embedding) > 0 {
			emb = pgvector.NewVector(doc.Embedding).String()
		}
		var docID uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO documents (
				raw_item_id, source, source_id, kind, thread_id, title, body,
				occurred_at, person_id, metadata, embedding
			) VALUES (
				$1, $2, $3, $4, NULLIF($5, ''), $6, $7, $8, $9, $10::jsonb, $11::vector
			)
			ON CONFLICT (raw_item_id) DO UPDATE SET
				kind = EXCLUDED.kind,
				thread_id = EXCLUDED.thread_id,
				title = EXCLUDED.title,
				body = EXCLUDED.body,
				occurred_at = EXCLUDED.occurred_at,
				person_id = EXCLUDED.person_id,
				metadata = EXCLUDED.metadata,
				embedding = EXCLUDED.embedding,
				updated_at = now()
			RETURNING id
		`, doc.RawItemID, doc.Source, doc.SourceID, doc.Kind, doc.ThreadID, doc.Title, doc.Body,
			doc.OccurredAt.UTC(), doc.PersonID, doc.Metadata, emb).Scan(&docID)
		if err != nil {
			return fmt.Errorf("upsert document: %w", err)
		}
		summary := doc.Title
		if summary == "" {
			summary = clip(doc.Body, 120)
		}
		// change_log feeds changes_since: a WhatsApp title falls back to the
		// chat JID and a body can carry a number (review 50-r1 F03).
		summary = ChangeSummary(doc.Source, summary)
		if _, err := tx.Exec(ctx, `
			INSERT INTO change_log (entity, entity_id, source, op, summary)
			VALUES ('document', $1, $2, 'upsert', $3)
		`, docID, doc.Source, summary); err != nil {
			return fmt.Errorf("change log: %w", err)
		}
		// A card that took over a WhatsApp-derived number: join the WhatsApp
		// person onto it now that the card's document exists.
		for _, c := range claims {
			if _, err := tryMerge(ctx, tx, c.waPerson, c.contactPerson, c.identity, c.phone, OriginContactArrival); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `
			UPDATE raw_items
			SET process_status = 'done',
			    processed_at = now(),
			    process_error = NULL,
			    claim_token = NULL
			WHERE id = $1 AND claim_token = $2
		`, c.ID, c.Token)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLostClaim
		}
		return nil
	})
}

func linkIdentity(ctx context.Context, tx pgx.Tx, ident Identity) (uuid.UUID, *phoneClaim, error) {
	kind := strings.ToLower(strings.TrimSpace(ident.Kind))
	value := strings.TrimSpace(ident.Value)
	if kind == "email" {
		value = strings.ToLower(value)
	}
	if kind == "" || value == "" {
		return uuid.Nil, nil, errors.New("identity kind and value are required")
	}
	display := strings.TrimSpace(ident.Display)
	if display == "" {
		display = value
	}
	var personID uuid.UUID
	if kind == "phone" && ident.Source == "contacts" {
		if person, claim, err := claimDerivedPhone(ctx, tx, ident, value, display); err != nil {
			return uuid.Nil, nil, err
		} else if claim != nil {
			return person, claim, nil
		}
	}
	err := tx.QueryRow(ctx, `SELECT person_id FROM identities WHERE kind = $1 AND value = $2`, kind, value).Scan(&personID)
	if err == nil {
		if ident.Confirmed {
			_, _ = tx.Exec(ctx, `UPDATE identities SET confirmed = true WHERE kind = $1 AND value = $2 AND NOT confirmed`, kind, value)
		}
		return personID, nil, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil, err
	}
	// The person and its first identity go in under a savepoint, so a lost
	// race on (kind, value) rolls the new person back instead of deleting it:
	// the processor role has no DELETE.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if err := sp.QueryRow(ctx, `INSERT INTO people (display_name) VALUES ($1) RETURNING id`, display).Scan(&personID); err != nil {
		_ = sp.Rollback(ctx)
		return uuid.Nil, nil, err
	}
	_, err = sp.Exec(ctx, `
		INSERT INTO identities (person_id, kind, value, display, confidence, confirmed, source)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, personID, kind, value, display, ident.Confidence, ident.Confirmed, ident.Source)
	if err == nil {
		return personID, nil, sp.Commit(ctx)
	}
	_ = sp.Rollback(ctx)
	if !isUnique(err) {
		return uuid.Nil, nil, err
	}
	if err := tx.QueryRow(ctx, `SELECT person_id FROM identities WHERE kind = $1 AND value = $2`, kind, value).Scan(&personID); err != nil {
		return uuid.Nil, nil, err
	}
	return personID, nil, nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	// Cut on a rune boundary: a byte cut can split a multi-byte character and
	// Postgres rejects the result (SQLSTATE 22021, raw row ba20c9ea on 23 Nov).
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ErrNoDocument is returned by a normaliser for a raw item that must be marked
// done without a searchable document: an approval preview echo (FF-DD-WA-7) and
// an echoed reaction (FF-DD-WA-8), which has no text of its own. The raw row is
// kept (invariant 1); only the document is withheld.
var ErrNoDocument = errors.New("no document for this raw item")

// FinishNoDocument marks a claimed raw item done without writing a document or a
// change-log row, under the same claim-token rule as Finish.
func (s *Store) FinishNoDocument(ctx context.Context, c Claimed) error {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE raw_items
		SET process_status = 'done', processed_at = now(), process_error = NULL, claim_token = NULL
		WHERE id = $1 AND claim_token = $2
	`, c.ID, c.Token)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLostClaim
	}
	return nil
}
