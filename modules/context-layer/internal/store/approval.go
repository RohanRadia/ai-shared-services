package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Owner approval in the Grok Bot app, Option P (MS-10, migration 036). Every call
// here is a SECURITY DEFINER function in schema outbox: the connecting role holds
// no table privilege. Who may call what is fixed in the migration header:
//
//	context_mcp       ApprovalRequestCreate, ApprovalStatus     (asking is never approving)
//	context_approval  ApprovePasskey, ApprovalRequestGet, ApprovalFail, PasskeyActive, Enrol*, NoticePolicy
//	context_owner     EnrolTokenCreate, PasskeyList, PasskeyRevoke
//	context_retention ApprovalOrphans
//
// Nothing here sends anything, and no value returned or logged here is a body, a
// recipient, a nonce, a public key or an assertion.

// Approval refusal codes returned by the SQL (not errors).
const (
	ApprovalNoPasskey         = "no_passkey"
	ApprovalClassAGateClosed  = "class_a_gate_closed"
	ApprovalChannelDisabled   = "channel_disabled"
	ApprovalHashMismatch      = "hash_mismatch"
	ApprovalRequestUsed       = "request_used"
	ApprovalRequestExpired    = "request_expired"
	ApprovalNonceMismatch     = "nonce_mismatch"
	ApprovalCredentialRevoked = "credential_revoked"
	ApprovalCredentialUnknown = "credential_unknown"
	ApprovalSignCountBad      = "sign_count_regressed"
)

// ApprovalRequest is the outcome of asking for an approval.
type ApprovalRequest struct {
	OK        bool
	Code      string
	ID        string
	ExpiresAt time.Time
}

// ApprovalRequestCreate calls outbox_approval_request_create (context_mcp). The
// SQL checks the kill switch, the class A gate, that the draft is live, unchanged
// and the caller's own, and that an active passkey exists. contentHash is the Go
// canonical hash of what the page will show; nonceHash is the SHA-256 of the
// nonce, which is never sent to the database; linkHash is the SHA-256 of the URL token;
// method is P (passkey) or R (card tap, inert).
func (s *Store) ApprovalRequestCreate(ctx context.Context, draftID, actor, contentHash, nonceHash, linkHash, method string, ttl time.Duration) (ApprovalRequest, error) {
	var r ApprovalRequest
	var id *string
	var exp *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT ok, code, request_id::text, expires_at
		FROM outbox.outbox_approval_request_create($1::uuid, $2, $3, $4, $5, $6, $7)`,
		draftID, actor, contentHash, nonceHash, linkHash, method, int(ttl/time.Second)).Scan(&r.OK, &r.Code, &id, &exp)
	if err != nil {
		return ApprovalRequest{}, fmt.Errorf("approval request: %w", mapOutboxErr(err))
	}
	if id != nil {
		r.ID = *id
	}
	if exp != nil {
		r.ExpiresAt = *exp
	}
	return r, nil
}

// ApprovalRequestView is what the page renders and verifies against: the request
// and the draft's own stored fields.
type ApprovalRequestView struct {
	RequestID     string
	DraftID       string
	ReqState      string
	ExpiresAt     time.Time
	ContentHash   string
	NonceHash     string
	DraftDigest   string
	Channel       string
	Kind          string
	RiskClass     string
	DraftState    string
	Target        json.RawMessage
	Payload       json.RawMessage
	RefDocumentID *string
	DraftExpires  time.Time
	Method        string
}

// ApprovalRequestGet reads one request by the hash of its URL token (context_approval).
func (s *Store) ApprovalRequestGet(ctx context.Context, linkHash string) (v ApprovalRequestView, found bool, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT request_id::text, draft_id::text, req_state, expires_at, content_hash, nonce_hash,
		draft_digest, channel, kind, risk_class, draft_state, target, payload, ref_document_id::text, draft_expires_at, method
		FROM outbox.outbox_approval_request_get($1)`, linkHash).Scan(&v.RequestID, &v.DraftID, &v.ReqState,
		&v.ExpiresAt, &v.ContentHash, &v.NonceHash, &v.DraftDigest, &v.Channel, &v.Kind, &v.RiskClass, &v.DraftState,
		&v.Target, &v.Payload, &v.RefDocumentID, &v.DraftExpires, &v.Method)
	if errors.Is(err, pgx.ErrNoRows) {
		return ApprovalRequestView{}, false, nil
	}
	if err != nil {
		return ApprovalRequestView{}, false, fmt.Errorf("approval request get: %w", mapOutboxErr(err))
	}
	return v, true, nil
}

