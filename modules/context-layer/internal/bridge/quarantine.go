package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.mau.fi/whatsmeow/types"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
)

// WhatsApp quarantine (SA-445 R3, security reviewer 14.12).
//
// Live messages: a refused message is not acked, so WhatsApp redelivers it
// (invariant 6). A message the database keeps refusing would loop forever,
// so refusals are counted per 12-hex message hash in memory. Below
// LiveRefusalLimit the message is still refused (redelivered). At the limit
// it is recorded in ingest_quarantine (hash, SQLSTATE or kind, no content)
// and only then acked. If the record cannot be written the message is not
// acked: nothing is passed without a record.
//
// Bound for live messages: more than ingest.MaxQuarantinePerRun quarantined
// within liveQuarantineWindow halts WhatsApp quarantining. The message that
// trips it is recorded but not acked, quarantine_halted_at is set (observe
// fails), and while halted a refused message is never acked, so it is
// redelivered as before R3. Messages that land still land. The owner clears
// it with `context ingest --source whatsapp --clear-quarantine-halt`.
//
// History sync: whatsmeow deletes the blob after dispatch and the phone sends
// it once, at pairing, so a refused history message can never be redelivered.
// Every refusal (a land failure, a message whatsmeow cannot parse, or a
// conversation id that is not a JID) is recorded in ingest_quarantine and
// counted in source_health.quarantined. The bound is the ingest bound applied
// to one blob (more than 5, or at least 2 and more than 1% of the blob's
// messages); tripping it sets the halt so observe fails, but landing and
// quarantining the rest of the blob continue, because stopping would lose
// every later message in a one-shot blob on first pairing. The halt is a loud
// review flag here, never a reason to drop.

// LiveRefusalLimit is how many times one live message is refused before it is
// quarantined and acked.
const LiveRefusalLimit = 3

// Kinds stored in ingest_quarantine.sqlstate when there is no SQLSTATE. They
// fit the column's CHECK (five of [0-9A-Z]) and no Postgres class uses them.
const (
	// QuarantineKindParse: a history message whatsmeow could not parse, a
	// conversation id that is not a JID, or a message with no id.
	QuarantineKindParse = "PARSE"
	// QuarantineKindOther: a land error that carries no SQLSTATE.
	QuarantineKindOther = "OTHER"
)

const (
	liveQuarantineWindow = time.Hour
	// maxTrackedRefusals bounds the in-memory counter. Past it the counter is
	// reset: that only delays a quarantine (more redeliveries), never skips.
	maxTrackedRefusals = 4096
)

var sqlstateShape = regexp.MustCompile(`^[0-9A-Z]{5}$`)

// quarantineCode is the SQLSTATE of a land error, or a kind.
func quarantineCode(err error) string {
	if code, ok := store.RowSQLState(err); ok {
		return code
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && sqlstateShape.MatchString(pg.Code) {
		return pg.Code
	}
	return QuarantineKindOther
}

// refusalTracker counts refusals of live messages by 12-hex hash and the
// times of recent live quarantines. It lives as long as the process, so it
// survives WhatsApp redelivery; a restart starts the count again.
type refusalTracker struct {
	mu     sync.Mutex
	counts map[string]int
	recent []time.Time
}

func (t *refusalTracker) refuse(hash string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts == nil || len(t.counts) >= maxTrackedRefusals {
		t.counts = map[string]int{}
	}
	t.counts[hash]++
	return t.counts[hash]
}

func (t *refusalTracker) forget(hash string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.counts, hash)
}

// quarantined notes one live quarantine at now and returns how many there
// were within the window, this one included.
func (t *refusalTracker) quarantined(now time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	keep := t.recent[:0]
	for _, at := range t.recent {
		if now.Sub(at) < liveQuarantineWindow {
			keep = append(keep, at)
		}
	}
	t.recent = append(keep, now)
	return len(t.recent)
}

