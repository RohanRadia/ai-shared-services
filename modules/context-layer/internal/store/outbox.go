package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Outbox and send audit (MS-01). Every call here is a SECURITY DEFINER
// function in schema outbox (migration 025): the connecting role holds no
// table privilege. Nothing in this file sends anything. The channel kill
// switch defaults to disabled; the only enable path is ControlEnable, which
// context_owner alone may execute and which no MCP tool wraps.

// Outbox refusal codes. The SQL raises (or returns) these exact strings.
const (
	OutboxRateLimited         = "rate_limited"
	OutboxPolicyBlocked       = "policy_blocked"
	OutboxIdempotencyConflict = "idempotency_conflict"
	OutboxIllegalTransition   = "illegal_transition"
	OutboxChainVerifyFailure  = "chain_verify_failure"
	OutboxNotPermitted        = "not_permitted"
	OutboxAnchorMissing       = "anchor_missing"
)

// OutboxError carries a refusal code from an outbox function. RetryAfter is
// set for rate_limited. It never carries draft content.
type OutboxError struct {
	Code       string
	Cap        string
	RetryAfter time.Duration
}

func (e *OutboxError) Error() string { return "outbox: " + e.Code }

var outboxCode = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)
var retryDetail = regexp.MustCompile(`cap=([a-z_]+) retry_after_seconds=(\d+)`)

// mapOutboxErr turns a raised refusal into *OutboxError. Other errors pass
// through unchanged.
func mapOutboxErr(err error) error {
	var pe *pgconn.PgError
	if err == nil || !errors.As(err, &pe) || pe.Code != "P0001" || !outboxCode.MatchString(pe.Message) {
		return err
	}
	oe := &OutboxError{Code: pe.Message}
	if m := retryDetail.FindStringSubmatch(pe.Detail); m != nil {
		oe.Cap = m[1]
		if n, convErr := strconv.Atoi(m[2]); convErr == nil {
			oe.RetryAfter = time.Duration(n) * time.Second
		}
	}
	return oe
}

// OutboxDraft is the result of creating (or replaying) a draft.
type OutboxDraft struct {
	ID            string
	Replay        bool
	State         string
	ContentSHA256 string
	ExpiresAt     time.Time
}

// CreateDraft calls outbox_create_draft. The caps (global pending 5, per
// client 20 an hour) are enforced in SQL and surface as an *OutboxError with
// Code "rate_limited".
func (s *Store) CreateDraft(ctx context.Context, client, idempotencyKey, channel, kind, riskClass string, target, payload json.RawMessage, refDocumentID *string) (OutboxDraft, error) {
	var d OutboxDraft
	err := s.Pool.QueryRow(ctx, `SELECT id::text, replay, state, content_sha256, expires_at
		FROM outbox.outbox_create_draft($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8::uuid)`,
		client, idempotencyKey, channel, kind, riskClass, string(target), string(payload), refDocumentID,
	).Scan(&d.ID, &d.Replay, &d.State, &d.ContentSHA256, &d.ExpiresAt)
	if err != nil {
		return OutboxDraft{}, fmt.Errorf("create draft: %w", mapOutboxErr(err))
	}
	return d, nil
}

// ApprovalResult is the outcome of an approve or cancel call. A refusal is a
// returned code (and an audit row), not an error.
type ApprovalResult struct {
	OK              bool
	Code            string
	State           string
	ApprovedExpires *time.Time
}

func (s *Store) approval(ctx context.Context, q string, args ...any) (ApprovalResult, error) {
	var r ApprovalResult
	var state *string
	if err := s.Pool.QueryRow(ctx, q, args...).Scan(&r.OK, &r.Code, &state, &r.ApprovedExpires); err != nil {
		return ApprovalResult{}, mapOutboxErr(err)
	}
	if state != nil {
		r.State = *state
	}
	return r, nil
}

// ApproveToken is the MCP path (context_mcp only): owner-approver token,
// class A only.
func (s *Store) ApproveToken(ctx context.Context, draftID, contentSHA256, actor string) (ApprovalResult, error) {
	r, err := s.approval(ctx, `SELECT ok, code, state, approved_expires_at FROM outbox.outbox_approve_token($1::uuid, $2, $3)`, draftID, contentSHA256, actor)
	if err != nil {
		return r, fmt.Errorf("approve token: %w", err)
	}
	return r, nil
}

// OwnerWordsEvidence is the owner-approval evidence recorded for
// approve_with_owner_words (BUI-28 r6, SA-RPT-122, migration 060).
type OwnerWordsEvidence struct {
	AshPosition int64  `json:"ash_position"`
	Timestamp   string `json:"timestamp"`
	ExactWords  string `json:"exact_words"`
}

// OwnerWordsResult is the outcome of ApproveOwnerWords.
type OwnerWordsResult struct {
	OK              bool
	Code            string
	State           string
	ApprovedExpires *time.Time
	HoldUntil       *time.Time
	// Since migration 061 (BUI-28 r11, SA-RPT-127 D4/D5): the draft's class and
	// channel (set once the draft is found), and on success its stored warnings
	// and target. WarningsRecorded is false for a draft whose warnings were never
	// recorded (created before 061): report "unrecorded", never guess.
	RiskClass        string
	Channel          string
	Warnings         []string
	WarningsRecorded bool
	Target           json.RawMessage
}

// ApproveOwnerWords calls outbox.outbox_approve_owner_words (context_mcp only,
// actor primary-bot-drafter only). wordsAt is the RFC3339 timestamp of when the owner
// actually spoke the approval words (migration 064). A refusal is a returned
// code, not an error.
func (s *Store) ApproveOwnerWords(ctx context.Context, draftID, contentSHA256, actor string, verifiedBy OwnerWordsEvidence, wordsAt string) (OwnerWordsResult, error) {
	raw, err := json.Marshal(verifiedBy)
	if err != nil {
		return OwnerWordsResult{}, fmt.Errorf("approve owner words: %w", err)
	}
	var r OwnerWordsResult
	var state, class, channel, warnings *string
	var target []byte
	err = s.Pool.QueryRow(ctx, `SELECT ok, code, state, approved_expires_at, hold_until, risk_class, channel, warnings, target
		FROM outbox.outbox_approve_owner_words($1::uuid, $2, $3, $4::jsonb, $5)`,
		draftID, contentSHA256, actor, string(raw), wordsAt,
	).Scan(&r.OK, &r.Code, &state, &r.ApprovedExpires, &r.HoldUntil, &class, &channel, &warnings, &target)
	if err != nil {
		return OwnerWordsResult{}, fmt.Errorf("approve owner words: %w", mapOutboxErr(err))
	}
	r.State, r.RiskClass, r.Channel = deref(state), deref(class), deref(channel)
	if warnings != nil {
		r.WarningsRecorded = true
		r.Warnings = []string{}
		if *warnings != "" {
			r.Warnings = strings.Split(*warnings, ":")
		}
	}
	if len(target) > 0 {
		r.Target = json.RawMessage(target)
	}
	return r, nil
}