// ApprovePasskey writes the evidence-P approval (context_approval only). The caller
// has already verified the WebAuthn assertion; the SQL re-checks the request, the
// nonce hash, the content hash, the draft digest, the kill switch, the class A
// gate, the credential and the sign count, and writes the approval, the item
// move and the audit rows in one transaction.
func (s *Store) ApprovePasskey(ctx context.Context, requestID, nonceHash, contentHash string, credentialID []byte, signCount uint32) (ApprovalResult, error) {
	r, err := s.approval(ctx, `SELECT ok, code, state, approved_expires_at
		FROM outbox.outbox_approve_passkey($1::uuid, $2, $3, $4, $5)`, requestID, nonceHash, contentHash, credentialID, int64(signCount))
	if err != nil {
		return r, fmt.Errorf("approve passkey: %w", err)
	}
	return r, nil
}

// CardTapResult is the outcome of an Option R tap.
type CardTapResult struct {
	OK        bool
	Code      string
	State     string
	HoldUntil *time.Time
}

// ApproveCardTap writes the evidence-R approval (context_approval only; inert). The SQL
// refuses unless the R gate is open, the draft is class A and the daily cap allows it,
// and it sets the hold itself.
func (s *Store) ApproveCardTap(ctx context.Context, requestID, nonceHash, contentHash string) (CardTapResult, error) {
	var r CardTapResult
	var state *string
	var exp *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT ok, code, state, approved_expires_at, hold_until
		FROM outbox.outbox_approve_card_tap($1::uuid, $2, $3)`, requestID, nonceHash, contentHash).Scan(&r.OK, &r.Code, &state, &exp, &r.HoldUntil)
	if err != nil {
		return CardTapResult{}, fmt.Errorf("approve card tap: %w", mapOutboxErr(err))
	}
	if state != nil {
		r.State = *state
	}
	return r, nil
}

// ApprovalFail records a failed assertion against a request (five kill it).
// It returns the failure count, or -1 when the request is no longer pending.
func (s *Store) ApprovalFail(ctx context.Context, requestID, code string) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_approval_fail($1::uuid, $2)`, requestID, code).Scan(&n); err != nil {
		return 0, fmt.Errorf("approval fail: %w", mapOutboxErr(err))
	}
	return n, nil
}

// PasskeyRow is an active credential as the approval service reads it.
type PasskeyRow struct {
	ID           string
	CredentialID []byte
	Credential   json.RawMessage
	SignCount    uint32
}

// PasskeyActive lists the credentials that are not revoked (context_approval).
func (s *Store) PasskeyActive(ctx context.Context) ([]PasskeyRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, credential_id, credential, sign_count FROM outbox.outbox_passkey_active()`)
	if err != nil {
		return nil, fmt.Errorf("passkey active: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []PasskeyRow
	for rows.Next() {
		var p PasskeyRow
		var sc int64
		if err := rows.Scan(&p.ID, &p.CredentialID, &p.Credential, &sc); err != nil {
			return nil, fmt.Errorf("passkey active: %w", err)
		}
		p.SignCount = uint32(sc)
		out = append(out, p)
	}
	return out, rows.Err()
}

// EnrolTokenCreate mints a one-time enrolment token (context_owner only: the SQL
// checks the session user). tokenHash is the SHA-256 of the token; the token never
// reaches the database.
func (s *Store) EnrolTokenCreate(ctx context.Context, tokenHash, codeHash, actor string, maxUses int, ttl time.Duration) (id string, expires time.Time, needsAssertion bool, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT token_id::text, expires_at, needs_assertion FROM outbox.outbox_passkey_enrol_token_create($1, $2, $3, $4, $5)`,
		tokenHash, codeHash, actor, maxUses, int(ttl/time.Second)).Scan(&id, &expires, &needsAssertion)
	if err != nil {
		return "", time.Time{}, false, fmt.Errorf("enrol token: %w", mapOutboxErr(err))
	}
	return id, expires, needsAssertion, nil
}

