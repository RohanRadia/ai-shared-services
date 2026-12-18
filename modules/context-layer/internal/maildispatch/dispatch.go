// Package maildispatch is the logical mail dispatcher (MS-03): one path inside
// the one worker process, not a separate unit and not a separate service
// account (F04 / D9: the worker is one process with one identity, so a worker
// compromise is residual R-VM; nothing here claims otherwise). It is inert:
// RunOnce does nothing at all unless the email control row is enabled AND the
// dedicated SMTP password secret holds a real value, and neither is true in this
// repository. Nothing in a test or a default configuration reaches a real mail
// server.
//
// Order of one send, each step a gate that fails closed:
//
//  1. control enabled (database row; default disabled)
//  2. dedicated SMTP credential present (placeholder REPLACE_ME means none)
//  3. shared login breaker closed (IMAP and SMTP count together)
//  4. the write-ahead Message-ID is chosen, then outbox_claim (kill switch, caps,
//     content hash, class A gate and eligibility, the test-window allowlist and slot,
//     all repeated there); the allowlist is then asked again here (migration 046)
//  5. render the MIME once, verify it (mailcompose.VerifyMIMEFor) and store the
//     exact bytes (write-ahead) before any SMTP byte
//  6. verify the same bytes again, re-check the control row, and perform a
//     fresh row-locked re-read of the claimed row's state (outbox_dispatch_check;
//     lock released when the check statement ends, not held through SMTP)
//     immediately before the provider call
//  7. one submission over STARTTLS (smtpsend). Never retried: a failure after
//     DATA began is unknown and is only ever resolved from the Sent folder
//  8. after MarkSent only, and only with ICLOUD_APPEND_SENT on: one Sent copy
//     (SentCopy, Round 104), an IMAP login with the same SMTP credential and a
//     private breaker, APPEND of exactly the submitted bytes to the \Sent folder.
//     Its outcome is logged ("sent copy", result and class) and returned in
//     Result.SentCopy; it never changes the row, the channel or the breaker
//
// There are no quiet hours (Round 104, the owner t299u): an approved row is sent as
// soon as every gate above passes, at any hour. (The dedicated SMTP credential of
// step 2 is read only after the claim; see RunOnce.)
//
// Logs carry codes and counts only: no address, subject, body, Message-ID or
// credential.
package maildispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // keep Europe/London loadable on a minimal image (reconcile, notes and tidyup load it)

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testwindow"
)

// Channel is the outbox channel this dispatcher serves.
const Channel = "email"

// Result codes of RunOnce that are not outbox states.
const (
	CodeDisabled      = "channel_disabled"
	CodeNotConfigured = "not_configured"
	CodeBreakerOpen   = "breaker_open"
	CodeSent          = "sent"
	CodeUnknown       = "unknown"
	CodeFailed        = "failed"
)

// Fault points (crash injection in tests). smtpsend adds its own three.
const (
	PointAfterClaim = "after_claim" // claimed, nothing stored
	PointAfterStore = "after_store" // bytes stored, no SMTP byte yet
	PointBeforeSend = "before_send" // re-checks passed, provider call next
	PointAfterSMTP  = "after_smtp"  // 250 received, outbox not yet marked
	PointAfterMark  = "after_mark"  // marked sent, Sent copy not yet filed
)

// DB is the dispatcher's database surface (*store.Store on the context_dispatcher
// role).
type DB interface {
	ControlEnabled(ctx context.Context, channel string) (bool, error)
	ControlTrip(ctx context.Context, channel, code string) (bool, error)
	OutboxClaim(ctx context.Context, channel, providerID string, lease time.Duration) (store.OutboxClaimRow, error)
	OutboxDispatchCheck(ctx context.Context, draftID string) (string, error)
	StoreRawMIME(ctx context.Context, id string, raw []byte) (bool, error)
	MarkSent(ctx context.Context, id, providerChatJID string) error
	MarkUnknown(ctx context.Context, id, code string) error
	MarkFailed(ctx context.Context, id, code string) error
	ReapStale(ctx context.Context) (int, error)
	ExpireDue(ctx context.Context) (int, error)
	EmailReconcileList(ctx context.Context, limit int) ([]store.ReconcileRow, error)
	ResolveUnknownSent(ctx context.Context, id, method, actor string) error
	// Migration 046: the test-window allowlist (testwindow.Checker).
	TestWindowEnforced(ctx context.Context) (bool, error)
	TestAllowlistHas(ctx context.Context, kind, value string) (bool, error)
}