// OwnerWordsBatchItem is one draft entry in a batch approve_with_owner_words call.
type OwnerWordsBatchItem struct {
	DraftID       string
	ContentSHA256 string
}

// OwnerWordsBatchRow is one result row from ApproveOwnerWordsBatch.
type OwnerWordsBatchRow struct {
	OK               bool
	Code             string
	FailIndex        int // 1-based failing draft index on refusal; 0 otherwise
	DraftID          string
	State            string
	ApprovedExpires  *time.Time
	HoldUntil        *time.Time
	RiskClass        string
	Channel          string
	Warnings         []string
	WarningsRecorded bool
	Target           json.RawMessage
}

// ApproveOwnerWordsBatch calls outbox.outbox_approve_owner_words_batch
// (context_mcp only, actor primary-bot-drafter only, 1..3 drafts, all-or-nothing;
// migration 068). On success (code "ok" or "replay") it returns one row per
// draft in declared order; on failure it returns one row with OK=false and
// optional 1-based FailIndex.
func (s *Store) ApproveOwnerWordsBatch(ctx context.Context, items []OwnerWordsBatchItem, actor string, verifiedBy OwnerWordsEvidence, wordsAt string) ([]OwnerWordsBatchRow, error) {
	raw, err := json.Marshal(verifiedBy)
	if err != nil {
		return nil, fmt.Errorf("approve owner words batch: %w", err)
	}
	ids := make([]string, len(items))
	hashes := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.DraftID
		hashes[i] = it.ContentSHA256
	}
	rows, err := s.Pool.Query(ctx, `SELECT ok, code, fail_index, draft_id::text, state, approved_expires_at, hold_until, risk_class, channel, warnings, target
		FROM outbox.outbox_approve_owner_words_batch($1::uuid[], $2::text[], $3, $4::jsonb, $5)`,
		ids, hashes, actor, string(raw), wordsAt,
	)
	if err != nil {
		return nil, fmt.Errorf("approve owner words batch: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []OwnerWordsBatchRow
	for rows.Next() {
		var r OwnerWordsBatchRow
		var failIdx *int
		var draftID, state, class, channel, warnings *string
		var target []byte
		if err := rows.Scan(&r.OK, &r.Code, &failIdx, &draftID, &state, &r.ApprovedExpires, &r.HoldUntil, &class, &channel, &warnings, &target); err != nil {
			return nil, fmt.Errorf("approve owner words batch: %w", err)
		}
		if failIdx != nil {
			r.FailIndex = *failIdx
		}
		r.DraftID, r.State, r.RiskClass, r.Channel = deref(draftID), deref(state), deref(class), deref(channel)
		if warnings != nil {
			r.WarningsRecorded = true
			r.Warnings = []string{}
			if *warnings != "" {
				r.Warnings = strings.Split(*warnings, ":")
			}
		}
		if len(target) > 0 {
			r.Target = json.RawMessage(target)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("approve owner words batch: %w", mapOutboxErr(err))
	}
	return out, nil
}

// SelfChatEvidence is the mandatory evidence set for a self-chat YES or NO
// (C-10, SA-RPT-27 R51-F1). Every field is required: the SQL refuses a NULL, a
// zero value that fails its check, or a mismatch (evidence_required,
// not_from_me, not_self_chat, device_not_owner, decision_invalid, hash_mismatch,
// hash_prefix_mismatch, preview_not_found, evidence_stale, evidence_reused).
// It holds ids, flags and a device number only: no message text, no JID.
//
// TODO(MS-05): the dispatcher fills this from the landed self-chat message and
// the whatsmeow message info. The database validates the shape and binds it to
// the draft and hash; it cannot see the phone, so MS-05's daily job must also
// cross-check EvidenceRawItemID against the landed raw item.
type SelfChatEvidence struct {
	Decision          string // exactly "YES" (approve) or "NO" (reject)
	HashPrefix        string // first 4 hex characters of content_sha256
	FromMe            bool
	InSelfChat        bool
	SenderDevice      int
	BridgeDevice      int
	QuotedPreviewID   string // provider id of the approval_preview bound to this draft
	EvidenceRawItemID string // landed self-chat message, one-time
	MessageAt         time.Time
}

func (e SelfChatEvidence) args(draftID, sha string) []any {
	var raw, preview any
	if e.EvidenceRawItemID != "" {
		raw = e.EvidenceRawItemID
	}
	if e.QuotedPreviewID != "" {
		preview = e.QuotedPreviewID
	}
	var at, dec, prefix any
	if !e.MessageAt.IsZero() {
		at = e.MessageAt
	}
	if e.Decision != "" {
		dec = e.Decision
	}
	if e.HashPrefix != "" {
		prefix = e.HashPrefix
	}
	return []any{draftID, sha, dec, prefix, e.FromMe, e.InSelfChat, e.SenderDevice, e.BridgeDevice, preview, raw, at}
}

const selfChatArgs = `($1::uuid, $2, $3, $4, $5, $6, $7::integer, $8::integer, $9, $10::uuid, $11::timestamptz)`

// ApproveSelfChat is the worker path (context_dispatcher only). It audits as
// the dispatcher (via=selfchat), never as an owner. A refusal is a returned code.
func (s *Store) ApproveSelfChat(ctx context.Context, draftID, contentSHA256 string, ev SelfChatEvidence) (ApprovalResult, error) {
	r, err := s.approval(ctx, `SELECT ok, code, state, approved_expires_at FROM outbox.outbox_approve_selfchat`+selfChatArgs, ev.args(draftID, contentSHA256)...)
	if err != nil {
		return r, fmt.Errorf("approve selfchat: %w", err)
	}
	return r, nil
}

// RejectSelfChat is the self-chat NO (context_dispatcher only), same evidence.
func (s *Store) RejectSelfChat(ctx context.Context, draftID, contentSHA256 string, ev SelfChatEvidence) (ApprovalResult, error) {
	var r ApprovalResult
	var state *string
	if err := s.Pool.QueryRow(ctx, `SELECT ok, code, state FROM outbox.outbox_reject_selfchat`+selfChatArgs, ev.args(draftID, contentSHA256)...).Scan(&r.OK, &r.Code, &state); err != nil {
		return ApprovalResult{}, fmt.Errorf("reject selfchat: %w", mapOutboxErr(err))
	}
	if state != nil {
		r.State = *state
	}
	return r, nil
}

// CancelDraft cancels a draft or an approved-but-unclaimed row (creator or owner).
func (s *Store) CancelDraft(ctx context.Context, draftID, actor string) (ApprovalResult, error) {
	var r ApprovalResult
	var state *string
	if err := s.Pool.QueryRow(ctx, `SELECT ok, code, state FROM outbox.outbox_cancel($1::uuid, $2)`, draftID, actor).Scan(&r.OK, &r.Code, &state); err != nil {
		return r, fmt.Errorf("cancel draft: %w", mapOutboxErr(err))
	}
	if state != nil {
		r.State = *state
	}
	return r, nil
}

// OutboxClaimRow is the row a dispatcher gets from OutboxClaim. Code is "ok" when a row
// was claimed; otherwise none, channel_disabled, rate_limited (RetryAfter set),
// kind_not_enabled, hash_mismatch, class_a_gate_closed or class_a_not_eligible.
type OutboxClaimRow struct {
	Code          string
	RetryAfter    time.Duration
	ID            string
	Kind          string
	RiskClass     string
	Target        json.RawMessage
	Payload       json.RawMessage
	RefDocumentID *string
	RawMIME       []byte
	ContentSHA256 string
	ProviderID    string
	// ApprovedBy and AuthMethod (migration 062) say how the row was approved:
	// items.approved_by and, for the card/passkey/owner-words paths, the
	// approval's auth_method. Empty when not recorded.
	ApprovedBy string
	AuthMethod string
}

// OwnerWords reports whether the claimed row was approved through
// approve_with_owner_words (BUI-28 r11b): both the item and its approval say
// owner_words. Only such a row may go to the owner's own WhatsApp chat.
func (c OutboxClaimRow) OwnerWords() bool {
	return c.ApprovedBy == "owner_words" && c.AuthMethod == "owner_words"
}

// ClassAEligibility answers the exact-handle eligibility question for a class A
// recipient (*Store implements it as ClassAEligibleIdentity). The dispatcher
// supplies one backed by a role that can read the corpus; the dispatcher's own
// role cannot.
type ClassAEligibility interface {
	ClassAEligibleIdentity(ctx context.Context, kind, value string) (bool, string)
}

// ClassAEligibility is set by the dispatcher (SetClassAEligibility). Without it a
// claimed class A email row is refused, never sent.
func (s *Store) SetClassAEligibility(e ClassAEligibility) { s.classAElig = e }

// OutboxClaim calls outbox_claim (context_dispatcher). providerID is the write-ahead
// WhatsApp message id or SMTP Message-ID, stored with state = sending in the
// same transaction.
//
// AC13 (Architect 53-r1 / Security Reviewer 53-r1 R53-F1, claim-time half): outbox_claim
// repeats the class A gate (a closed gate cancels the approved row and returns
// class_a_gate_closed). For a class A email row this wrapper then re-asks the
// exact-handle eligibility of every To and Cc recipient now; if any is not
// eligible (a card removed or tombstoned, no outbound history), or no checker is
// set, the row is failed with class_a_not_eligible before any provider call and
// the returned Code is class_a_not_eligible with no row data. Approval is not a
// lasting right to send.
func (s *Store) OutboxClaim(ctx context.Context, channel, providerID string, lease time.Duration) (OutboxClaimRow, error) {
	c, err := s.outboxClaimRaw(ctx, channel, providerID, lease)
	if err != nil || c.Code != "ok" || (c.RiskClass != "A" && c.RiskClass != "F") {
		return c, err
	}
	var eligible bool
	switch channel {
	case "email":
		eligible = s.classAStillEligible(ctx, c.Target)
	case "whatsapp":
		eligible = s.classAStillEligibleWhatsApp(ctx, c.Kind, c.Target)
	}
	if eligible {
		return c, nil
	}
	if _, err := s.Pool.Exec(ctx, `SELECT outbox.outbox_claim_refuse_class_a($1::uuid)`, c.ID); err != nil {
		return OutboxClaimRow{}, fmt.Errorf("claim refuse: %w", mapOutboxErr(err))
	}
	return OutboxClaimRow{Code: "class_a_not_eligible"}, nil
}

// ClassAStillEligibleDraft is the YES-time half of AC13 (Architect 61-r1 S1): for a
// class A draft about to be approved in the self-chat it asks the same
// exact-handle question the claim does (every To and Cc address for email, the
// exact chat JID or LID for WhatsApp), with the same checker. No checker, an
// unknown channel or an unreadable target is "not eligible". The class A gate is
// checked in SQL by the approve function itself.
func (s *Store) ClassAStillEligibleDraft(ctx context.Context, channel, kind string, target json.RawMessage) bool {
	switch channel {
	case "email":
		return s.classAStillEligible(ctx, target)
	case "whatsapp":
		return s.classAStillEligibleWhatsApp(ctx, kind, target)
	}
	return false
}

// classAStillEligibleWhatsApp is the MS-04 half of AC13 for WhatsApp: a class A
// message or reply is to one 1:1 chat, and the exact handle of that chat (its
// JID or LID, never a person, a number or a merge) must still be owner-confirmed
// or have outbound history now. The handle is the chat JID itself, its kind
// taken from the server part (@s.whatsapp.net or @lid); a draft that also names
// a handle_kind and handle must name exactly that, or it is refused. No checker,
// a group, any other server or a reaction is a refusal.
func (s *Store) classAStillEligibleWhatsApp(ctx context.Context, kind string, target json.RawMessage) bool {
	if s.classAElig == nil || kind == "reaction" {
		return false
	}
	var t struct {
		ChatJID    string `json:"chat_jid"`
		HandleKind string `json:"handle_kind"`
		Handle     string `json:"handle"`
		IsGroup    bool   `json:"is_group"`
	}
	if err := json.Unmarshal(target, &t); err != nil || t.IsGroup || t.ChatJID == "" {
		return false
	}
	var hk string
	switch {
	case strings.HasSuffix(t.ChatJID, "@s.whatsapp.net"):
		hk = "whatsapp_jid"
	case strings.HasSuffix(t.ChatJID, "@lid"):
		hk = "whatsapp_lid"
	default:
		return false
	}
	if (t.Handle != "" && t.Handle != t.ChatJID) || (t.HandleKind != "" && t.HandleKind != hk) {
		return false
	}
	ok, _ := s.classAElig.ClassAEligibleIdentity(ctx, hk, t.ChatJID)
	return ok
}

// classAStillEligible: every To and Cc address, lower-cased exactly as the policy
// does, must be eligible now. No checker, no recipient, a bad target or more than
// three recipients is a refusal.
func (s *Store) classAStillEligible(ctx context.Context, target json.RawMessage) bool {
	if s.classAElig == nil {
		return false
	}
	var t struct {
		To []string `json:"to"`
		Cc []string `json:"cc"`
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return false
	}
	seen := map[string]bool{}
	for _, a := range append(append([]string{}, t.To...), t.Cc...) {
		seen[strings.ToLower(strings.TrimSpace(a))] = true
	}
	if len(seen) == 0 || len(seen) > 3 {
		return false
	}
	for a := range seen {
		if ok, _ := s.classAElig.ClassAEligibleIdentity(ctx, "email", a); !ok {
			return false
		}
	}
	return true
}

func (s *Store) outboxClaimRaw(ctx context.Context, channel, providerID string, lease time.Duration) (OutboxClaimRow, error) {
	var c OutboxClaimRow
	var retry int
	var id, kind, class, sha, pid, ref, by, method *string
	var target, payload []byte
	err := s.Pool.QueryRow(ctx, `SELECT code, retry_after_seconds, id::text, kind, risk_class, target, payload,
		ref_document_id::text, raw_mime, content_sha256, provider_id, approved_by, auth_method
		FROM outbox.outbox_claim($1, $2, $3)`,
		channel, providerID, int(lease/time.Second)).Scan(&c.Code, &retry, &id, &kind, &class, &target, &payload, &ref, &c.RawMIME, &sha, &pid, &by, &method)
	if err != nil {
		return OutboxClaimRow{}, fmt.Errorf("claim: %w", mapOutboxErr(err))
	}
	c.RetryAfter = time.Duration(retry) * time.Second
	c.Target, c.Payload, c.RefDocumentID = target, payload, ref
	if id != nil {
		c.ID, c.Kind, c.RiskClass, c.ContentSHA256, c.ProviderID = *id, *kind, *class, *sha, *pid
	}
	if by != nil {
		c.ApprovedBy = *by
	}
	if method != nil {
		c.AuthMethod = *method
	}
	return c, nil
}

// OutboxDispatchCheck performs a fresh row-locked re-read of the claimed outbox
// row immediately before a provider call (BUI-29, migration 065,
// context_dispatcher only; the row lock is released when the check statement
// ends, not held through the provider call). It returns the row's current state
// ("sending" means go ahead) or "not_found".
func (s *Store) OutboxDispatchCheck(ctx context.Context, draftID string) (string, error) {
	var state string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_dispatch_check($1::uuid)`, draftID).Scan(&state); err != nil {
		return "", fmt.Errorf("dispatch check: %w", mapOutboxErr(err))
	}
	return state, nil
}

// MarkSent, MarkUnknown and MarkFailed record the provider outcome. All three
// write their audit row in the same transaction; MarkSent is idempotent.
func (s *Store) MarkSent(ctx context.Context, id, providerChatJID string) error {
	var jid *string
	if providerChatJID != "" {
		jid = &providerChatJID
	}
	var state string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_mark_sent($1::uuid, $2)`, id, jid).Scan(&state); err != nil {
		return fmt.Errorf("mark sent: %w", mapOutboxErr(err))
	}
	return nil
}

func (s *Store) MarkUnknown(ctx context.Context, id, code string) error {
	var state string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_mark_unknown($1::uuid, $2)`, id, code).Scan(&state); err != nil {
		return fmt.Errorf("mark unknown: %w", mapOutboxErr(err))
	}
	return nil
}

func (s *Store) MarkFailed(ctx context.Context, id, code string) error {
	var state string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_mark_failed($1::uuid, $2)`, id, code).Scan(&state); err != nil {
		return fmt.Errorf("mark failed: %w", mapOutboxErr(err))
	}
	return nil
}

