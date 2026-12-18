package approval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// RefusedError is a refusal with a short code. It never carries draft content.
type RefusedError struct{ Code string }

func (e *RefusedError) Error() string { return "approval: " + e.Code }

// Refusal codes that do not come from the database.
const (
	CodeDisabled      = "approval_disabled"
	CodeNotFound      = "not_found"
	CodeUnrenderable  = "unrenderable"
	CodeNotEligible   = "class_a_not_eligible"
	CodeUnavailable   = "unavailable"
	CodeInvalidDraft  = "invalid_draft"
	CodeBadAssertion  = "assertion_invalid"
	CodeRequestGone   = "request_gone"
	CodeDraftChanged  = "draft_changed"
	CodeNonceInvalid  = "nonce_invalid"
	CodeNoPasskey     = "no_passkey"
	CodeOriginInvalid = "origin_invalid"
	CodeREnabled      = "r_not_enabled"
)

// RConfig is Option R's configuration (inert). R is selectable only when the flag is on
// AND r_risk_acceptance_verified_by is non-empty (the owner's own recorded acceptance of
// the SA-RPT-45 r2 sentence). Both default off/empty and are set by nothing in this
// repository's defaults, Terraform included.
type RConfig struct {
	Enabled    bool
	VerifiedBy string
}

// Selectable reports whether R may be selected at all.
func (c RConfig) Selectable() bool { return c.Enabled && strings.TrimSpace(c.VerifiedBy) != "" }

// RequestDB is the part of the store a requester uses (context_mcp).
type RequestDB interface {
	GetDraft(ctx context.Context, draftID, client string) (store.Draft, bool, error)
	ApprovalRequestCreate(ctx context.Context, draftID, actor, contentHash, nonceHash, linkHash, method string, ttl time.Duration) (store.ApprovalRequest, error)
}

// Link is the result of a request: the URL to put on the Grok card and the hash
// prefix to show next to it. The path holds an unguessable 256-bit token (not a
// sequential id). The URL carries the nonce in its fragment, which a browser never
// sends to the server and so never reaches a request log.
type Link struct {
	URL        string
	RequestID  string
	HashPrefix string
	ExpiresAt  time.Time
	DraftID    string
}

// Requester creates approval requests. A request is never an approval: it makes a
// row the owner's passkey can later approve.
type Requester struct {
	DB RequestDB
	// Origin is APPROVAL_ORIGIN. Empty makes every request refuse.
	Origin string
	// Enabled is APPROVAL_P_ENABLED. Off, Create and CreateWith(..., "P") refuse before they
	// read or write anything. It does not gate method R (Round 88): R needs R.Selectable().
	Enabled bool
	// Recheck is the class A exact-handle eligibility question for a draft's target
	// (Store.ClassAStillEligibleDraft on a store with a checker). Required: without it a
	// class A request is refused.
	Recheck func(ctx context.Context, channel, kind string, target json.RawMessage) bool
	// TTL is the request lifetime (default and maximum 15 minutes).
	TTL time.Duration
	// R selects Option R for requests made with Method "R". Unselectable R refuses.
	R RConfig
}

// Create asks for an approval of the caller's own draft. The caller is the
// authenticated client name from the transport, never an argument. The risk class
// is the stored one (the server's, never the client's).
func (r *Requester) Create(ctx context.Context, actor, draftID string) (Link, error) {
	return r.CreateWith(ctx, actor, draftID, "P")
}

// CreateWith is Create for an evidence method: "P" (passkey page) or "R" (card tap,
// inert). P refuses unless P is enabled. R refuses unless the R flag is on and its
// verified_by is set (and, in SQL, the R gate is open, the draft is class A and the daily
// cap allows it); P being off does not block R (Round 88).
func (r *Requester) CreateWith(ctx context.Context, actor, draftID, method string) (Link, error) {
	switch method {
	case "P":
		if !r.Enabled {
			return Link{}, &RefusedError{CodeDisabled}
		}
	case "R":
		if !r.R.Selectable() {
			return Link{}, &RefusedError{CodeREnabled}
		}
	default:
		if !r.Enabled {
			return Link{}, &RefusedError{CodeDisabled}
		}
		return Link{}, &RefusedError{CodeInvalidDraft}
	}
	if r.Origin == "" || r.DB == nil {
		return Link{}, &RefusedError{CodeUnavailable}
	}
	ttl := r.TTL
	if ttl <= 0 || ttl > 15*time.Minute {
		ttl = 15 * time.Minute
	}
	d, found, err := r.DB.GetDraft(ctx, draftID, actor)
	if err != nil {
		return Link{}, &RefusedError{CodeUnavailable}
	}
	if !found {
		return Link{}, &RefusedError{CodeNotFound}
	}
	c, err := Build(d.ID, d.Channel, d.Kind, d.Target, d.Payload)
	if err != nil {
		return Link{}, &RefusedError{CodeUnrenderable}
	}
	// AC5, request time: a class A or class F (class-A recipients only) draft is
	// re-checked against the exact handle now. The gate and kill switch are
	// re-checked in SQL by the create function.
	if (d.RiskClass == "A" || d.RiskClass == "F") && (r.Recheck == nil || !r.Recheck(ctx, d.Channel, d.Kind, d.Target)) {
		return Link{}, &RefusedError{CodeNotEligible}
	}
	nonce, err := NewNonce()
	if err != nil {
		return Link{}, &RefusedError{CodeUnavailable}
	}
	hash := c.Hash()
	token, err := NewLinkToken()
	if err != nil {
		return Link{}, &RefusedError{CodeUnavailable}
	}
	lh, err := LinkHash(token)
	if err != nil {
		return Link{}, &RefusedError{CodeUnavailable}
	}
	req, err := r.DB.ApprovalRequestCreate(ctx, d.ID, actor, hash, NonceHash(nonce), lh, method, ttl)
	if err != nil {
		var oe *store.OutboxError
		if errors.As(err, &oe) {
			return Link{}, &RefusedError{oe.Code}
		}
		return Link{}, &RefusedError{CodeUnavailable}
	}
	if !req.OK {
		return Link{}, &RefusedError{req.Code}
	}
	prefix := "a"
	if method == "R" {
		prefix = "r"
	}
	return Link{
		URL:        fmt.Sprintf("%s/%s/%s#%s", r.Origin, prefix, token, EncodeNonce(nonce)),
		RequestID:  req.ID,
		HashPrefix: Prefix(hash),
		ExpiresAt:  req.ExpiresAt,
		DraftID:    d.ID,
	}, nil
}
