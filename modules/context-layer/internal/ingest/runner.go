// Package ingest is the shared pull-and-process framework.
//
// A puller lands raw items, then returns the checkpoint that is safe to store.
// The runner writes that checkpoint only after Pull returns nil, so a crash
// mid-batch leaves the old cursor in place. Landing is idempotent, so the
// retry writes the same rows again and then moves the cursor forward.
//
// A puller may also set Item.Cursor to checkpoint after a single item. That
// cursor is saved only after that item has been landed.
//
// A puller may return *CheckpointError when a pull fails but a cursor is still
// safe to store. The runner saves that cursor, then records the failure. The
// cursor must not move past a UID that was not landed, except a UID the puller
// has marked poison after its retry limit.
package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// ErrNotConfigured means the source has no credentials yet. The runner records
// source_health as not_configured and does not treat it as a failure, so a
// scheduler does not page before the owner has loaded the secret.
var ErrNotConfigured = errors.New("source not configured")

// CheckpointError is a failed pull that still carries a cursor safe to store.
// The runner saves Cursor and then records the failure. Cursor must not skip
// a message that was not landed, except a UID the puller has given up on.
type CheckpointError struct {
	Err    error
	Cursor json.RawMessage
}

func (e *CheckpointError) Error() string {
	if e == nil || e.Err == nil {
		return "checkpoint"
	}
	return e.Err.Error()
}