// SendCaps is the cap decision for the next send on a channel.
type SendCaps struct {
	Allowed    bool
	Cap        string
	RetryAfter time.Duration
}

// SendCapsCheck evaluates the email (20/day, 5/hour) and WhatsApp (30/day,
// 6/hour, 3 per 10 minutes, reactions 60/day) caps in SQL.
func (s *Store) SendCapsCheck(ctx context.Context, channel, kind string) (SendCaps, error) {
	var c SendCaps
	var secs int
	if err := s.Pool.QueryRow(ctx, `SELECT allowed, cap, retry_after_seconds FROM outbox.outbox_send_caps_check($1, $2)`, channel, kind).Scan(&c.Allowed, &c.Cap, &secs); err != nil {
		return SendCaps{}, fmt.Errorf("send caps: %w", mapOutboxErr(err))
	}
	c.RetryAfter = time.Duration(secs) * time.Second
	return c, nil
}

// ControlState is one channel's kill-switch row.
type ControlState struct {
	Channel           string
	Enabled           bool
	Reason            string
	ChangedBy         string
	ChangedAt         time.Time
	ConsecutiveErrors int
	TrippedCode       string
}

func (s *Store) ControlGet(ctx context.Context, channel string) (ControlState, error) {
	var c ControlState
	var reason, by, tripped *string
	err := s.Pool.QueryRow(ctx, `SELECT channel, enabled, reason, changed_by, changed_at, consecutive_errors, tripped_code
		FROM outbox.outbox_control_get($1)`, channel).Scan(&c.Channel, &c.Enabled, &reason, &by, &c.ChangedAt, &c.ConsecutiveErrors, &tripped)
	if errors.Is(err, pgx.ErrNoRows) {
		return ControlState{}, fmt.Errorf("control get: %w", &OutboxError{Code: "invalid_channel"})
	}
	if err != nil {
		return ControlState{}, fmt.Errorf("control get: %w", mapOutboxErr(err))
	}
	if reason != nil {
		c.Reason = *reason
	}
	if by != nil {
		c.ChangedBy = *by
	}
	if tripped != nil {
		c.TrippedCode = *tripped
	}
	return c, nil
}