// EnrolAssertBegin checks the code on a token that needs an assertion and stores the
// server nonce the existing passkey must sign over (context_approval).
func (s *Store) EnrolAssertBegin(ctx context.Context, tokenHash, codeHash string, nonce []byte) (string, error) {
	var code string
	if err := s.Pool.QueryRow(ctx, `SELECT code FROM outbox.outbox_passkey_enrol_assert_begin($1, $2, $3)`, tokenHash, codeHash, nonce).Scan(&code); err != nil {
		return "", fmt.Errorf("enrol assert begin: %w", mapOutboxErr(err))
	}
	return code, nil
}

// EnrolAssertSession reads that nonce back.
func (s *Store) EnrolAssertSession(ctx context.Context, tokenHash string) (string, []byte, error) {
	var code string
	var nonce []byte
	if err := s.Pool.QueryRow(ctx, `SELECT code, nonce FROM outbox.outbox_passkey_enrol_assert_session($1)`, tokenHash).Scan(&code, &nonce); err != nil {
		return "", nil, fmt.Errorf("enrol assert session: %w", mapOutboxErr(err))
	}
	return code, nonce, nil
}

// EnrolAssertFinish records a verified assertion by an enrolled passkey on the token.
func (s *Store) EnrolAssertFinish(ctx context.Context, tokenHash string, credentialID []byte, signCount uint32) (string, error) {
	var code string
	if err := s.Pool.QueryRow(ctx, `SELECT code FROM outbox.outbox_passkey_enrol_assert_finish($1, $2, $3)`, tokenHash, credentialID, int64(signCount)).Scan(&code); err != nil {
		return "", fmt.Errorf("enrol assert finish: %w", mapOutboxErr(err))
	}
	return code, nil
}

