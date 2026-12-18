package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// MS-05: the database side of owner approval over the WhatsApp self-chat. Every
// function here is a SECURITY DEFINER function in the outbox schema (migration
// 032); none gives a login role a table privilege. Nothing in this file sends a
// message. Text, JIDs and hashes are never logged by this file.

// RecordSelf records one user part (phone or LID digits, no server, no device) of
// the linked account as "the owner's own chat". Idempotent. Dispatcher only.
func (s *Store) RecordSelf(ctx context.Context, userPart string) (bool, error) {
	var inserted bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_record_self($1)`, userPart).Scan(&inserted); err != nil {
		return false, fmt.Errorf("record self: %w", mapOutboxErr(err))
	}
	return inserted, nil
}

// PreviewDraft is a draft that still needs an approval preview.
type PreviewDraft struct {
	ID            string
	Channel       string
	Kind          string
	RiskClass     string
	ContentSHA256 string
	ExpiresAt     time.Time
	Target        json.RawMessage
	Payload       json.RawMessage
}

// PreviewPending lists drafts that need a preview (dispatcher only).
func (s *Store) PreviewPending(ctx context.Context, limit int) ([]PreviewDraft, error) {
	rows, err := s.Pool.Query(ctx, `SELECT draft_id::text, channel, kind, risk_class, content_sha256, expires_at, target, payload
		FROM outbox.outbox_preview_pending($1)`, limit)
	if err != nil {
		return nil, fmt.Errorf("preview pending: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []PreviewDraft
	for rows.Next() {
		var d PreviewDraft
		if err := rows.Scan(&d.ID, &d.Channel, &d.Kind, &d.RiskClass, &d.ContentSHA256, &d.ExpiresAt, &d.Target, &d.Payload); err != nil {
			return nil, fmt.Errorf("preview pending: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PreviewRow is a preview or acknowledgement row about to be sent. ProviderID is
// the write-ahead message id the send must use.
type PreviewRow struct {
	ID         string
	ProviderID string
}

// PreviewResult is the outcome of creating a preview row: a refusal is a code.
type PreviewResult struct {
	OK   bool
	Code string
	Row  PreviewRow
}

// PreviewCreate writes the preview row (write-ahead id) before the send. shownHash
// must be the draft's content hash. chatJID is the owner's own chat.
func (s *Store) PreviewCreate(ctx context.Context, draftID, providerID, shownHash, chatJID string) (PreviewResult, error) {
	var ok bool
	var code string
	var id *string
	if err := s.Pool.QueryRow(ctx, `SELECT ok, code, preview_id::text FROM outbox.outbox_preview_create($1::uuid, $2, $3, $4)`,
		draftID, providerID, shownHash, chatJID).Scan(&ok, &code, &id); err != nil {
		return PreviewResult{}, fmt.Errorf("preview create: %w", mapOutboxErr(err))
	}
	r := PreviewResult{OK: ok, Code: code}
	if id != nil {
		r.Row = PreviewRow{ID: *id, ProviderID: providerID}
	}
	return r, nil
}

// AckCreate writes the row for an acknowledgement message. It returns ok false
// (no error) when the channel is disabled, the chat is not the owner's or the
// hourly cap is reached: the acknowledgement is then simply not sent.
func (s *Store) AckCreate(ctx context.Context, draftID, providerID, chatJID string) (PreviewRow, bool, error) {
	var id *string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_ack_create($1::uuid, $2, $3)::text`, draftID, providerID, chatJID).Scan(&id); err != nil {
		return PreviewRow{}, false, fmt.Errorf("ack create: %w", mapOutboxErr(err))
	}
	if id == nil {
		return PreviewRow{}, false, nil
	}
	return PreviewRow{ID: *id, ProviderID: providerID}, true, nil
}

