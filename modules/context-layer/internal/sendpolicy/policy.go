// Package sendpolicy is the server-side risk classifier for drafts (MS-02,
// messaging-send v2 section 9.1, C-02, C-00a-1). The server, never the client,
// decides the class, and it decides by ALL recipients.
//
// This package is deliberately blind to people. It knows an address or a
// WhatsApp JID/LID as an opaque exact handle and asks one question of it,
// through the Eligibility seam: is this exact handle one the owner has
// confirmed, or has the owner written to in the last 90 days (Store.ClassAEligibleIdentity)?
// It imports nothing but the standard library: it cannot reach a database, and a
// fitness test (internal/fit, TestMS02PolicyIsBlindToPeople) fails the build if
// this package ever names the identity-level flag, a person or a merge. An
// automatic join of a WhatsApp sender onto an address-book contact is
// therefore invisible here and can never make a recipient class A.
//
// Class A is also behind a pre-enable gate (AC11, Gate): while the owner has not
// opened it, everything that would be class A is class B with the reason
// class_a_gate_closed. A failed gate read counts as closed.
package sendpolicy

import (
	"context"
	"strings"
)

// Risk classes (v2 section 9.1). C is not approved and has no constant: there
// is no way to ask for it.
const (
	ClassA = "A"
	ClassB = "B"
	ClassE = "E"
	ClassF = "F"
	ClassG = "G"
)

// Refusal codes. A refusal is a Decision with Code set; it is not a class.
const (
	CodePolicyBlocked     = "policy_blocked"
	CodeTooManyRecipients = "too_many_recipients"
)

// Reasons name why a draft is not class A. They are short codes, never text
// from a message.
const (
	ReasonBccNotAllowed            = "bcc_not_allowed"
	ReasonForward                  = "forward"
	ReasonReplyAllOverThree        = "reply_all_over_three"
	ReasonReplyToDiffers           = "reply_to_differs_from"
	ReasonRecipientAdded           = "recipient_added"
	ReasonOverClassALimit          = "over_class_a_recipient_limit"
	ReasonRecipientNotKnown        = "recipient_not_known"
	ReasonHeadersUnavailable       = "source_headers_unavailable"
	ReasonClassAGateClosed         = "class_a_gate_closed"
	ReasonSelfChat                 = "self_chat_recipient"
	ReasonGroup                    = "group_chat"
	ReasonReaction                 = "reaction"
	ReasonAttachmentRequiresClassA = "attachment_requires_class_a"
	// ReasonPriorContactUnknown (BUI-28 r15): the slow corpus Sent-folder scan
	// did not finish inside its budget, so prior contact could not be checked.
	// It is read as "no prior contact" and always comes with
	// ReasonRecipientNotKnown; a class A decision never carries it. The value
	// equals store.ClassAPriorContactUnknown (this package cannot import store).
	ReasonPriorContactUnknown = "prior_contact_unknown"
)

// Limits.
const (
	ClassAMaxRecipients = 3
	MaxRecipients       = 10
)

// Eligibility is the only question the policy asks about a recipient. kind is
// "email", "whatsapp_jid" or "whatsapp_lid"; value is the exact handle that
// would be addressed. *store.Store implements it (ClassAEligibleIdentity).
type Eligibility interface {
	ClassAEligibleIdentity(ctx context.Context, kind, value string) (bool, string)
}

// Gate is the class A pre-enable gate. *store.Store implements it. An error is
// read as closed.
type Gate interface {
	ClassAGateOpen(ctx context.Context) (bool, error)
}

// Engine classifies drafts. Both fields are required; a nil one is closed.
type Engine struct {
	Eligible Eligibility
	Gate     Gate
}

// Decision is the verdict. Class is empty when Code is set.
type Decision struct {
	Class   string
	Reasons []string
	Code    string
	// Routes is set for class A only: for each recipient, in the order of
	// Recipients(to, cc), the code ClassAEligibleIdentity returned (owner_confirmed,
	// outbound_history, email_in_contacts). Codes only, never an address.
	Routes []string
}

func (d Decision) blocked() bool { return d.Code != "" }

// Refused reports whether the draft must not be created at all.
func (d Decision) Refused() bool { return d.blocked() }

func (d Decision) withReason(r string) Decision {
	d.Reasons = append(d.Reasons, r)
	return d
}