// refuseLive handles a live message whose land failed and returns the ack
// decision: false (redeliver) below the limit, while halted, or when the
// quarantine cannot be recorded; true once it is recorded.
func (r *Runner) refuseLive(ctx context.Context, chat types.JID, id types.MessageID, landErr error) bool {
	hash := MessageHash(id)
	kind := ChatKind(chat)
	if ctx.Err() != nil {
		// Shutting down: not the message's fault, not counted.
		slog.Error("whatsapp_land_failed", "chat", kind, "msg_hash", hash, "kind", ErrKind(landErr))
		return false
	}
	n := r.refused.refuse(hash)
	slog.Error("whatsapp_land_failed", "chat", kind, "msg_hash", hash, "kind", ErrKind(landErr), "refusals", n)
	if n < LiveRefusalLimit {
		return false
	}
	halted, err := r.Store.QuarantineHaltedAt(ctx, "whatsapp")
	if err != nil {
		slog.Error("whatsapp_quarantine_failed", "chat", kind, "msg_hash", hash, "kind", ErrKind(err))
		return false
	}
	if halted != nil {
		slog.Error("whatsapp_quarantine_halted", "chat", kind, "msg_hash", hash, "acked", false)
		return false
	}
	code := quarantineCode(landErr)
	if err := r.Store.RecordQuarantine(ctx, store.Quarantine{Source: "whatsapp", ItemID: hash, SQLState: code}); err != nil {
		slog.Error("whatsapp_quarantine_failed", "chat", kind, "msg_hash", hash, "kind", ErrKind(err))
		return false
	}
	r.refused.forget(hash)
	if recent := r.refused.quarantined(time.Now()); recent > ingest.MaxQuarantinePerRun {
		slog.Error("whatsapp_quarantine_halt", "path", "live", "chat", kind, "msg_hash", hash, "code", code, "quarantined", recent)
		msg := fmt.Sprintf("%s: %d live whatsapp messages quarantined within %s (limit %d); refused messages are no longer acked",
			ingest.ErrQuarantineHalt, recent, liveQuarantineWindow, ingest.MaxQuarantinePerRun)
		if err := r.Store.HaltForQuarantine(ctx, "whatsapp", msg); err != nil {
			slog.Error("whatsapp_quarantine_failed", "chat", kind, "msg_hash", hash, "kind", ErrKind(err))
		}
		return false
	}
	slog.Warn("whatsapp_quarantined", "path", "live", "chat", kind, "msg_hash", hash, "code", code, "refusals", n)
	return true
}

// historyRefusal is one history message that could not be landed.
type historyRefusal struct {
	chatKind string
	// keyID is the message id from the history key, if any.
	keyID types.MessageID
	// convID, timestamp and index place a message with no key id. They are
	// hashed together into the quarantine id and never logged.
	convID    string
	timestamp uint64
	index     int
	code      string
}

// itemID is the quarantine id: the message hash when the key has an id (the
// same id a live copy or the landed row would log), else a hash of the
// conversation, timestamp and position.
func (h historyRefusal) itemID() string {
	if h.keyID != "" {
		return MessageHash(h.keyID)
	}
	return store.ShortHash(fmt.Sprintf("%s/%d/%d", h.convID, h.timestamp, h.index))
}

// quarantineHistory records one refused history message. The log carries
// the chat kind, the message hash (only when it is a hash of the message id;
// a position hash includes the conversation JID and is not logged) and the
// code.
func (r *Runner) quarantineHistory(ctx context.Context, h historyRefusal) error {
	id := h.itemID()
	if err := r.Store.RecordQuarantine(ctx, store.Quarantine{Source: "whatsapp", ItemID: id, SQLState: h.code}); err != nil {
		return err
	}
	if h.keyID != "" {
		slog.Warn("whatsapp_quarantined", "path", "history", "chat", h.chatKind, "msg_hash", id, "code", h.code)
	} else {
		slog.Warn("whatsapp_quarantined", "path", "history", "chat", h.chatKind, "id_from", "position", "code", h.code)
	}
	return nil
}