// Breaker is the shared Apple login breaker (*imap.Source implements it).
type Breaker interface {
	// BreakerOpen reports whether the shared breaker is refusing. It needs no
	// credential, so it is asked before the claim.
	BreakerOpen() (bool, time.Duration)
	SMTPAllow(user, pass string) (bool, time.Duration)
	SMTPRejected(user, pass string)
	SMTPAccepted()
}

// Mailbox is the Sent folder on the same account.
type Mailbox interface {
	// Has reports whether the Sent folder holds a message with this Message-ID.
	Has(ctx context.Context, messageID string) (bool, error)
	// Append files exactly these bytes in the Sent folder, flagged \Seen.
	Append(ctx context.Context, raw []byte, at time.Time) error
}

// Creds returns the SMTP login. It returns ingest.ErrNotConfigured while the
// dedicated secret still holds a placeholder (the state of every deployment until
// the owner adds a version).
type Creds func(ctx context.Context) (user, password string, err error)

// Dispatcher sends approved email. Create with New; use from one goroutine at a
// time (RunOnce holds a lock, so a second caller waits: no parallel sends).
type Dispatcher struct {
	DB      DB
	Creds   Creds
	Breaker Breaker
	Mail    Mailbox // nil: no Sent-folder work in Reconcile (nor at send time while SentCopy is nil)
	// SentCopy, when set, files the Sent copy at send time with the SMTP login
	// (Round 104) instead of fileSentCopy. Nil keeps the older fileSentCopy path.
	SentCopy SentCopier
	// SentCopyTimeout bounds the send-time Sent copy (default 30 s).
	SentCopyTimeout time.Duration
	SMTP            smtpsend.Config
	// From is the configured sender address (SEND_FROM_ADDRESS); its domain is
	// the Message-ID domain. Empty means not configured.
	From string
	// AppendSent files our own copy when the server did not (ICLOUD_APPEND_SENT).
	AppendSent bool
	// SentWait is how long to wait for a server-filed copy before APPEND
	// (default 10s); SentPoll is the poll step (default 1s).
	SentWait time.Duration
	SentPoll time.Duration
	// AppendAfter is how long a row must have been sent before the reconciler
	// appends a copy that is still missing (default 2 minutes).
	AppendAfter time.Duration
	Lease       time.Duration
	Now         func() time.Time
	// Attachments reads staged attachment/inline bytes from GCS pinned to the
	// exact generation stored in the draft payload (MS-08c). Nil means feature
	// unconfigured (attachment rows fail with render_failed).
	Attachments attach.Fetcher
	// AttachmentsEnabled is the emergency off-switch (nil defaults to true per
	// the owner override t312u). Explicit false fails attachment-bearing rows with
	// policy_blocked before GCS or SMTP, leaving plain drafts unchanged.
	AttachmentsEnabled *bool
	// Fault is called at the named points; a test panics from it to model a crash.
	Fault func(point string)

	mu sync.Mutex
}

// Result is what one RunOnce did. ID is the outbox row id (never logged by the
// dispatcher itself).
type Result struct {
	Code string
	ID   string
	// SentCopy is the send-time Sent copy outcome (appended, already_present or
	// failed); empty when none was attempted.
	SentCopy string
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Dispatcher) fault(p string) {
	if d.Fault != nil {
		d.Fault(p)
	}
}

func (d *Dispatcher) lease() time.Duration {
	if d.Lease > 0 {
		return d.Lease
	}
	return 5 * time.Minute
}

// MessageID builds the write-ahead id <uuid@domain> from the sender address.
func MessageID(from string) (string, error) {
	at := strings.LastIndex(from, "@")
	if at < 1 || at == len(from)-1 || strings.ContainsAny(from, " <>\r\n") {
		return "", errors.New("no sender domain")
	}
	return "<" + uuid.NewString() + "@" + from[at+1:] + ">", nil
}