func (e *CheckpointError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Item is one raw record to land.
type Item struct {
	SourceID   string
	ReceivedAt time.Time
	Payload    []byte
	Hash       string
	// Cursor, when set, is saved immediately after this item lands, or after
	// it is quarantined.
	Cursor json.RawMessage
	// QuarantineKey is the stable identity the quarantine id is derived from
	// when this item cannot be landed: the Message-ID for mail. Empty means
	// SourceID. It is hashed and never stored or logged as is.
	QuarantineKey string
	// Mailbox and UID locate a mail item for the quarantine record. Other
	// sources leave them empty.
	Mailbox string
	UID     uint32
	// UIDValidity, with Mailbox and UID, is the mail item's source location. The
	// runner records it after the item lands (MS-11), so a message found in a
	// second folder, which lands as a no-op on Message-ID, still gets a row.
	UIDValidity uint32
	// Role is the kind of folder Mailbox is (inbox, sent, archive, user),
	// decided by the puller from SPECIAL-USE or the Sent-name fallback. The
	// runner stores it with the location (migration 035) and logs it in place
	// of the folder name, which can be personal (MS-11b).
	Role string

	// Backlog says the item belongs to an initial or catch-up listing, not a
	// fresh change, so the processor claims it behind live items
	// (store.DefaultPriority).
	Backlog bool

	// Poison marks a UID the puller has given up on (SA-448): SEARCH listed it
	// for the whole confirmation period and FETCH never returned it. It has no
	// payload and is not landed. The runner records it in ingest_quarantine
	// under PoisonSQLState, counts it toward the quarantine bound, and saves
	// Cursor (which passes the UID) only after that record is durable.
	// QuarantineKey, Mailbox and UID identify it.
	Poison bool

	// QuarantineCode, when set, makes the item quarantine-only like Poison but
	// under this 5-character reason code (for example ParseSQLState for a
	// fetched message the puller could not parse). Payload is not landed.
	// Poison with an empty QuarantineCode means PoisonSQLState.
	QuarantineCode string
}

// MessageIDCollisionSQLState is the reason code stored in
// ingest_quarantine.sqlstate for a message whose Message-ID already has a raw
// row with different content (MS-11b). Like POISN and PARSE it is not a
// Postgres SQLSTATE and fits the ^[0-9A-Z]{5}$ check.
const MessageIDCollisionSQLState = "MIDCX"

// MessageIDCollisionKey is the quarantine key of a colliding message. It is the
// message's own location, not the Message-ID, so two forged copies are two rows
// and the original message's id is never reused.
func MessageIDCollisionKey(mailbox string, uidValidity, uid uint32) string {
	return fmt.Sprintf("collision/%s/%d/%d", mailbox, uidValidity, uid)
}

func roleOrUnknown(role string) string {
	if role == "" {
		return "unknown"
	}
	return role
}

// PoisonSQLState is the 5-character reason code stored in
// ingest_quarantine.sqlstate for a skipped poison UID. It is not a Postgres
// SQLSTATE (those are never "POISN"); like the bridge's PARSE and OTHER it
// fits the table's ^[0-9A-Z]{5}$ check.
const PoisonSQLState = "POISN"

// ParseSQLState is the reason code for a message the source fetched but could
// not parse. It matches the bridge's QuarantineKindParse.
const ParseSQLState = "PARSE"

// Quarantine bounds (SA-445). An item whose own data the database refuses is
// recorded and passed so it cannot block later items. More than
// MaxQuarantinePerRun in one run, or more than MaxQuarantinePercent of the
// items handed over in the run, halts the source instead: that many failures
// is a systemic fault, not one odd message, and skipping on would lose mail
// silently. The percentage rule needs at least two quarantined items, because
// a live IMAP delta is often a single message and one poison message must not
// halt the mailbox (that is the head-of-line block this replaces).
const (
	MaxQuarantinePerRun  = 5
	MaxQuarantinePercent = 1
)

// ErrQuarantineHalt is returned while a source is halted for quarantining
// too many items. The owner clears it with context ingest --clear-quarantine-halt.
var ErrQuarantineHalt = errors.New("quarantine_halt")

// QuarantineID is the 12-hex id a quarantined item is recorded under: the
// first 12 hex digits of SHA-256 of key (the Message-ID for mail).
func QuarantineID(key string) string {
	return store.ShortHash(key)
}

// QuarantineHalts reports whether q quarantined items out of attempted items
// handed over in one run trip the bound. The WhatsApp bridge applies the same
// bound to one history-sync blob (internal/bridge/quarantine.go).
func QuarantineHalts(q, attempted int) bool {
	if q > MaxQuarantinePerRun {
		return true
	}
	return q >= 2 && q*100 > attempted*MaxQuarantinePercent
}

// Puller reads one source from its checkpoint.
//
// The cursor returned by Pull is saved only when Pull returns a nil error.
// It must describe a position that is safe once every successful Emit in this
// call has been landed.
type Puller interface {
	Name() string
	Pull(ctx context.Context, cursor json.RawMessage, emit func(context.Context, Item) error) (json.RawMessage, error)
}

// PendingReporter is an optional Puller that can report deferred (not yet
// skipped) items after Pull. The runner writes them to source_health.
type PendingReporter interface {
	PendingHealth() (count int, oldest *time.Time, deferredThisRun int)
}

// SentSyncStatus is the BUI-31 Sent folder sync state reported by the email
// puller so the runner can mirror it to source_health ('email_sent').
type SentSyncStatus struct {
	Enabled  bool
	Status   string // "ok", "degraded", or "disabled"
	Reason   string
	LastOKAt time.Time
	Since    time.Time
}

// SentSyncReporter is an optional Puller interface implemented by the email
// source to mirror Sent coverage health into source_health.
type SentSyncReporter interface {
	SentSyncHealth() (SentSyncStatus, bool)
}

// Runner lands items and records source health.
type Runner struct {
	Store *store.Store
	// OnLand, when set, is called with the source name after each item is
	// durably landed. It carries no ids or content.
	OnLand func(source string)
}

func (r *Runner) recordPending(ctx context.Context, p Puller) error {
	pr, ok := p.(PendingReporter)
	if !ok {
		return nil
	}
	count, oldest, deferred := pr.PendingHealth()
	return r.Store.RecordPending(ctx, p.Name(), count, oldest, deferred)
}

func (r *Runner) recordSentSync(ctx context.Context, p Puller) error {
	sr, ok := p.(SentSyncReporter)
	if !ok {
		return nil
	}
	st, active := sr.SentSyncHealth()
	if !active {
		return nil
	}
	return r.Store.RecordSentSyncHealth(ctx, st.Enabled, st.Status, st.Reason, st.LastOKAt, st.Since)
}

// Run pulls one source once.
func (r *Runner) Run(ctx context.Context, p Puller) error {
	_, err := r.RunCounted(ctx, p)
	if errors.Is(err, ErrNotConfigured) {
		// Already recorded as not_configured; the scheduler must not page.
		return nil
	}
	return err
}

// RunCounted is Run that also returns how many items changed in raw_items.
// Unlike Run it returns an error wrapping ErrNotConfigured (after recording
// the not_configured status) so a caller such as sync_now can report it.
func (r *Runner) RunCounted(ctx context.Context, p Puller) (int, error) {
	cur, err := r.Store.GetCheckpoint(ctx, p.Name())
	if err != nil {
		return 0, err
	}
	halted, err := r.Store.QuarantineHaltedAt(ctx, p.Name())
	if err != nil {
		return 0, err
	}
	if halted != nil {
		// Do not pull: the next item would be quarantined and passed too.
		msg := fmt.Sprintf("%s: halted since %s, too many items quarantined; review, then context ingest --source %s --clear-quarantine-halt",
			ErrQuarantineHalt, halted.UTC().Format(time.RFC3339), p.Name())
		_ = r.Store.RecordFailure(ctx, p.Name(), msg)
		return 0, fmt.Errorf("%s: %w", p.Name(), ErrQuarantineHalt)
	}
	ctx, degraded := WithDegradedSink(ctx)
	landed, attempted, quarantined, locConflicts := 0, 0, 0, 0
	next, err := p.Pull(ctx, cur, func(ctx context.Context, item Item) error {
		attempted++
		if item.Poison || item.QuarantineCode != "" {
			code := item.QuarantineCode
			if code == "" {
				code = PoisonSQLState
			}
			quarantined++
			return r.quarantine(ctx, p.Name(), item, code, quarantined, attempted)
		}
		if item.Hash == "" && len(item.Payload) > 0 {
			sum := sha256.Sum256(item.Payload)
			item.Hash = hex.EncodeToString(sum[:])
		}
		res, err := r.Store.LandPriority(ctx, p.Name(), item.SourceID, item.Payload, item.Hash, item.ReceivedAt,
			store.DefaultPriority(p.Name(), item.Backlog, item.ReceivedAt, time.Now()))
		if errors.Is(err, store.ErrMessageIDCollision) {
			// A different message under a Message-ID that already has a row
			// (MS-11b). The original row is untouched; the newcomer is
			// quarantined under its own folder/UIDVALIDITY/UID id, and no
			// location is recorded for it.
			item.QuarantineKey = MessageIDCollisionKey(item.Mailbox, item.UIDValidity, item.UID)
			quarantined++
			return r.quarantine(ctx, p.Name(), item, MessageIDCollisionSQLState, quarantined, attempted)
		}
		if err != nil {
			code, rowFault := store.RowSQLState(err)
			if !rowFault {
				return err
			}
			quarantined++
			return r.quarantine(ctx, p.Name(), item, code, quarantined, attempted)
		}
		if res.Changed {
			landed++
		}
		if r.OnLand != nil {
			r.OnLand(p.Name())
		}
		if p.Name() == "email" && item.Mailbox != "" && item.UIDValidity != 0 && item.UID != 0 {
			// Before the cursor is saved: a failure here fails the pull and the
			// retry records it (the land above is idempotent).
			err := r.Store.RecordEmailLocation(ctx, item.SourceID, item.Mailbox, item.Role, item.UIDValidity, item.UID)
			if errors.Is(err, store.ErrLocationConflict) {
				// Fail closed: the existing location row is kept. Count it, say
				// so in source_health, and let later items land.
				locConflicts++
				slog.Warn("email location conflict; original kept", "id", store.LogID("email", item.SourceID), "role", roleOrUnknown(item.Role), "uid", item.UID)
				Degrade(ctx, "email location conflicts kept as they were: "+strconv.Itoa(locConflicts))
			} else if err != nil {
				return err
			}
		}
		r.joinOutbox(ctx, p.Name(), item)
		if len(item.Cursor) > 0 {
			if err := r.Store.SaveCheckpoint(ctx, p.Name(), item.Cursor); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotConfigured) {
			slog.Info("source not configured", "source", p.Name())
			if rerr := r.Store.RecordStatus(ctx, p.Name(), "not_configured", err.Error()); rerr != nil {
				return landed, rerr
			}
			return landed, err
		}
		var held *CheckpointError
		if errors.As(err, &held) && len(held.Cursor) > 0 {
			if saveErr := r.Store.SaveCheckpoint(ctx, p.Name(), held.Cursor); saveErr != nil {
				_ = r.Store.RecordFailure(ctx, p.Name(), saveErr.Error())
				return landed, fmt.Errorf("%s: %w", p.Name(), saveErr)
			}
		}
		_ = r.Store.RecordFailure(ctx, p.Name(), err.Error())
		if detail := degraded.Detail(); detail != "" {
			_ = r.Store.RecordDegraded(ctx, p.Name(), detail)
		} else {
			_ = r.Store.ClearDegraded(ctx, p.Name())
		}
		_ = r.recordPending(ctx, p)
		_ = r.recordSentSync(ctx, p)
		return landed, fmt.Errorf("%s: %w", p.Name(), err)
	}
	if len(next) > 0 {
		if err := r.Store.SaveCheckpoint(ctx, p.Name(), next); err != nil {
			_ = r.Store.RecordFailure(ctx, p.Name(), err.Error())
			return landed, err
		}
	}
	slog.Info("source pulled", "source", p.Name(), "landed", landed)
	if detail := degraded.Detail(); detail != "" {
		slog.Warn("source degraded", "source", p.Name(), "detail", detail)
		if err := r.Store.RecordDegraded(ctx, p.Name(), detail); err != nil {
			return landed, err
		}
	} else if err := r.Store.ClearDegraded(ctx, p.Name()); err != nil {
		return landed, err
	}
	if err := r.Store.RecordSuccess(ctx, p.Name(), landed); err != nil {
		return landed, err
	}
	if err := r.recordSentSync(ctx, p); err != nil {
		return landed, err
	}
	return landed, r.recordPending(ctx, p)
}

// quarantine records an item the database refused and, inside the bound,
// saves its cursor so later items land. Past the bound it halts the source
// and returns an error without moving the cursor. The record and the log
// line carry the 12-hex id, mailbox, UID and SQLSTATE only.
func (r *Runner) quarantine(ctx context.Context, source string, item Item, code string, q, attempted int) error {
	key := item.QuarantineKey
	if key == "" {
		key = item.SourceID
	}
	rec := store.Quarantine{Source: source, ItemID: QuarantineID(key), Mailbox: item.Mailbox, UID: item.UID, SQLState: code}
	if err := r.Store.RecordQuarantine(ctx, rec); err != nil {
		return err
	}
	if QuarantineHalts(q, attempted) {
		slog.Error("ingest quarantine halt", "source", source, "id", rec.ItemID, "role", roleOrUnknown(item.Role), "uid", rec.UID,
			"sqlstate", code, "quarantined", q, "attempted", attempted)
		msg := fmt.Sprintf("%s: %d items quarantined of %d in one run (limit %d, or %d%%)",
			ErrQuarantineHalt, q, attempted, MaxQuarantinePerRun, MaxQuarantinePercent)
		if err := r.Store.HaltForQuarantine(ctx, source, msg); err != nil {
			return err
		}
		return fmt.Errorf("%w: %d of %d items in one run", ErrQuarantineHalt, q, attempted)
	}
	slog.Warn("ingest item quarantined", "source", source, "id", rec.ItemID, "role", roleOrUnknown(item.Role), "uid", rec.UID, "sqlstate", code)
	if len(item.Cursor) > 0 {
		if err := r.Store.SaveCheckpoint(ctx, source, item.Cursor); err != nil {
			return err
		}
	}
	return nil
}

// RunAll pulls every source. One failure does not skip the others.
func (r *Runner) RunAll(ctx context.Context, pullers ...Puller) error {
	var errs []error
	for _, p := range pullers {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if err := r.Run(ctx, p); err != nil {
			slog.Error("source pull failed", "source", p.Name(), "err", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
