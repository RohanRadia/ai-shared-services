package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WhatsApp recipient resolution for draft_whatsapp_message (BUI-34, Security Reviewer
// 34-r0 MF3 / Q6). Runs as context_mcp using existing read-only SELECT grants
// on wa_threads, documents, identities and EXECUTE on person_merge_canonical /
// person_merge_aliases (migration 057). Resolution picks a chat JID only;
// validation, self-chat handling and class eligibility stay in sendpolicy and
// the database.

// ResolveWAThread maps a 32-hex wa_threads token (without the "wa:" prefix) to
// its chat JID, requiring at least one live (deleted_at IS NULL) WhatsApp
// document in that chat.
func (s *Store) ResolveWAThread(ctx context.Context, tokenHex string) (string, bool, error) {
	var chat string
	err := s.Pool.QueryRow(ctx, `
		SELECT w.chat_jid
		FROM wa_threads w
		WHERE w.token = $1
		  AND EXISTS (
		    SELECT 1
		    FROM documents d
		    WHERE d.source = 'whatsapp'
		      AND d.thread_id = w.chat_jid
		      AND d.deleted_at IS NULL
		  )
	`, tokenHex).Scan(&chat)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve wa thread: %w", err)
	}
	return chat, true, nil
}

// ResolveWADocument resolves a live WhatsApp document id to its chat JID
// (documents.thread_id). Deleted or non-WhatsApp documents return found=false.
func (s *Store) ResolveWADocument(ctx context.Context, docID uuid.UUID) (string, bool, error) {
	var chat string
	err := s.Pool.QueryRow(ctx, `
		SELECT COALESCE(d.thread_id, '')
		FROM documents d
		WHERE d.id = $1
		  AND d.source = 'whatsapp'
		  AND d.deleted_at IS NULL
	`, docID).Scan(&chat)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve wa document: %w", err)
	}
	if chat == "" {
		return "", false, nil
	}
	return chat, true, nil
}

// ResolveWAPerson returns the distinct live non-group WhatsApp chat JIDs for
// personID across its read-time merge alias closure (person_merge_aliases of
// person_merge_canonical, evaluated inside this statement per SA-RPT-108 AC2).
// Groups (@g.us or metadata.is_group = true) are never candidates.
func (s *Store) ResolveWAPerson(ctx context.Context, personID uuid.UUID) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `
		WITH al AS (
			SELECT unnest(person_merge_aliases(person_merge_canonical($1::uuid))) AS pid
		),
		ident_chats AS (
			SELECT i.value AS chat_jid
			FROM identities i
			JOIN al ON i.person_id = al.pid
			WHERE i.kind IN ('whatsapp_jid', 'whatsapp_lid')
			UNION
			SELECT regexp_replace(i.value, '[^0-9]', '', 'g') || '@s.whatsapp.net' AS chat_jid
			FROM identities i
			JOIN al ON i.person_id = al.pid
			WHERE i.kind = 'phone'
			  AND regexp_replace(i.value, '[^0-9]', '', 'g') <> ''
		)
		SELECT DISTINCT d.thread_id
		FROM documents d
		WHERE d.source = 'whatsapp'
		  AND d.deleted_at IS NULL
		  AND COALESCE(d.thread_id, '') <> ''
		  AND d.thread_id NOT LIKE '%@g.us'
		  AND COALESCE(d.metadata ->> 'is_group', 'false') = 'false'
		  AND (
		    d.thread_id IN (SELECT chat_jid FROM ident_chats)
		    OR d.person_id IN (SELECT pid FROM al)
		  )
		ORDER BY d.thread_id
	`, personID)
	if err != nil {
		return nil, fmt.Errorf("resolve wa person: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var chat string
		if err := rows.Scan(&chat); err != nil {
			return nil, fmt.Errorf("resolve wa person scan: %w", err)
		}
		out = append(out, chat)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve wa person: %w", err)
	}
	return out, nil
}