// RunOnce makes at most one send attempt. It never blocks on a closed gate: it
// reports why it did nothing.
func (d *Dispatcher) RunOnce(ctx context.Context) (Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	// 1. The kill switch. Disabled means no secret is read and nothing is claimed.
	on, err := d.DB.ControlEnabled(ctx, Channel)
	if err != nil {
		return Result{}, fmt.Errorf("control: %w", err)
	}
	if !on {
		return Result{Code: CodeDisabled}, nil
	}
	mid, err := MessageID(d.From)
	if err != nil {
		return Result{Code: CodeNotConfigured}, nil
	}
	// 2. The shared breaker, asked without the credential.
	if open, _ := d.Breaker.BreakerOpen(); open {
		return Result{Code: CodeBreakerOpen}, nil
	}
	// 3. The credential is read only once there is a row to send (below), so an
	// idle tick never touches Secret Manager.
	// 4. Write-ahead id, then the claim (repeats kill switch, caps, hash, gate).
	row, err := d.DB.OutboxClaim(ctx, Channel, mid, d.lease())
	if err != nil {
		return Result{}, fmt.Errorf("claim: %w", err)
	}
	if row.Code != "ok" {
		return Result{Code: row.Code}, nil
	}
	// The write-ahead Message-ID on the row (t422u slot 2, any pre-assigned id)
	// is the one that must appear on the wire and in Sent. A freshly generated
	// mid is only used when the claim stored that same value.
	if row.ProviderID != "" {
		mid = row.ProviderID
	}
	d.fault(PointAfterClaim)
	// 4a. Round 84 / t422u (migration 046): the test-window allowlist, asked again on the
	// claimed row. Every To and Cc address must be exactly an allowlist row and there is no
	// Bcc; anything else, or a lookup error, fails the row before the credential is read and
	// before any SMTP byte.
	if !testwindow.Email(ctx, d.DB, row.Target) {
		return d.fail(ctx, row, testwindow.CodeNotAllowlisted, nil)
	}
	// 4b. The credential, after the claim. Not configured or an open breaker
	// fails closed: no provider call, the row is failed (never left in sending)
	// and, for a missing credential, the channel is tripped so the next tick
	// does not consume another draft.
	user, pass, err := d.Creds(ctx)
	if errors.Is(err, ingest.ErrNotConfigured) || (err == nil && (user == "" || pass == "")) {
		return d.failTrip(ctx, row, store.TripAuthFailed)
	}
	if err != nil {
		// Transient read failure: nothing was sent, so fail the claimed row
		// rather than leave it for the reaper to mark unknown.
		res, _ := d.fail(ctx, row, "provider_error", err)
		return res, fmt.Errorf("smtp credential: %w", err)
	}
	if ok, _ := d.Breaker.SMTPAllow(user, pass); !ok {
		return d.fail(ctx, row, "auth_failed", nil)
	}
	return d.send(ctx, row, mid, user, pass)
}

// finish uses a context that survives a cancelled parent: an outcome already
// known must reach the database.
func finishCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

func (d *Dispatcher) fail(ctx context.Context, row store.OutboxClaimRow, code string, cause error) (Result, error) {
	fc, cancel := finishCtx(ctx)
	defer cancel()
	if err := d.DB.MarkFailed(fc, row.ID, code); err != nil {
		return Result{ID: row.ID}, fmt.Errorf("mark failed: %w", err)
	}
	if s := scrubFailCause(cause); s != "" {
		slog.Warn("mail send failed", "code", code, "cause", s)
	} else {
		slog.Warn("mail send failed", "code", code)
	}
	return Result{Code: CodeFailed, ID: row.ID}, nil
}

// failTrip fails a claimed row that was never sent and trips the channel.
func (d *Dispatcher) failTrip(ctx context.Context, row store.OutboxClaimRow, trip string) (Result, error) {
	res, err := d.fail(ctx, row, "auth_failed", nil)
	fc, cancel := finishCtx(ctx)
	defer cancel()
	_, _ = d.DB.ControlTrip(fc, Channel, trip)
	if err == nil {
		res.Code = CodeNotConfigured
	}
	return res, err
}

