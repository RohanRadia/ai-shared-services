package sendpolicy

import (
	"context"
	"slices"
	"testing"
)

// BUI-28 r15: a recipient whose corpus scan ran out of budget comes back from
// Eligibility as (false, "prior_contact_unknown"). The policy reads that as "no
// prior contact": class B (or whatever the other rules compute) with both
// recipient_not_known and prior_contact_unknown. A class A decision never
// carries it, and an E or a refusal stays as it was.

// r15Elig: known handles are eligible (owner_confirmed); unknown ones answer
// prior_contact_unknown; plainNew ones answer unknown_identity.
type r15Elig struct {
	known    map[string]bool
	plainNew map[string]bool
	calls    *int
}

func (f r15Elig) ClassAEligibleIdentity(_ context.Context, kind, value string) (bool, string) {
	if f.calls != nil {
		*f.calls++
	}
	switch {
	case f.known[value]:
		return true, "owner_confirmed"
	case f.plainNew[value]:
		return false, "unknown_identity"
	}
	return false, ReasonPriorContactUnknown
}

func r15Eng(known ...string) Engine {
	k := map[string]bool{}
	for _, h := range known {
		k[h] = true
	}
	return Engine{Eligible: r15Elig{known: k}, Gate: fakeGate{open: true}}
}

func TestBUI28R15_ReasonCode(t *testing.T) {
	if ReasonPriorContactUnknown != "prior_contact_unknown" {
		t.Fatalf("ReasonPriorContactUnknown = %q", ReasonPriorContactUnknown)
	}
}

func TestBUI28R15_EmailPriorContactUnknownIsClassBWithBothReasons(t *testing.T) {
	ctx := context.Background()
	want := []string{ReasonRecipientNotKnown, ReasonPriorContactUnknown}

	d := r15Eng().ClassifyEmail(ctx, EmailInput{Mode: "new", To: []string{alice}})
	if d.Class != ClassB || !slices.Equal(d.Reasons, want) || d.Routes != nil || d.Refused() {
		t.Fatalf("new recipient: %+v, want class B %v", d, want)
	}
	// A known recipient plus one whose scan timed out: still B with both.
	d = r15Eng(alice).ClassifyEmail(ctx, EmailInput{Mode: "new", To: []string{alice, bob}})
	if d.Class != ClassB || !slices.Equal(d.Reasons, want) || d.Routes != nil {
		t.Fatalf("mixed recipients: %+v", d)
	}
	// A plain unknown recipient: recipient_not_known only, as before.
	e := Engine{Eligible: r15Elig{plainNew: map[string]bool{alice: true}}, Gate: fakeGate{open: true}}
	d = e.ClassifyEmail(ctx, EmailInput{Mode: "new", To: []string{alice}})
	if d.Class != ClassB || !slices.Equal(d.Reasons, []string{ReasonRecipientNotKnown}) {
		t.Fatalf("plain unknown: %+v", d)
	}
	// Known recipients are class A with their routes and no new reason.
	d = r15Eng(alice, bob).ClassifyEmail(ctx, EmailInput{Mode: "new", To: []string{alice}, Cc: []string{bob}})
	if d.Class != ClassA || len(d.Reasons) != 0 || !slices.Equal(d.Routes, []string{"owner_confirmed", "owner_confirmed"}) {
		t.Fatalf("known recipients: %+v", d)
	}
	// Other demotions keep their reasons first; prior_contact_unknown follows
	// recipient_not_known only when the eligibility question was asked.
	d = r15Eng().ClassifyEmail(ctx, EmailInput{Mode: "reply", To: []string{alice}, Computed: []string{alice},
		SourceFrom: alice, HeadersKnown: false})
	if d.Class != ClassB || !slices.Equal(d.Reasons, []string{ReasonHeadersUnavailable}) {
		t.Fatalf("headers unavailable: %+v", d)
	}
}