// ControlEnabled is the re-check made immediately before a provider call.
func (s *Store) ControlEnabled(ctx context.Context, channel string) (bool, error) {
	var on bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_control_enabled($1)`, channel).Scan(&on); err != nil {
		return false, fmt.Errorf("control enabled: %w", mapOutboxErr(err))
	}
	return on, nil
}

// ControlEnable is the only enable path (context_owner). Refuses while the
// audit chain does not verify. reason is a short code, never free text.
func (s *Store) ControlEnable(ctx context.Context, channel, actor, reason string) (bool, error) {
	var changed bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_control_enable($1, $2, $3)`, channel, actor, reason).Scan(&changed); err != nil {
		return false, fmt.Errorf("control enable: %w", mapOutboxErr(err))
	}
	return changed, nil
}

// ControlDisable switches a channel off. Always safe; allowed to the owner and
// to the audit class.
func (s *Store) ControlDisable(ctx context.Context, channel, actor, reason string) (bool, error) {
	var changed bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_control_disable($1, $2, $3)`, channel, actor, reason).Scan(&changed); err != nil {
		return false, fmt.Errorf("control disable: %w", mapOutboxErr(err))
	}
	return changed, nil
}

// Trip codes (C-09). WhatsApp-specific events are wired in MS-04, SMTP in MS-03.
const (
	TripTemporaryBan      = "temporary_ban"
	TripLoggedOut         = "logged_out"
	TripConsecutiveErrors = "consecutive_errors"
	TripAuthFailed        = "auth_failed"
	TripTLSFailure        = "tls_failure"
	TripChainVerifyFail   = "chain_verify_failure"
	// WhatsApp connection signals (MS-04, v2.1 section 3.4).
	TripClientOutdated = "client_outdated"
	TripStreamReplaced = "stream_replaced"
	TripBadUserAgent   = "bad_user_agent"
)

// ControlTrip disables a channel because of a trip code and persists the flag.
func (s *Store) ControlTrip(ctx context.Context, channel, code string) (bool, error) {
	var changed bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_control_trip($1, $2)`, channel, code).Scan(&changed); err != nil {
		return false, fmt.Errorf("control trip: %w", mapOutboxErr(err))
	}
	return changed, nil
}