func (d *Dispatcher) attachmentsEnabled() bool {
	return d.AttachmentsEnabled == nil || *d.AttachmentsEnabled
}

func (d *Dispatcher) send(ctx context.Context, row store.OutboxClaimRow, mid, user, pass string) (Result, error) {
	// 5. Inspect payload for attachments, fetch+verify staged bytes if present,
	// render once and verify; then store the exact bytes before any SMTP byte.
	var p mailcompose.Payload
	if err := jsonUnmarshal(row.Payload, &p); err != nil {
		return d.fail(ctx, row, "render_failed", err)
	}
	var partBytes map[string][]byte
	if len(p.Attachments) > 0 {
		if !d.attachmentsEnabled() {
			return d.fail(ctx, row, "policy_blocked", errors.New("attachments disabled"))
		}
		if d.Attachments == nil {
			return d.fail(ctx, row, "render_failed", errors.New("fetcher unconfigured"))
		}
		var err error
		partBytes, err = attach.FetchAndVerify(ctx, d.Attachments, p.Attachments)
		if err != nil {
			switch {
			case errors.Is(err, attach.ErrAttachmentChanged):
				return d.fail(ctx, row, "attachment_changed", err)
			case errors.Is(err, attach.ErrInlineInvalid):
				return d.fail(ctx, row, "inline_invalid", err)
			case errors.Is(err, attach.ErrPolicyBlocked):
				return d.fail(ctx, row, "policy_blocked", err)
			default:
				return d.fail(ctx, row, "render_failed", err)
			}
		}
	}
	raw, err := mailcompose.RenderMIMEWithParts(row.Target, row.Payload, partBytes, mid, d.now(), row.ID)
	if err != nil {
		switch {
		case errors.Is(err, attach.ErrAttachmentChanged):
			return d.fail(ctx, row, "attachment_changed", err)
		case errors.Is(err, attach.ErrInlineInvalid):
			return d.fail(ctx, row, "inline_invalid", err)
		case errors.Is(err, attach.ErrPolicyBlocked):
			return d.fail(ctx, row, "policy_blocked", err)
		default:
			return d.fail(ctx, row, "render_failed", err)
		}
	}
	if err := mailcompose.VerifyMIMEFor(raw, row.Target, mid, row.ID); err != nil {
		return d.fail(ctx, row, "render_failed", err)
	}
	if err := mailcompose.VerifyMIMEForPayload(raw, row.Target, row.Payload, mid, row.ID); err != nil {
		if errors.Is(err, attach.ErrInlineInvalid) {
			return d.fail(ctx, row, "inline_invalid", err)
		}
		return d.fail(ctx, row, "render_failed", err)
	}
	var t mailcompose.Target
	if err := jsonUnmarshal(row.Target, &t); err != nil || t.From == "" || len(t.Recipients()) == 0 {
		cause := err
		if cause == nil {
			cause = errors.New("missing from or recipients")
		}
		return d.fail(ctx, row, "render_failed", cause)
	}
	if stored, err := d.DB.StoreRawMIME(ctx, row.ID, raw); err != nil || !stored {
		// Nothing was sent. A failure to store the write-ahead bytes is a failure
		// to prepare, not a provider outcome.
		cause := err
		if cause == nil {
			cause = errors.New("raw mime not stored")
		}
		return d.fail(ctx, row, "render_failed", cause)
	}
	d.fault(PointAfterStore)

	// 6. The bytes handed to SMTP are the bytes just verified, verified again,
	// and the kill switch is read once more.
	if err := mailcompose.VerifyMIMEFor(raw, row.Target, mid, row.ID); err != nil {
		return d.fail(ctx, row, "render_failed", err)
	}
	if err := mailcompose.VerifyMIMEForPayload(raw, row.Target, row.Payload, mid, row.ID); err != nil {
		return d.fail(ctx, row, "render_failed", err)
	}
	on, err := d.DB.ControlEnabled(ctx, Channel)
	if err != nil || !on {
		cause := err
		if cause == nil {
			cause = errors.New("channel off")
		}
		return d.fail(ctx, row, "channel_disabled", cause)
	}
	// Fresh row-locked re-read of the claimed row immediately before any SMTP byte (BUI-29; lock released when the check returns).
	state, err := d.DB.OutboxDispatchCheck(ctx, row.ID)
	if err != nil {
		res, _ := d.fail(ctx, row, "provider_error", err)
		return res, fmt.Errorf("dispatch check: %w", err)
	}
	if state != "sending" {
		if state == "" {
			state = "empty"
		}
		code := "dispatch_recheck_" + state
		slog.Warn("mail send aborted", "code", code)
		return Result{Code: code, ID: row.ID}, nil
	}
	d.fault(PointBeforeSend)

	// 7. The provider call. Exactly one attempt.
	cfg := d.SMTP
	prev := cfg.Fault
	cfg.Fault = func(p string) {
		if prev != nil {
			prev(p)
		}
		d.fault(p)
	}
	err = smtpsend.Send(ctx, cfg, smtpsend.Creds{Username: user, Password: pass}, t.From, t.Recipients(), raw)
	if err != nil {
		return d.outcome(ctx, row, user, pass, err)
	}
	d.Breaker.SMTPAccepted()
	d.fault(PointAfterSMTP)
	fc, cancel := finishCtx(ctx)
	defer cancel()
	if err := d.DB.MarkSent(fc, row.ID, ""); err != nil {
		return Result{ID: row.ID}, fmt.Errorf("mark sent: %w", err)
	}
	d.fault(PointAfterMark)
	res := Result{Code: CodeSent, ID: row.ID}
	// 8. The Sent copy. The row is already sent and stays sent whatever happens
	// here: one attempt, never an error, a trip or a breaker count.
	if d.SentCopy != nil {
		if d.AppendSent {
			res.SentCopy = d.sentCopy(ctx, mid, raw, user, pass)
		}
	} else {
		d.fileSentCopy(ctx, mid, raw)
	}
	return res, nil
}