// EnrolBegin stores the registration session on the token row (context_approval).
// code is ok, token_invalid, token_expired, token_used, code_invalid, code_locked or
// assertion_required.
func (s *Store) EnrolBegin(ctx context.Context, tokenHash, codeHash string, session json.RawMessage) (code string, remaining int, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT code, remaining FROM outbox.outbox_passkey_enrol_begin($1, $2, $3::jsonb)`, tokenHash, codeHash, string(session)).Scan(&code, &remaining)
	if err != nil {
		return "", 0, fmt.Errorf("enrol begin: %w", mapOutboxErr(err))
	}
	return code, remaining, nil
}

// EnrolSession reads the registration session back (context_approval).
func (s *Store) EnrolSession(ctx context.Context, tokenHash string) (code string, session json.RawMessage, err error) {
	var raw []byte
	if err = s.Pool.QueryRow(ctx, `SELECT code, session FROM outbox.outbox_passkey_enrol_session($1)`, tokenHash).Scan(&code, &raw); err != nil {
		return "", nil, fmt.Errorf("enrol session: %w", mapOutboxErr(err))
	}
	return code, raw, nil
}

// EnrolFinish stores the credential and spends one use of the token (context_approval).
func (s *Store) EnrolFinish(ctx context.Context, tokenHash string, credentialID []byte, credential json.RawMessage, signCount uint32, label string) (code string, remaining int, err error) {
	var lbl *string
	if label != "" {
		lbl = &label
	}
	err = s.Pool.QueryRow(ctx, `SELECT code, remaining FROM outbox.outbox_passkey_enrol_finish($1, $2, $3::jsonb, $4, $5)`,
		tokenHash, credentialID, string(credential), int64(signCount), lbl).Scan(&code, &remaining)
	if err != nil {
		return "", 0, fmt.Errorf("enrol finish: %w", mapOutboxErr(err))
	}
	return code, remaining, nil
}

// PasskeyInfo is the owner's listing: ids, labels and times. No key material.
type PasskeyInfo struct {
	ID         string
	Label      string
	EnrolledAt time.Time
	RevokedAt  *time.Time
	SignCount  int64
	CredHash   string
}

// PasskeyList lists every credential, revoked or not (context_owner).
func (s *Store) PasskeyList(ctx context.Context) ([]PasskeyInfo, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, label, enrolled_at, revoked_at, sign_count, cred_hash FROM outbox.outbox_passkey_list()`)
	if err != nil {
		return nil, fmt.Errorf("passkey list: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []PasskeyInfo
	for rows.Next() {
		var p PasskeyInfo
		if err := rows.Scan(&p.ID, &p.Label, &p.EnrolledAt, &p.RevokedAt, &p.SignCount, &p.CredHash); err != nil {
			return nil, fmt.Errorf("passkey list: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PasskeyRevoke marks a credential revoked (context_owner). It returns false for an
// unknown or already revoked id. A revoked credential fails approval and claim.
func (s *Store) PasskeyRevoke(ctx context.Context, id, actor, reason string) (bool, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_passkey_revoke($1::uuid, $2, $3)`, id, actor, reason).Scan(&ok); err != nil {
		return false, fmt.Errorf("passkey revoke: %w", mapOutboxErr(err))
	}
	return ok, nil
}

// ApprovalState is one request's standing for a draft.
type ApprovalState struct {
	RequestID string
	State     string
	ExpiresAt time.Time
	Approved  bool
	Consumed  bool
}

// ApprovalStatus is the read the bots and the worker have (outbox_approval_status).
func (s *Store) ApprovalStatus(ctx context.Context, draftID string) ([]ApprovalState, error) {
	rows, err := s.Pool.Query(ctx, `SELECT request_id::text, req_state, expires_at, approved, consumed FROM outbox.outbox_approval_status($1::uuid)`, draftID)
	if err != nil {
		return nil, fmt.Errorf("approval status: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []ApprovalState
	for rows.Next() {
		var a ApprovalState
		if err := rows.Scan(&a.RequestID, &a.State, &a.ExpiresAt, &a.Approved, &a.Consumed); err != nil {
			return nil, fmt.Errorf("approval status: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ApprovalOrphans counts approval rows with no matching request, passkey-approved
// rows with no approval, and approvals or consumptions with no audit event
// (context_retention; the daily job logs approval.orphan and fails on any).
func (s *Store) ApprovalOrphans(ctx context.Context) (map[string]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT kind, n FROM outbox.outbox_approval_orphans()`)
	if err != nil {
		return nil, fmt.Errorf("approval orphans: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, fmt.Errorf("approval orphans: %w", err)
		}
		out[k] = n
	}
	return out, rows.Err()
}

// RGateState is the Option R gate (inert; seeded closed).
type RGateState struct {
	Enabled    bool
	VerifiedBy string
}

// RGateGet reads the R gate (context_owner, context_retention).
func (s *Store) RGateGet(ctx context.Context) (RGateState, error) {
	var g RGateState
	var vb *string
	var by *string
	var at time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT enabled, verified_by, changed_by, changed_at FROM outbox.outbox_r_gate_get()`).Scan(&g.Enabled, &vb, &by, &at); err != nil {
		return RGateState{}, fmt.Errorf("r gate: %w", mapOutboxErr(err))
	}
	g.VerifiedBy = deref(vb)
	return g, nil
}

// RGateSet opens (context_owner only, verified_by required) or closes the R gate. No
// command in this release calls it: R enablement is AC13 and is not built.
func (s *Store) RGateSet(ctx context.Context, open bool, verifiedBy, actor string) (bool, error) {
	var vb *string
	if verifiedBy != "" {
		vb = &verifiedBy
	}
	var changed bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_r_gate_set($1, $2, $3)`, open, vb, actor).Scan(&changed); err != nil {
		return false, fmt.Errorf("r gate set: %w", mapOutboxErr(err))
	}
	return changed, nil
}

// Notice is a queued post-send notice for an R send. It holds the draft id, channel,
// hash prefix, the draft's target (who), its subject (040), and for class F attachment-bearing
// emails only, the stored attachment metadata and preview text (055, Security Reviewer S-AC1).
type Notice struct {
	ID         string
	DraftID    string
	Channel    string
	HashPrefix string
	Target     json.RawMessage
	QueuedAt   time.Time
	// ItemState is the draft's state now: the mailer says "sent" only for sent.
	ItemState string
	// Subject is the email subject; empty for WhatsApp.
	Subject string
	// Attachments is the stored part metadata (email class F only; nil for plain A and WhatsApp).
	Attachments json.RawMessage
	// PreviewText is the draft text shown on class F attachment notices only (empty for plain A and WhatsApp).
	PreviewText string
}

// NoticePending lists queued notices (context_approval, for the notice mailer, internal/approvalmail).
func (s *Store) NoticePending(ctx context.Context, limit int) ([]Notice, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, draft_id::text, channel, hash_prefix, target, queued_at, item_state, COALESCE(subject, ''), attachments, COALESCE(preview_text, '') FROM outbox.outbox_notice_pending($1)`, limit)
	if err != nil {
		return nil, fmt.Errorf("notice pending: %w", mapOutboxErr(err))
	}
	defer rows.Close()
	var out []Notice
	for rows.Next() {
		var n Notice
		var att []byte
		if err := rows.Scan(&n.ID, &n.DraftID, &n.Channel, &n.HashPrefix, &n.Target, &n.QueuedAt, &n.ItemState, &n.Subject, &att, &n.PreviewText); err != nil {
			return nil, fmt.Errorf("notice pending: %w", err)
		}
		if len(att) > 0 {
			n.Attachments = json.RawMessage(att)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// NoticeMarkUnconfirmed records that the submission server answered 250 to a notice:
// accepted for submission, delivery unconfirmed (context_approval, migration 044). The row
// leaves 'queued' (so 038's notice_unsent gate clears) as 'unconfirmed', audited
// notice_unconfirmed / smtp_accepted. Nothing records a notice as delivered.
func (s *Store) NoticeMarkUnconfirmed(ctx context.Context, id string) (bool, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_notice_mark_unconfirmed($1::uuid)`, id).Scan(&ok); err != nil {
		return false, fmt.Errorf("notice mark unconfirmed: %w", mapOutboxErr(err))
	}
	return ok, nil
}

// NoticeBacklog counts notices queued for more than 15 minutes (context_retention).
func (s *Store) NoticeBacklog(ctx context.Context) (int64, error) {
	var n int64
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_notice_backlog()`).Scan(&n); err != nil {
		return 0, fmt.Errorf("notice backlog: %w", mapOutboxErr(err))
	}
	return n, nil
}

// NoticePolicy reads migration 059's post-send notice policy (context_approval only): true when
// outbox_claim queues a notice for every R send and holds owner_card claims while one is queued
// (the 036-055 behaviour); false (059's seed, the owner t336u) when it does neither. A missing policy
// row reads as required. approval-serve only logs it (BUI-28 M4); nothing here changes behaviour.
func (s *Store) NoticePolicy(ctx context.Context) (bool, error) {
	var required bool
	if err := s.Pool.QueryRow(ctx, `SELECT required FROM outbox.outbox_notice_policy_get()`).Scan(&required); err != nil {
		return false, fmt.Errorf("notice policy: %w", mapOutboxErr(err))
	}
	return required, nil
}
