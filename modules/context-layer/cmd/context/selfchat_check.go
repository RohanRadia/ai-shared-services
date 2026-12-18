package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// selfChatEvidenceCheck is the daily cross-check that closes the TODO(MS-05) in
// migration 025. A self-chat approval is made by the dispatcher process, which
// is also the process that reads WhatsApp and holds the writer role, so the
// database validates shape and binding but cannot see the phone. This job
// compares each piece of evidence used in the last 48 hours with the landed raw
// row it names: the row must exist, be from the owner (from_me), be in the
// owner's own one-to-one chat (chat and sender share a user part), quote the
// preview the approval says it quoted, be stored suppressed (no text, no
// document), and not be later than the approval or older than the draft. A
// mismatch is evidence of a forged approval or a bug: the job logs
// selfchat.evidence.mismatch with a count (never an id, address or text) and
// fails, so job_failed fires. It is detection, not prevention (accepted limit).
// It runs as context_retention and reads no message text.
func selfChatEvidenceCheck(ctx context.Context, st *store.Store) error {
	rows, err := st.SelfChatEvidenceList(ctx, 1000)
	if err != nil {
		return fmt.Errorf("selfchat evidence: %w", err)
	}
	bad := 0
	for _, r := range rows {
		ev, found, err := st.WhatsAppEvidenceRow(ctx, r.RawItemID)
		if err != nil {
			return fmt.Errorf("selfchat evidence: %w", err)
		}
		if !evidenceMatches(r, ev, found) {
			bad++
		}
	}
	if bad > 0 {
		slog.Error("selfchat.evidence.mismatch", "checked", len(rows), "mismatched", bad)
		return errors.New("selfchat evidence: a self-chat approval does not match its landed message")
	}
	slog.Info("selfchat evidence check", "checked", len(rows), "mismatched", 0)
	return nil
}

// userPart is the digits before the server and device of a JID.
func userPart(jid string) string {
	if i := strings.IndexAny(jid, "@:"); i >= 0 {
		return jid[:i]
	}
	return jid
}

func evidenceMatches(r store.SelfChatEvidenceRow, ev store.WhatsAppEvidence, found bool) bool {
	if !found || !ev.FromMe || ev.IsGroup || !ev.Suppressed {
		return false
	}
	// The chat and the sender are both the owner's own account (phone or LID form).
	if !isOwner(r.SelfUsers, ev.ChatJID) || !isOwner(r.SelfUsers, ev.SenderJID) {
		return false
	}
	if ev.QuotedID != r.PreviewID {
		return false
	}
	// The message is not older than the draft and not later than the approval.
	if ev.Timestamp.Before(r.DraftCreatedAt.Add(-time.Second)) || ev.Timestamp.After(r.UsedAt.Add(time.Minute)) {
		return false
	}
	return true
}

func isOwner(users []string, jid string) bool {
	u := userPart(jid)
	for _, s := range users {
		if u != "" && s == u {
			return true
		}
	}
	return false
}
