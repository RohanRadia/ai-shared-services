package store

import (
	"context"
	"fmt"
)

// WhatsAppChats returns up to limit distinct chat ids (documents.thread_id)
// of WhatsApp documents, in order, after the chat id `after` (keyset paging;
// "" starts at the beginning). It runs on the processor role.
func (s *Store) WhatsAppChats(ctx context.Context, after string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT DISTINCT thread_id FROM documents
		WHERE source = 'whatsapp' AND thread_id IS NOT NULL AND thread_id > $1
		ORDER BY thread_id
		LIMIT $2`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("whatsapp chats: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("whatsapp chats: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("whatsapp chats: %w", err)
	}
	return out, nil
}

// SetWhatsAppChatTitle sets documents.title for every WhatsApp document in
// one chat, and nothing else: no other column, no other source, and only rows
// whose title differs, so a second run with the same name updates 0 rows.
// The title is untrusted data and is passed as a parameter only. The error
// never quotes the chat id or the title.
func (s *Store) SetWhatsAppChatTitle(ctx context.Context, chatID, title string) (int64, error) {
	title = SanitizeText(title)
	tag, err := s.Pool.Exec(ctx, `
		UPDATE documents SET title = $2
		WHERE source = 'whatsapp' AND thread_id = $1 AND title IS DISTINCT FROM $2`,
		chatID, title)
	if err != nil {
		return 0, fmt.Errorf("whatsapp title: %w", err)
	}
	return tag.RowsAffected(), nil
}