func TestBUI28R15_EmailEAndRefusalsUnchanged(t *testing.T) {
	ctx := context.Background()
	calls := 0
	e := Engine{Eligible: r15Elig{calls: &calls}, Gate: fakeGate{open: true}}
	// Forward: class E, eligibility never asked.
	d := e.ClassifyEmail(ctx, EmailInput{Mode: "forward", To: []string{alice}})
	if d.Class != ClassE || !slices.Equal(d.Reasons, []string{ReasonForward}) {
		t.Fatalf("forward: %+v", d)
	}
	// Reply-all over three: class E.
	rcpt := []string{alice, bob, cara, dave}
	d = e.ClassifyEmail(ctx, EmailInput{Mode: "reply_all", To: rcpt, Computed: rcpt, SourceFrom: alice, HeadersKnown: true})
	if d.Class != ClassE || slices.Contains(d.Reasons, ReasonPriorContactUnknown) {
		t.Fatalf("reply_all over three: %+v", d)
	}
	if calls != 0 {
		t.Fatalf("eligibility asked %d times for class E drafts", calls)
	}
	// Bcc is still refused outright.
	if d := e.ClassifyEmail(ctx, EmailInput{Mode: "new", To: []string{alice}, Bcc: []string{bob}}); !d.Refused() || d.Code != CodePolicyBlocked {
		t.Fatalf("bcc: %+v", d)
	}
	// Attachments still need class A recipients: refused, both reasons listed.
	d = e.ClassifyEmail(ctx, EmailInput{Mode: "new", To: []string{alice}, HasAttachments: true})
	if !d.Refused() || !slices.Equal(d.Reasons, []string{ReasonAttachmentRequiresClassA, ReasonRecipientNotKnown, ReasonPriorContactUnknown}) {
		t.Fatalf("attachments: %+v", d)
	}
}

func TestBUI28R15_RecheckFailsClosed(t *testing.T) {
	ctx := context.Background()
	if routes, ok := r15Eng().RecheckClassA(ctx, []string{alice}, nil); ok || routes != nil {
		t.Fatalf("RecheckClassA on prior_contact_unknown: %v %v, want refusal", routes, ok)
	}
	in := WhatsAppInput{Kind: "message", HandleKind: "whatsapp_jid", Handle: "15550100501@s.whatsapp.net"}
	if r15Eng().RecheckClassAWhatsApp(ctx, in) {
		t.Fatal("RecheckClassAWhatsApp on prior_contact_unknown: eligible, want refusal")
	}
}

func TestBUI28R15_WhatsAppPriorContactUnknown(t *testing.T) {
	ctx := context.Background()
	const jid = "15550100501@s.whatsapp.net"
	in := WhatsAppInput{Kind: "message", HandleKind: "whatsapp_jid", Handle: jid}
	d := r15Eng().ClassifyWhatsApp(ctx, in)
	if d.Class != ClassB || !slices.Equal(d.Reasons, []string{ReasonRecipientNotKnown, ReasonPriorContactUnknown}) {
		t.Fatalf("whatsapp prior_contact_unknown: %+v", d)
	}
	if d := r15Eng(jid).ClassifyWhatsApp(ctx, in); d.Class != ClassA || len(d.Reasons) != 0 {
		t.Fatalf("whatsapp known: %+v", d)
	}
	e := Engine{Eligible: r15Elig{plainNew: map[string]bool{jid: true}}, Gate: fakeGate{open: true}}
	if d := e.ClassifyWhatsApp(ctx, in); d.Class != ClassB || !slices.Equal(d.Reasons, []string{ReasonRecipientNotKnown}) {
		t.Fatalf("whatsapp plain unknown: %+v", d)
	}
	// Reactions and groups never ask.
	if d := r15Eng().ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "reaction", HandleKind: "whatsapp_jid", Handle: jid}); d.Class != ClassG {
		t.Fatalf("reaction: %+v", d)
	}
	if d := r15Eng().ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "message", HandleKind: "whatsapp_jid", Handle: jid, IsGroup: true}); d.Class != ClassB || slices.Contains(d.Reasons, ReasonPriorContactUnknown) {
		t.Fatalf("group: %+v", d)
	}
}
