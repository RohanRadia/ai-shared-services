package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
)

// ErrEphemeralSessionDir means the session path would not survive a redeploy.
var ErrEphemeralSessionDir = errors.New("whatsapp session directory is not persistent")

// ValidateSessionDir rejects empty paths and the well-known ephemeral
// mountpoints. A subdirectory of /tmp is allowed so tests can open a store;
// production sets WHATSAPP_SESSION_DIR to the persistent disk mount.
func ValidateSessionDir(dir string) error {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "." || clean == "" {
		return fmt.Errorf("%w: WHATSAPP_SESSION_DIR is empty", ErrEphemeralSessionDir)
	}
	switch clean {
	case "/", "/tmp", "/var/tmp", "/dev/shm", "/run", "/dev":
		return fmt.Errorf("%w: %s", ErrEphemeralSessionDir, clean)
	default:
		return nil
	}
}

// Land writes one WhatsApp message and then the checkpoint.
//
// The caller must invoke this before acknowledging the event. Landing is
// idempotent on chat JID + message id, so a redelivery after a refused ack
// does not create a second row.
func Land(ctx context.Context, st *store.Store, msg payload.WhatsApp) error {
	return land(ctx, st, msg, store.PriorityLive)
}

// LandHistory is Land for a message from the pairing history-sync blob. The
// row takes the lowest claim band, so a backfill of any size never holds up
// live messages, mail or calendar (migration 013).
func LandHistory(ctx context.Context, st *store.Store, msg payload.WhatsApp) error {
	return land(ctx, st, msg, store.PriorityWhatsAppHistory)
}

// LandOwn lands a message that belongs to an outbox row (a message this account
// sent) under an explicit stable hash (payload.WhatsApp.OutboxHash), so the echo
// and the dispatcher's own copy are the same row whichever lands first.
func LandOwn(ctx context.Context, st *store.Store, msg payload.WhatsApp, hash string, prio store.Priority) error {
	return landHash(ctx, st, msg, prio, hash)
}

func land(ctx context.Context, st *store.Store, msg payload.WhatsApp, prio store.Priority) error {
	return landHash(ctx, st, msg, prio, "")
}

// landHash is land with an optional explicit hash; empty means contentHash.
func landHash(ctx context.Context, st *store.Store, msg payload.WhatsApp, prio store.Priority, hash string) error {
	if msg.ChatJID == "" || msg.MessageID == "" {
		return errors.New("whatsapp message is missing chat or id")
	}
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now().UTC()
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if hash == "" {
		if hash, err = contentHash(msg); err != nil {
			return err
		}
	}
	if _, err := st.LandPriority(ctx, "whatsapp", msg.SourceID(), raw, hash, msg.Timestamp, prio); err != nil {
		return err
	}
	cur, err := json.Marshal(struct {
		LastMessageAt time.Time `json:"last_message_at"`
		LastSourceID  string    `json:"last_source_id"`
	}{LastMessageAt: msg.Timestamp.UTC(), LastSourceID: msg.SourceID()})
	if err != nil {
		return err
	}
	return st.SaveCheckpoint(ctx, "whatsapp", cur)
}

// contentHash is the SHA-256 of the message without its enrichment fields
// (SenderPN, SenderContactName). Both are omitempty, so for a message that
// carries neither the bytes, and therefore the hash, are exactly what the
// bridge computed before MS-00a; a finished row that is redelivered with the
// enrichment attached keeps its hash and stays done (invariant 2) instead of
// being reset to pending. Only a change to the message itself resets it.
func contentHash(msg payload.WhatsApp) (string, error) {
	msg.SenderPN, msg.SenderContactName = "", ""
	b, err := json.Marshal(msg)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