// PreviewCancel cancels a preview or acknowledgement whose send was definitely
// refused locally.
func (s *Store) PreviewCancel(ctx context.Context, id string) (bool, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_preview_cancel($1::uuid)`, id).Scan(&ok); err != nil {
		return false, fmt.Errorf("preview cancel: %w", mapOutboxErr(err))
	}
	return ok, nil
}

// PreviewRef is the draft a quoted preview belongs to and the hash it showed.
type PreviewRef struct {
	DraftID    string
	ShownHash  string
	DraftState string
	// Channel, Kind, RiskClass and Target are the draft's own (migration 033), so
	// the dispatcher can re-check a class A draft before the self-chat YES.
	Channel   string
	Kind      string
	RiskClass string
	Target    json.RawMessage
}

// PreviewLookup finds the draft a quoted message id is the preview of. found is
// false for an unknown id and for an acknowledgement (never a preview).
func (s *Store) PreviewLookup(ctx context.Context, providerID string) (PreviewRef, bool, error) {
	var r PreviewRef
	var hash *string
	var target []byte
	err := s.Pool.QueryRow(ctx, `SELECT draft_id::text, shown_hash, draft_state, channel, kind, risk_class, target FROM outbox.outbox_preview_lookup($1)`,
		providerID).Scan(&r.DraftID, &hash, &r.DraftState, &r.Channel, &r.Kind, &r.RiskClass, &target)
	if errors.Is(err, pgx.ErrNoRows) {
		return PreviewRef{}, false, nil
	}
	if err != nil {
		return PreviewRef{}, false, fmt.Errorf("preview lookup: %w", mapOutboxErr(err))
	}
	r.ShownHash = deref(hash)
	r.Target = target
	return r, true, nil
}

// SelfChatEvidenceRow is one used piece of self-chat evidence, as the daily
// cross-check reads it (ids, decision and times only).
type SelfChatEvidenceRow struct {
	RawItemID      string
	PreviewID      string
	DraftID        string
	Decision       string
	UsedAt         time.Time
	DraftCreatedAt time.Time
	SelfUsers      []string // the owner's own user parts (phone and LID digits)
}

// SelfChatEvidenceList lists evidence used in the last 48 hours (retention only).
func (s *Store) SelfChatEvidenceList(ctx context.Context, limit int) ([]SelfChatEvidenceRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT evidence_raw_item_id::text, quoted_preview_id, draft_id::text, decision, used_at, draft_created_at, self_users
		FROM outbox.outbox_selfchat_evidence_list($1)`, limit)
	if err != nil {
		return nil, fmt.Errorf("selfchat evidence list: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []SelfChatEvidenceRow
	for rows.Next() {
		var r SelfChatEvidenceRow
		if err := rows.Scan(&r.RawItemID, &r.PreviewID, &r.DraftID, &r.Decision, &r.UsedAt, &r.DraftCreatedAt, &r.SelfUsers); err != nil {
			return nil, fmt.Errorf("selfchat evidence list: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// WhatsAppEvidence is the part of a landed WhatsApp raw row the daily evidence
// cross-check reads. No text: a suppressed reply stores none.
type WhatsAppEvidence struct {
	ChatJID    string
	SenderJID  string
	FromMe     bool
	IsGroup    bool
	Suppressed bool
	QuotedID   string
	Timestamp  time.Time
}

// WhatsAppEvidenceRow reads one landed WhatsApp raw row by id (the retention role
// can read raw_items). found is false when the row is gone or is not WhatsApp.
func (s *Store) WhatsAppEvidenceRow(ctx context.Context, rawItemID string) (WhatsAppEvidence, bool, error) {
	var raw []byte
	err := s.Pool.QueryRow(ctx, `SELECT payload FROM raw_items WHERE id = $1::uuid AND source = 'whatsapp'`, rawItemID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return WhatsAppEvidence{}, false, nil
	}
	if err != nil {
		return WhatsAppEvidence{}, false, fmt.Errorf("whatsapp evidence row: %w", err)
	}
	var p struct {
		ChatJID    string    `json:"chat_jid"`
		SenderJID  string    `json:"sender_jid"`
		FromMe     bool      `json:"from_me"`
		IsGroup    bool      `json:"is_group"`
		Suppressed bool      `json:"suppressed"`
		QuotedID   string    `json:"quoted_id"`
		Timestamp  time.Time `json:"timestamp"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return WhatsAppEvidence{}, true, nil // present but unreadable: every check below fails
	}
	return WhatsAppEvidence{ChatJID: p.ChatJID, SenderJID: p.SenderJID, FromMe: p.FromMe, IsGroup: p.IsGroup,
		Suppressed: p.Suppressed, QuotedID: p.QuotedID, Timestamp: p.Timestamp}, true, nil
}
