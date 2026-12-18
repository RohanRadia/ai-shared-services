package ingest

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
)

// This file is the corpus side of the mail de-duplication join (MS-03, v2
// section 10.3). The dispatcher writes the Message-ID to the outbox before it
// sends. When the Sent copy is landed (the normal ingest path, same upsert key
// mid:<Message-ID>, so there is never a second document) the writer links the
// raw row to the outbox row: by Message-ID first, then by the private
// X-Context-Outbox header, then, only for a Sent-folder message from the last
// 72 hours and only when exactly one unlinked row fits, by a heuristic that is
// flagged for review. A failure here never fails the pull: the join is retried
// by the next landing of the same message and by the dispatcher's reconciler.
// Nothing is logged but counts and the join method.

// sentLike reports whether a mailbox name is a Sent folder.
func sentLike(mailbox string) bool {
	return strings.Contains(strings.ToLower(mailbox), "sent")
}

func (r *Runner) joinOutbox(ctx context.Context, source string, item Item) {
	if source != "email" || (item.Role != "sent" && !sentLike(item.Mailbox)) || len(item.Payload) == 0 {
		return
	}
	var e payload.Email
	if err := json.Unmarshal(item.Payload, &e); err != nil {
		return
	}
	rawID, ok, err := r.Store.RawItemID(ctx, source, item.SourceID)
	if err != nil || !ok {
		return
	}
	mid := strings.Trim(e.MessageID, "<> \t")
	if mid != "" {
		if linked, err := r.Store.OutboxLinkRaw(ctx, "<"+mid+">", rawID, "", "sent_folder"); err != nil {
			slog.Warn("outbox join failed", "step", "message_id")
		} else if linked {
			return
		}
	}
	from := ""
	if len(e.From) > 0 {
		from = e.From[0].Email
	}
	if e.OutboxRef != "" && from != "" {
		if linked, err := r.Store.OutboxLinkRawByRef(ctx, e.OutboxRef, rawID, from, "sent_folder"); err != nil {
			slog.Warn("outbox join failed", "step", "ref")
		} else if linked {
			return
		}
	}
	if from == "" || e.Date.IsZero() || time.Since(e.Date) > 72*time.Hour {
		return
	}
	var rcpt []string
	for _, a := range append(append([]payload.Address{}, e.To...), e.Cc...) {
		rcpt = append(rcpt, strings.ToLower(strings.TrimSpace(a.Email)))
	}
	sort.Strings(rcpt)
	if _, err := r.Store.OutboxLinkRawHeuristic(ctx, rawID, store.HeuristicMatch{
		From: from, Recipients: rcpt, Subject: e.Subject, BodySHA: store.BodySHA(e.Body), Date: e.Date,
	}); err != nil {
		slog.Warn("outbox join failed", "step", "heuristic")
	}
}

// linkOutboxDocument is the processor half (context_processor): the finished
// document for a raw row the writer linked to an outbox row. Best effort.
func linkOutboxDocument(ctx context.Context, st *store.Store, c store.Claimed) {
	if c.Source != "email" && c.Source != "whatsapp" {
		return
	}
	var docID string
	if err := st.Pool.QueryRow(ctx, `SELECT id::text FROM documents WHERE raw_item_id = $1`, c.ID).Scan(&docID); err != nil {
		return
	}
	if c.Source == "whatsapp" {
		// An own message links by its provider id (the WhatsApp message id), which
		// the dispatcher wrote before it sent: that needs no raw link to exist yet,
		// so the order of echo, ack and processing does not matter (FF-DD-WA-1).
		var m struct {
			FromMe    bool   `json:"from_me"`
			MessageID string `json:"message_id"`
		}
		if json.Unmarshal(c.Payload, &m) == nil && m.FromMe && m.MessageID != "" {
			if _, err := st.OutboxLinkDocument(ctx, m.MessageID, docID); err != nil {
				slog.Warn("outbox document join failed")
			}
		}
		return
	}
	if _, err := st.OutboxLinkDocumentByRaw(ctx, c.ID.String(), docID); err != nil {
		slog.Warn("outbox document join failed")
	}
}