// sentCopy files the exact submitted bytes in the Sent folder with the SMTP
// login (Round 104). It runs on a context that survives a cancelled parent for
// a bounded time, makes one attempt, and logs only the result and an error
// class: never the user, password, Message-ID, address, subject or body.
func (d *Dispatcher) sentCopy(ctx context.Context, mid string, raw []byte, user, pass string) (result string) {
	wait := d.SentCopyTimeout
	if wait <= 0 {
		wait = DefaultSentCopyTimeout
	}
	cc, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("sent copy", "result", string(SentCopyFailed), "class", SentCopyClassAppend)
			result = string(SentCopyFailed)
		}
	}()
	r, err := d.SentCopy.AppendCopy(cc, user, pass, mid, raw, d.now())
	if err != nil || (r != SentCopyAppended && r != SentCopyAlreadyPresent) {
		class := SentCopyClassAppend
		if err != nil {
			class = SentCopyClass(err)
		}
		slog.Warn("sent copy", "result", string(SentCopyFailed), "class", class)
		return string(SentCopyFailed)
	}
	slog.Info("sent copy", "result", string(r))
	return string(r)
}

// outcome maps an SMTP error to a state. Definite refusals are failed; anything
// that may have reached the server after DATA began is unknown and never retried.
func (d *Dispatcher) outcome(ctx context.Context, row store.OutboxClaimRow, user, pass string, err error) (Result, error) {
	var se *smtpsend.Error
	if !errors.As(err, &se) {
		se = &smtpsend.Error{Kind: smtpsend.KindConn, Phase: "data", Definite: false, Err: err}
	}
	fc, cancel := finishCtx(ctx)
	defer cancel()
	if !se.Definite {
		code := "connection_lost"
		if se.Kind == smtpsend.KindTimeout {
			code = "smtp_timeout"
		}
		if merr := d.DB.MarkUnknown(fc, row.ID, code); merr != nil {
			return Result{ID: row.ID}, fmt.Errorf("mark unknown: %w", merr)
		}
		slog.Warn("mail send outcome unknown", "code", code, "phase", se.Phase)
		return Result{Code: CodeUnknown, ID: row.ID}, nil
	}
	code := se.Kind
	switch se.Kind {
	case smtpsend.KindAuth:
		// A rejected login counts on the shared breaker and trips the channel.
		d.Breaker.SMTPRejected(user, pass)
		_, _ = d.DB.ControlTrip(fc, Channel, store.TripAuthFailed)
	case smtpsend.KindTLS:
		_, _ = d.DB.ControlTrip(fc, Channel, store.TripTLSFailure)
	case smtpsend.KindConn, smtpsend.KindTimeout:
		code = smtpsend.KindRefused // definite, but not a code of the failed kind
	}
	if merr := d.DB.MarkFailed(fc, row.ID, code); merr != nil {
		return Result{ID: row.ID}, fmt.Errorf("mark failed: %w", merr)
	}
	if s := scrubFailCause(err); s != "" {
		slog.Warn("mail send failed", "code", code, "phase", se.Phase, "cause", s)
	} else {
		slog.Warn("mail send failed", "code", code, "phase", se.Phase)
	}
	return Result{Code: CodeFailed, ID: row.ID}, nil
}