// EmailInput is a draft after the compose step. Every address is canonical
// (lower case, ASCII domain): the caller normalises, this package compares.
type EmailInput struct {
	Mode string // new, reply, reply_all or forward
	To   []string
	Cc   []string
	Bcc  []string
	// Computed is the recipient set RFC 5322 derives for a reply or reply-all
	// (the parent's Reply-To or From; for reply-all also To and Cc, own
	// addresses removed). Empty for new and forward.
	Computed []string
	// SourceFrom and SourceReplyTo are the parent's From and Reply-To addresses.
	SourceFrom    string
	SourceReplyTo []string
	// HeadersKnown is false when the parent was landed without its Reply-To
	// header. Reply-To is then unknown, and unknown is not "absent": the draft
	// cannot be class A.
	HeadersKnown bool
	// HasAttachments is true when the draft carries one or more staged
	// attachment or inline parts (MS-08c, class F, class-A recipients only).
	HasAttachments bool
}

// Recipients is the deduplicated, lower-cased To+Cc list in the order the policy
// and the approval card use for per-recipient routes.
func Recipients(to, cc []string) []string { return unique(to, cc) }

func unique(in ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range in {
		for _, a := range l {
			a = strings.ToLower(strings.TrimSpace(a))
			if a != "" && !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	return out
}

// ClassifyEmail classifies an email draft by every recipient.
func (e Engine) ClassifyEmail(ctx context.Context, in EmailInput) Decision {
	if len(unique(in.Bcc)) > 0 {
		// Phase 1: Bcc is refused outright (C-02).
		return Decision{Code: CodePolicyBlocked, Reasons: []string{ReasonBccNotAllowed}}
	}
	rcpt := unique(in.To, in.Cc)
	if len(rcpt) == 0 {
		return Decision{Code: CodePolicyBlocked}
	}
	if len(rcpt) > MaxRecipients {
		return Decision{Code: CodeTooManyRecipients}
	}
	reply := in.Mode == "reply" || in.Mode == "reply_all"
	d := Decision{Class: ClassA}
	demote := func(class, reason string) {
		if d.Class == ClassE {
			return
		}
		d.Class = class
		d = d.withReason(reason)
	}
	switch {
	case in.Mode == "forward":
		// A forward can move private content to a new reader.
		demote(ClassE, ReasonForward)
	case in.Mode == "reply_all" && len(rcpt) > ClassAMaxRecipients:
		demote(ClassE, ReasonReplyAllOverThree)
	}
	if reply {
		if !in.HeadersKnown {
			demote(ClassB, ReasonHeadersUnavailable)
		}
		if len(in.SourceReplyTo) > 0 && !sameSet(in.SourceReplyTo, []string{in.SourceFrom}) {
			// Reply-To elsewhere: the answer goes to a different mailbox than the
			// sender, which is what an attacker who spoofs From wants. C-02.
			demote(ClassB, ReasonReplyToDiffers)
		}
		if !subset(rcpt, unique(in.Computed)) {
			demote(ClassB, ReasonRecipientAdded)
		}
	}
	if len(rcpt) > ClassAMaxRecipients {
		demote(ClassB, ReasonOverClassALimit)
	}
	if d.Class == ClassA {
		routes, failRoute, ok := e.routesWhy(ctx, rcpt)
		if !ok {
			demote(ClassB, ReasonRecipientNotKnown)
			if failRoute == ReasonPriorContactUnknown {
				d = d.withReason(ReasonPriorContactUnknown)
			}
		} else {
			d.Routes = routes
		}
	}
	d = e.applyGate(ctx, d)
	if d.Class != ClassA {
		d.Routes = nil
	}
	if in.HasAttachments {
		// MS-08c (08c-C3): attachments and inline photos require class-A
		// recipients (gate open, eligible, <=3 recipients, no Bcc, mode
		// new/reply/reply_all only; forward is class E and refused).
		if d.Class == ClassA {
			d.Class = ClassF
			return d
		}
		reasons := append([]string{ReasonAttachmentRequiresClassA}, d.Reasons...)
		return Decision{Code: CodePolicyBlocked, Reasons: reasons}
	}
	return d
}

// routes asks Eligibility about every address. ok is false as soon as one is not
// eligible (or there is no Eligibility): fail closed. A not-eligible code of any
// kind, prior_contact_unknown included, is a refusal here.
func (e Engine) routes(ctx context.Context, rcpt []string) ([]string, bool) {
	out, _, ok := e.routesWhy(ctx, rcpt)
	return out, ok
}

// routesWhy is routes plus the code of the first recipient that was not
// eligible (empty when there is no Eligibility). It stops at that recipient.
func (e Engine) routesWhy(ctx context.Context, rcpt []string) ([]string, string, bool) {
	out := make([]string, 0, len(rcpt))
	for _, a := range rcpt {
		if e.Eligible == nil {
			return nil, "", false
		}
		ok, route := e.Eligible.ClassAEligibleIdentity(ctx, "email", a)
		if !ok {
			return nil, route, false
		}
		out = append(out, route)
	}
	return out, "", true
}

// RecheckClassA is the approve-time re-check (ADR-0013 C-4, R53-F1): the class A
// gate is open and every recipient is eligible now. It returns the current route
// per recipient. Any error or closed gate is a refusal.
func (e Engine) RecheckClassA(ctx context.Context, to, cc []string) ([]string, bool) {
	rcpt := unique(to, cc)
	if len(rcpt) == 0 || len(rcpt) > ClassAMaxRecipients || e.Gate == nil {
		return nil, false
	}
	if open, err := e.Gate.ClassAGateOpen(ctx); err != nil || !open {
		return nil, false
	}
	return e.routes(ctx, rcpt)
}

// RecheckClassAWhatsApp is the WhatsApp approve-time re-check (the same idea as
// RecheckClassA): the gate is open and the exact handle of the 1:1 chat is
// eligible now (owner_confirmed_at or 90-day outbound to that handle, never the
// email CardDAV route, which ClassAEligibleIdentity applies to email only). A
// group, a reaction, an unknown handle kind, an error or a closed gate is a
// refusal.
func (e Engine) RecheckClassAWhatsApp(ctx context.Context, in WhatsAppInput) bool {
	if in.IsGroup || in.IsSelfChat || in.Kind == "reaction" || in.Handle == "" ||
		(in.HandleKind != "whatsapp_jid" && in.HandleKind != "whatsapp_lid") || e.Gate == nil || e.Eligible == nil {
		return false
	}
	if open, err := e.Gate.ClassAGateOpen(ctx); err != nil || !open {
		return false
	}
	ok, _ := e.Eligible.ClassAEligibleIdentity(ctx, in.HandleKind, in.Handle)
	return ok
}

// applyGate is AC11: class A is available only while the owner-opened gate is
// open. Reading the gate never fails open.
func (e Engine) applyGate(ctx context.Context, d Decision) Decision {
	if d.Class != ClassA {
		return d
	}
	if e.Gate != nil {
		if open, err := e.Gate.ClassAGateOpen(ctx); err == nil && open {
			return d
		}
	}
	d.Class = ClassB
	return d.withReason(ReasonClassAGateClosed)
}

// WhatsAppInput is a WhatsApp draft. Handle is the exact JID or LID that would
// be addressed, resolved server-side from an identity row or a chat; a thread
// token is only a read handle and is never decoded into one of these.
type WhatsAppInput struct {
	Kind       string // message, reply or reaction
	HandleKind string // whatsapp_jid or whatsapp_lid
	Handle     string
	IsGroup    bool
	IsSelfChat bool
}

// ClassifyWhatsApp classifies a WhatsApp draft. WhatsApp sending is disabled
// until MS-04, so nothing in this release creates one; the rule is here so the
// seam exists before any send task uses the identity join (C-00a-1).
//
//   - The owner's own chat is refused.
//   - A reaction is class G (owner approval, no auto-approve anywhere).
//   - A group is class B.
//   - A message or reply to a 1:1 chat is class A only if Eligibility says the
//     exact JID/LID is owner-confirmed or has outbound history in 90 days, and
//     the gate is open. An automatically joined identity is class B.
func (e Engine) ClassifyWhatsApp(ctx context.Context, in WhatsAppInput) Decision {
	if in.IsSelfChat {
		return Decision{Code: CodePolicyBlocked, Reasons: []string{ReasonSelfChat}}
	}
	if in.Handle == "" || (in.HandleKind != "whatsapp_jid" && in.HandleKind != "whatsapp_lid") {
		return Decision{Code: CodePolicyBlocked}
	}
	switch {
	case in.Kind == "reaction":
		return Decision{Class: ClassG, Reasons: []string{ReasonReaction}}
	case in.IsGroup:
		return Decision{Class: ClassB, Reasons: []string{ReasonGroup}}
	}
	d := Decision{Class: ClassA}
	if e.Eligible == nil {
		d.Class, d.Reasons = ClassB, []string{ReasonRecipientNotKnown}
		return d
	}
	if ok, route := e.Eligible.ClassAEligibleIdentity(ctx, in.HandleKind, in.Handle); !ok {
		d.Class, d.Reasons = ClassB, []string{ReasonRecipientNotKnown}
		if route == ReasonPriorContactUnknown {
			d.Reasons = append(d.Reasons, ReasonPriorContactUnknown)
		}
		return d
	}
	return e.applyGate(ctx, d)
}

func subset(a, of []string) bool {
	set := map[string]bool{}
	for _, x := range of {
		set[x] = true
	}
	for _, x := range a {
		if !set[x] {
			return false
		}
	}
	return true
}

func sameSet(a, b []string) bool {
	a, b = unique(a), unique(b)
	return len(a) == len(b) && subset(a, b)
}