// ExpireDue and ReapStale are the dispatcher's housekeeping transitions.
func (s *Store) ExpireDue(ctx context.Context) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_expire_due()`).Scan(&n); err != nil {
		return 0, fmt.Errorf("expire due: %w", mapOutboxErr(err))
	}
	return n, nil
}

func (s *Store) ReapStale(ctx context.Context) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_reap_stale()`).Scan(&n); err != nil {
		return 0, fmt.Errorf("reap stale: %w", mapOutboxErr(err))
	}
	return n, nil
}

// OutboxLookup finds the outbox row a provider id belongs to (own-send join).
func (s *Store) OutboxLookup(ctx context.Context, providerID string) (id, state, chatJID string, found bool, err error) {
	var jid *string
	e := s.Pool.QueryRow(ctx, `SELECT id::text, state, provider_chat_jid FROM outbox.outbox_provider_lookup($1)`, providerID).Scan(&id, &state, &jid)
	if errors.Is(e, pgx.ErrNoRows) {
		return "", "", "", false, nil
	}
	if e != nil {
		return "", "", "", false, fmt.Errorf("outbox lookup: %w", mapOutboxErr(e))
	}
	if jid != nil {
		chatJID = *jid
	}
	return id, state, chatJID, true, nil
}

// OutboxRef is what the own-send join needs about an outbox row found by its
// provider id: the row, its state, the chat to land the echo under (the chat the
// dispatcher addressed, canonical against phone and LID forms) and its kind.
type OutboxRef struct {
	ID      string
	State   string
	ChatJID string
	Kind    string
}

// OutboxLookupRef is OutboxLookup with the chat and kind.
func (s *Store) OutboxLookupRef(ctx context.Context, providerID string) (OutboxRef, bool, error) {
	var r OutboxRef
	var jid, kind *string
	e := s.Pool.QueryRow(ctx, `SELECT id::text, state, provider_chat_jid, kind FROM outbox.outbox_provider_lookup($1)`, providerID).Scan(&r.ID, &r.State, &jid, &kind)
	if errors.Is(e, pgx.ErrNoRows) {
		return OutboxRef{}, false, nil
	}
	if e != nil {
		return OutboxRef{}, false, fmt.Errorf("outbox lookup: %w", mapOutboxErr(e))
	}
	r.ChatJID, r.Kind = deref(jid), deref(kind)
	return r, true, nil
}

// WAReconcileRow is a WhatsApp row that an echo has already evidenced.
type WAReconcileRow struct {
	ID         string
	State      string
	ProviderID string
}

// WhatsAppReconcileList lists sending and unknown WhatsApp rows an echo linked.
func (s *Store) WhatsAppReconcileList(ctx context.Context, limit int) ([]WAReconcileRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, state, provider_id FROM outbox.outbox_wa_reconcile_list($1)`, limit)
	if err != nil {
		return nil, fmt.Errorf("wa reconcile list: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []WAReconcileRow
	for rows.Next() {
		var r WAReconcileRow
		if err := rows.Scan(&r.ID, &r.State, &r.ProviderID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OutboxLinkRaw and OutboxLinkDocument are the idempotent keyed updates from
// either side of the de-duplication join (v2 section 10.1).
func (s *Store) OutboxLinkRaw(ctx context.Context, providerID, rawItemID, chatJID, method string) (bool, error) {
	var jid *string
	if chatJID != "" {
		jid = &chatJID
	}
	var found bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_link_raw($1, $2::uuid, $3, $4)`, providerID, rawItemID, jid, method).Scan(&found); err != nil {
		return false, fmt.Errorf("outbox link raw: %w", mapOutboxErr(err))
	}
	return found, nil
}

func (s *Store) OutboxLinkDocument(ctx context.Context, providerID, documentID string) (bool, error) {
	var found bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_link_document($1, $2::uuid)`, providerID, documentID).Scan(&found); err != nil {
		return false, fmt.Errorf("outbox link document: %w", mapOutboxErr(err))
	}
	return found, nil
}

// AuditTip is the chain tip, as logged once a day in a send.audit.tip line.
type AuditTip struct {
	LastID  int64  `json:"last_id"`
	RowHash string `json:"row_hash"`
	Rows    int64  `json:"rows"`
}

// AuditVerifyResult is the verifier verdict. Reason is "ok", modified_row,
// broken_link, gap, tail_truncated or tip_mismatch.
type AuditVerifyResult struct {
	OK     bool
	Reason string
	BadID  *int64
	Tip    AuditTip
}

// AuditVerify walks the audit chain. When expected is the last logged tip, a
// deleted or replaced tail is reported too. Read-only.
func (s *Store) AuditVerify(ctx context.Context, expected *AuditTip) (AuditVerifyResult, error) {
	var id *int64
	var hash *string
	if expected != nil {
		id, hash = &expected.LastID, &expected.RowHash
	}
	var r AuditVerifyResult
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason, bad_id, row_count, tip_id, tip_hash FROM outbox.outbox_audit_verify($1, $2)`, id, hash).
		Scan(&r.OK, &r.Reason, &r.BadID, &r.Tip.Rows, &r.Tip.LastID, &r.Tip.RowHash); err != nil {
		return AuditVerifyResult{}, fmt.Errorf("audit verify: %w", mapOutboxErr(err))
	}
	return r, nil
}