// fileSentCopy waits up to SentWait for the server's own copy of the message and
// APPENDs ours only if none appeared (ICLOUD_APPEND_SENT). It never changes the
// outbox row: the send already happened, and the reconciler retries. It is the
// path only while SentCopy is nil; the worker sets SentCopy (Round 104), because
// this path logs in through the puller's imap.Source (icloud-username /
// icloud-app-password, the shared breaker) and returns without any APPEND when
// that login or the Has check fails, which left the owner's Sent folder empty.
func (d *Dispatcher) fileSentCopy(ctx context.Context, mid string, raw []byte) {
	if d.Mail == nil {
		return
	}
	wait, step := d.SentWait, d.SentPoll
	if wait <= 0 {
		wait = 10 * time.Second
	}
	if step <= 0 {
		step = time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		has, err := d.Mail.Has(ctx, mid)
		if err != nil {
			slog.Warn("sent folder check failed")
			return
		}
		if has {
			return // the server filed it: no APPEND, no second copy
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(step):
		}
	}
	if !d.AppendSent {
		return
	}
	if err := d.Mail.Append(ctx, raw, d.now()); err != nil {
		slog.Warn("sent folder append failed")
	}
}

// Reconcile is the crash-recovery pass. It expires stale drafts, turns rows
// whose lease ran out into unknown (never retried), and for each email row that
// is unknown or sent with no landed copy yet asks the Sent folder by
// Message-ID: a copy found on an unknown row resolves it to sent; none found
// leaves it unknown (never resend, never fabricate a Sent copy for a message
// that may not have been delivered). A sent row whose copy is still missing
// after AppendAfter gets the stored bytes APPENDed once more.
func (d *Dispatcher) Reconcile(ctx context.Context) (resolved, appended int, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := d.DB.ExpireDue(ctx); err != nil {
		return 0, 0, fmt.Errorf("expire: %w", err)
	}
	if _, err := d.DB.ReapStale(ctx); err != nil {
		return 0, 0, fmt.Errorf("reap: %w", err)
	}
	if d.Mail == nil {
		return 0, 0, nil
	}
	rows, err := d.DB.EmailReconcileList(ctx, 20)
	if err != nil {
		return 0, 0, fmt.Errorf("reconcile list: %w", err)
	}
	after := d.AppendAfter
	if after <= 0 {
		after = 2 * time.Minute
	}
	for _, r := range rows {
		has, err := d.Mail.Has(ctx, r.ProviderID)
		if err != nil {
			return resolved, appended, fmt.Errorf("sent folder: %w", err)
		}
		switch {
		case has && r.State == "unknown":
			if err := d.DB.ResolveUnknownSent(ctx, r.ID, "sent_folder", "dispatcher"); err != nil {
				return resolved, appended, fmt.Errorf("resolve: %w", err)
			}
			resolved++
		case !has && r.State == "sent" && d.AppendSent && len(r.RawMIME) > 0 && r.SentAt != nil && d.now().Sub(*r.SentAt) >= after:
			if err := d.Mail.Append(ctx, r.RawMIME, *r.SentAt); err != nil {
				slog.Warn("sent folder append failed")
				continue
			}
			appended++
		}
	}
	return resolved, appended, nil
}