// AuditPurge deletes audit rows older than 400 days (context_retention).
func (s *Store) AuditPurge(ctx context.Context) (int64, error) {
	var n int64
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_audit_purge()`).Scan(&n); err != nil {
		return 0, fmt.Errorf("audit purge: %w", mapOutboxErr(err))
	}
	return n, nil
}

// OutboxPurgeBodies scrubs payload, target and raw_mime of rows terminal for
// at least days (floor 30). The row, its hash and its audit trail stay.
func (s *Store) OutboxPurgeBodies(ctx context.Context, days int) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_purge_bodies($1)`, days).Scan(&n); err != nil {
		return 0, fmt.Errorf("outbox purge bodies: %w", mapOutboxErr(err))
	}
	return n, nil
}

// AuditTipGet returns the last tip the daily job recorded (AC8). The anchor row
// is seeded by migration 025 (genesis tip 0), so a missing row is an error
// (OutboxAnchorMissing), never "no tip yet".
func (s *Store) AuditTipGet(ctx context.Context) (*AuditTip, error) {
	var t AuditTip
	err := s.Pool.QueryRow(ctx, `SELECT tip_id, tip_hash, row_count FROM outbox.outbox_tip_get()`).Scan(&t.LastID, &t.RowHash, &t.Rows)
	if err != nil {
		return nil, fmt.Errorf("audit tip get: %w", mapOutboxErr(err))
	}
	return &t, nil
}

// AuditTipRecord verifies the chain against the stored anchor inside the
// database and advances the anchor to the tip it just verified. The caller
// supplies nothing (Architect 51-r1 S3). It fails with chain_verify_failure or
// anchor_missing and never moves the anchor back.
func (s *Store) AuditTipRecord(ctx context.Context) (AuditTip, error) {
	var t AuditTip
	if err := s.Pool.QueryRow(ctx, `SELECT tip_id, tip_hash, row_count FROM outbox.outbox_tip_record()`).Scan(&t.LastID, &t.RowHash, &t.Rows); err != nil {
		return AuditTip{}, fmt.Errorf("audit tip record: %w", mapOutboxErr(err))
	}
	return t, nil
}

// Draft is a draft as its creator (or an approver) may read it. Target and
// Payload are the stored canonical JSON; callers render a preview from them and
// must never log them.
type Draft struct {
	ID              string
	Channel         string
	Kind            string
	State           string
	RiskClass       string
	CreatedBy       string
	ApprovedBy      string
	ApprovalPath    string
	ContentSHA256   string
	Target          json.RawMessage
	Payload         json.RawMessage
	ResultCode      string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	ApprovedAt      *time.Time
	ApprovedExpires *time.Time
	SentAt          *time.Time
}

// GetDraft returns the client's own draft (outbox_get filters on creator).
// found is false for another client's draft or an unknown id.
func (s *Store) GetDraft(ctx context.Context, draftID, client string) (d Draft, found bool, err error) {
	var approvedBy, path, result *string
	err = s.Pool.QueryRow(ctx, `SELECT id::text, channel, kind, state, risk_class, created_by, approved_by, approval_path,
		content_sha256, target, payload, result_code, created_at, expires_at, approved_at, approved_expires_at, sent_at
		FROM outbox.outbox_get($1::uuid, $2)`, draftID, client).Scan(&d.ID, &d.Channel, &d.Kind, &d.State, &d.RiskClass,
		&d.CreatedBy, &approvedBy, &path, &d.ContentSHA256, &d.Target, &d.Payload, &result, &d.CreatedAt, &d.ExpiresAt,
		&d.ApprovedAt, &d.ApprovedExpires, &d.SentAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Draft{}, false, nil
	}
	if err != nil {
		return Draft{}, false, fmt.Errorf("get draft: %w", mapOutboxErr(err))
	}
	d.ApprovedBy, d.ApprovalPath, d.ResultCode = deref(approvedBy), deref(path), deref(result)
	return d, true, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// DraftSummary is one row of ListDrafts: no target, no payload.
type DraftSummary struct {
	ID            string
	Channel       string
	Kind          string
	State         string
	RiskClass     string
	ContentSHA256 string
	ResultCode    string
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

// ListDrafts returns the client's own drafts, newest first (limit capped at 200 in SQL).
func (s *Store) ListDrafts(ctx context.Context, client, state string, limit int) ([]DraftSummary, error) {
	var st *string
	if state != "" {
		st = &state
	}
	rows, err := s.Pool.Query(ctx, `SELECT id::text, channel, kind, state, risk_class, content_sha256, result_code, created_at, expires_at
		FROM outbox.outbox_list($1, $2, $3)`, client, st, limit)
	if err != nil {
		return nil, fmt.Errorf("list drafts: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []DraftSummary
	for rows.Next() {
		var d DraftSummary
		var result *string
		if err := rows.Scan(&d.ID, &d.Channel, &d.Kind, &d.State, &d.RiskClass, &d.ContentSHA256, &result, &d.CreatedAt, &d.ExpiresAt); err != nil {
			return nil, fmt.Errorf("list drafts: %w", err)
		}
		d.ResultCode = deref(result)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list drafts: %w", mapOutboxErr(err))
	}
	return out, nil
}

// ApprovalView is what get_draft_for_approval may show: the row for an
// approver client. Target and Payload feed the server-rendered preview only.
type ApprovalView struct {
	ID            string
	Channel       string
	Kind          string
	State         string
	RiskClass     string
	ContentSHA256 string
	ExpiresAt     time.Time
	Target        json.RawMessage
	Payload       json.RawMessage
}

// GetForApproval returns the draft for an approver; found is false for a
// non-approver actor or an unknown id.
func (s *Store) GetForApproval(ctx context.Context, draftID, actor string) (v ApprovalView, found bool, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT id::text, channel, kind, state, risk_class, content_sha256, expires_at, target, payload
		FROM outbox.outbox_get_for_approval($1::uuid, $2)`, draftID, actor).Scan(&v.ID, &v.Channel, &v.Kind, &v.State,
		&v.RiskClass, &v.ContentSHA256, &v.ExpiresAt, &v.Target, &v.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return ApprovalView{}, false, nil
	}
	if err != nil {
		return ApprovalView{}, false, fmt.Errorf("get for approval: %w", mapOutboxErr(err))
	}
	return v, true, nil
}

// SetClassARoutes records, for a class A draft the caller created, one reason
// code per recipient (codes only, never an address). Write-once while the row is
// a draft. Returns false when nothing was written.
func (s *Store) SetClassARoutes(ctx context.Context, draftID, client string, routes []string) (bool, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_set_class_a_routes($1::uuid, $2, $3)`, draftID, client,
		strings.Join(routes, ":")).Scan(&ok); err != nil {
		return false, fmt.Errorf("set class a routes: %w", mapOutboxErr(err))
	}
	return ok, nil
}

// SetDraftWarnings records the draft's sendpolicy reason codes once, right after
// create (migration 061, BUI-28 r11 D5). An empty list is recorded as "none";
// only a draft created before 061 is "unrecorded". Codes only, never an address.
func (s *Store) SetDraftWarnings(ctx context.Context, draftID, client string, warnings []string) (bool, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_set_draft_warnings($1::uuid, $2, $3)`, draftID, client,
		strings.Join(warnings, ":")).Scan(&ok); err != nil {
		return false, fmt.Errorf("set draft warnings: %w", mapOutboxErr(err))
	}
	return ok, nil
}

// DraftWarnings returns the stored warning codes of the client's own draft
// (migration 062). recorded is false when none were recorded (NULL) or the
// draft is not the client's.
func (s *Store) DraftWarnings(ctx context.Context, draftID, client string) (warnings []string, recorded bool, err error) {
	var w *string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_draft_warnings_get($1::uuid, $2)`, draftID, client).Scan(&w); err != nil {
		return nil, false, fmt.Errorf("draft warnings: %w", mapOutboxErr(err))
	}
	if w == nil {
		return nil, false, nil
	}
	if *w == "" {
		return []string{}, true, nil
	}
	return strings.Split(*w, ":"), true, nil
}

// ClassARoutes returns the stored route codes for an approver (nil when none
// were recorded or the actor is not an approver).
func (s *Store) ClassARoutes(ctx context.Context, draftID, actor string) ([]string, error) {
	var r *string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_class_a_routes_get($1::uuid, $2)`, draftID, actor).Scan(&r); err != nil {
		return nil, fmt.Errorf("class a routes: %w", mapOutboxErr(err))
	}
	if r == nil || *r == "" {
		return nil, nil
	}
	return strings.Split(*r, ":"), nil
}

// RejectDraft is reject_draft (owner approver only; the SQL refuses any other
// name). reason is a short code, never free text.
func (s *Store) RejectDraft(ctx context.Context, draftID, actor, reason string) (ApprovalResult, error) {
	var r ApprovalResult
	var state *string
	if err := s.Pool.QueryRow(ctx, `SELECT ok, code, state FROM outbox.outbox_reject($1::uuid, $2, $3)`, draftID, actor, reason).Scan(&r.OK, &r.Code, &state); err != nil {
		return r, fmt.Errorf("reject draft: %w", mapOutboxErr(err))
	}
	r.State = deref(state)
	return r, nil
}

// AuditRow is one send_audit event as list_send_audit returns it: ids, codes
// and hashes only.
type AuditRow struct {
	ID            int64           `json:"id"`
	At            time.Time       `json:"at"`
	DraftID       *string         `json:"draft_id,omitempty"`
	Actor         string          `json:"actor"`
	ActorClass    string          `json:"actor_class"`
	Event         string          `json:"event"`
	FromState     *string         `json:"from_state,omitempty"`
	ToState       *string         `json:"to_state,omitempty"`
	Channel       *string         `json:"channel,omitempty"`
	RiskClass     *string         `json:"risk_class,omitempty"`
	ContentSHA256 *string         `json:"content_sha256,omitempty"`
	Detail        json.RawMessage `json:"detail"`
}

// AuditList reads audit rows after afterID (read-only; limit capped in SQL).
func (s *Store) AuditList(ctx context.Context, afterID int64, limit int) ([]AuditRow, error) {
	return s.auditList(ctx, `SELECT id, at, draft_id::text, actor, actor_class, event, from_state, to_state, channel,
		risk_class, content_sha256, detail FROM outbox.outbox_audit_list($1, $2)`, afterID, limit)
}

// AuditListDraft is AuditList for one draft, filtered in SQL before the limit so
// a filtered page is not short (Architect 53-r1 S2).
func (s *Store) AuditListDraft(ctx context.Context, draftID string, afterID int64, limit int) ([]AuditRow, error) {
	return s.auditList(ctx, `SELECT id, at, draft_id::text, actor, actor_class, event, from_state, to_state, channel,
		risk_class, content_sha256, detail FROM outbox.outbox_audit_list_draft($3::uuid, $1, $2)`, afterID, limit, draftID)
}

func (s *Store) auditList(ctx context.Context, q string, args ...any) ([]AuditRow, error) {
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("audit list: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	out := []AuditRow{}
	for rows.Next() {
		var r AuditRow
		if err := rows.Scan(&r.ID, &r.At, &r.DraftID, &r.Actor, &r.ActorClass, &r.Event, &r.FromState, &r.ToState,
			&r.Channel, &r.RiskClass, &r.ContentSHA256, &r.Detail); err != nil {
			return nil, fmt.Errorf("audit list: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("audit list: %w", mapOutboxErr(err))
	}
	return out, nil
}

// ClassAGate is the class A pre-enable gate (AC11). It is closed by default;
// the policy engine downgrades every would-be class A draft to class B while it
// is closed.
type ClassAGate struct {
	Open      bool
	Reason    string
	ChangedBy string
	ChangedAt time.Time
}

// ClassAGateGet reads the gate. Any error is reported to the caller, which
// must treat it as closed.
func (s *Store) ClassAGateGet(ctx context.Context) (ClassAGate, error) {
	var g ClassAGate
	var reason, by *string
	if err := s.Pool.QueryRow(ctx, `SELECT open, reason, changed_by, changed_at FROM outbox.outbox_class_a_gate_get()`).Scan(&g.Open, &reason, &by, &g.ChangedAt); err != nil {
		return ClassAGate{}, fmt.Errorf("class a gate: %w", mapOutboxErr(err))
	}
	g.Reason, g.ChangedBy = deref(reason), deref(by)
	return g, nil
}

// ClassAGateOpen reports whether class A is enabled. Any error means closed.
func (s *Store) ClassAGateOpen(ctx context.Context) (bool, error) {
	g, err := s.ClassAGateGet(ctx)
	if err != nil {
		return false, err
	}
	return g.Open, nil
}

// ClassAGateSet opens or closes the gate. Opening is refused by the database for
// any role but context_owner (the owner CLI); closing is also allowed to
// context_retention. reason is a short code. No MCP tool wraps it.
func (s *Store) ClassAGateSet(ctx context.Context, open bool, actor, reason string) (bool, error) {
	var changed bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_class_a_gate_set($1, $2, $3)`, open, actor, reason).Scan(&changed); err != nil {
		return false, fmt.Errorf("class a gate set: %w", mapOutboxErr(err))
	}
	return changed, nil
}

// StoreRawMIME records the rendered message once, after claim and before DATA
// (the write-ahead bytes, v2 section 10.3). It returns false when the row
// already holds bytes or is not a sending email row; the bytes are immutable.
func (s *Store) StoreRawMIME(ctx context.Context, id string, raw []byte) (bool, error) {
	var stored bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_store_raw_mime($1::uuid, $2)`, id, raw).Scan(&stored); err != nil {
		return false, fmt.Errorf("store raw mime: %w", mapOutboxErr(err))
	}
	return stored, nil
}

// ReconcileRow is an email row the dispatcher still has to reconcile with the
// Sent folder. RawMIME is the exact stored message; never log it.
type ReconcileRow struct {
	ID         string
	State      string
	ProviderID string
	RawMIME    []byte
	ClaimedAt  time.Time
	SentAt     *time.Time
}

// EmailReconcileList lists email rows in state sent or unknown that have no
// landed copy yet (dispatcher only).
func (s *Store) EmailReconcileList(ctx context.Context, limit int) ([]ReconcileRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, state, provider_id, raw_mime, claimed_at, sent_at FROM outbox.outbox_email_reconcile_list($1)`, limit)
	if err != nil {
		return nil, fmt.Errorf("email reconcile list: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []ReconcileRow
	for rows.Next() {
		var r ReconcileRow
		if err := rows.Scan(&r.ID, &r.State, &r.ProviderID, &r.RawMIME, &r.ClaimedAt, &r.SentAt); err != nil {
			return nil, fmt.Errorf("email reconcile list: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("email reconcile list: %w", mapOutboxErr(err))
	}
	return out, nil
}

// ResolveUnknownSent moves an unknown row to sent on Sent-folder or echo
// evidence (the dispatcher may; only the owner may mark failed).
func (s *Store) ResolveUnknownSent(ctx context.Context, id, method, actor string) error {
	var state string
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_resolve_unknown($1::uuid, 'sent', $2, $3)`, id, method, actor).Scan(&state); err != nil {
		return fmt.Errorf("resolve unknown: %w", mapOutboxErr(err))
	}
	return nil
}

// OutboxLinkRawByRef is the contingency join by the private X-Context-Outbox
// header (writer). from must equal the From the row was sent as.
func (s *Store) OutboxLinkRawByRef(ctx context.Context, draftID, rawItemID, from, method string) (bool, error) {
	var found bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_link_raw_by_ref($1::uuid, $2::uuid, $3, $4)`, draftID, rawItemID, from, method).Scan(&found); err != nil {
		return false, fmt.Errorf("outbox link by ref: %w", mapOutboxErr(err))
	}
	return found, nil
}

// HeuristicMatch is what the writer knows about a landed copy.
type HeuristicMatch struct {
	From       string
	Recipients []string // lower-case To+Cc, sorted
	Subject    string
	BodySHA    string // sha256 of the whitespace-collapsed body, hex
	Date       time.Time
}

// OutboxLinkRawHeuristic links a landed copy to the one unlinked sent/unknown
// row that fits, flagged for review. False when none or more than one fits.
func (s *Store) OutboxLinkRawHeuristic(ctx context.Context, rawItemID string, m HeuristicMatch) (bool, error) {
	var found bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_link_raw_heuristic($1::uuid, $2, $3::text[], $4, $5, $6)`,
		rawItemID, m.From, m.Recipients, m.Subject, m.BodySHA, m.Date).Scan(&found); err != nil {
		return false, fmt.Errorf("outbox link heuristic: %w", mapOutboxErr(err))
	}
	return found, nil
}

// OutboxLinkDocumentByRaw is the processor half for every join kind.
func (s *Store) OutboxLinkDocumentByRaw(ctx context.Context, rawItemID, documentID string) (bool, error) {
	var found bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_link_document_by_raw($1::uuid, $2::uuid)`, rawItemID, documentID).Scan(&found); err != nil {
		return false, fmt.Errorf("outbox link document by raw: %w", mapOutboxErr(err))
	}
	return found, nil
}

// RawItemID returns the raw_items id for (source, source_id) after a land,
// including a land that was a no-op (writer role). The id is for the outbox
// join only and is never logged.
func (s *Store) RawItemID(ctx context.Context, source, sourceID string) (string, bool, error) {
	var id string
	err := s.Pool.QueryRow(ctx, `SELECT id::text FROM raw_items WHERE source = $1 AND source_id = $2`,
		source, SanitizeText(sourceID)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("raw item id: %w", err)
	}
	return id, true, nil
}

// BodySHA is the hex SHA-256 of a body with leading and trailing whitespace cut
// and every run of whitespace collapsed to one space: the same function
// outbox_link_raw_heuristic applies to the stored draft body (migration 030).
func BodySHA(body string) string {
	const ws = " \t\r\n\f\v"
	b := strings.Trim(body, ws)
	var sb strings.Builder
	inWS := false
	for _, r := range b {
		if strings.ContainsRune(ws, r) {
			if !inWS {
				sb.WriteByte(' ')
			}
			inWS = true
			continue
		}
		inWS = false
		sb.WriteRune(r)
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

// WhatsAppRefuseDuplicate fails a just-claimed WhatsApp message whose folded
// body (24+ chars) already went to the same chat within wa_duplicate_window_minutes
// (duplicate_body) or already went to 2+ distinct other chats within 24 hours
// (broadcast_body; context_dispatcher, migrations 031 and 068). It returns true
// when the row was refused; nothing was sent either way.
func (s *Store) WhatsAppRefuseDuplicate(ctx context.Context, id string) (bool, error) {
	var refused bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_wa_refuse_duplicate($1::uuid)`, id).Scan(&refused); err != nil {
		return false, fmt.Errorf("refuse duplicate: %w", mapOutboxErr(err))
	}
	return refused, nil
}
