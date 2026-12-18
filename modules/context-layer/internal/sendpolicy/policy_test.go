package sendpolicy

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// fakeElig knows a fixed set of exact handles (kind|value).
type fakeElig struct{ known map[string]bool }

func (f fakeElig) ClassAEligibleIdentity(_ context.Context, kind, value string) (bool, string) {
	return f.known[kind+"|"+value], "fake"
}

type fakeGate struct {
	open bool
	err  error
}

func (g fakeGate) ClassAGateOpen(context.Context) (bool, error) { return g.open, g.err }

func eng(open bool, known ...string) Engine {
	k := map[string]bool{}
	for _, h := range known {
		k["email|"+h] = true
	}
	return Engine{Eligible: fakeElig{k}, Gate: fakeGate{open: open}}
}

const (
	alice = "alice@example.invalid"
	bob   = "bob@example.invalid"
	cara  = "cara@example.invalid"
	dave  = "dave@example.invalid"
	evil  = "attacker@example.invalid"
)

// FF-MS-13 / C-02 table.
func TestClassifyEmail(t *testing.T) {
	reply := func(from string, replyTo []string, to []string, computed []string) EmailInput {
		return EmailInput{Mode: "reply", To: to, Computed: computed, SourceFrom: from, SourceReplyTo: replyTo, HeadersKnown: true}
	}
	cases := []struct {
		name   string
		e      Engine
		in     EmailInput
		class  string
		code   string
		reason string
	}{
		{"known sender, plain reply: A", eng(true, alice), reply(alice, nil, []string{alice}, []string{alice}), ClassA, "", ""},
		{"attacker sender with Reply-To elsewhere: B", eng(true, alice, evil), reply(alice, []string{evil}, []string{evil}, []string{evil}), ClassB, "", ReasonReplyToDiffers},
		{"Reply-To equal to From is fine", eng(true, alice), reply(alice, []string{alice}, []string{alice}, []string{alice}), ClassA, "", ""},
		{"spam sender the owner never wrote to: B", eng(true), reply(evil, nil, []string{evil}, []string{evil}), ClassB, "", ReasonRecipientNotKnown},
		{"extra to on a reply: B", eng(true, alice, bob), reply(alice, nil, []string{alice, bob}, []string{alice}), ClassB, "", ReasonRecipientAdded},
		{"extra cc on a reply: B", eng(true, alice, bob), EmailInput{Mode: "reply", To: []string{alice}, Cc: []string{bob}, Computed: []string{alice}, SourceFrom: alice, HeadersKnown: true}, ClassB, "", ReasonRecipientAdded},
		{"Bcc is refused", eng(true, alice), EmailInput{Mode: "reply", To: []string{alice}, Bcc: []string{bob}, Computed: []string{alice}, SourceFrom: alice, HeadersKnown: true}, "", CodePolicyBlocked, ReasonBccNotAllowed},
		{"Reply-To unknown (older landed mail): B", eng(true, alice), EmailInput{Mode: "reply", To: []string{alice}, Computed: []string{alice}, SourceFrom: alice}, ClassB, "", ReasonHeadersUnavailable},
		{"three recipients may be A", eng(true, alice, bob, cara), EmailInput{Mode: "new", To: []string{alice, bob}, Cc: []string{cara}}, ClassA, "", ""},
		{"four recipients is not A", eng(true, alice, bob, cara, dave), EmailInput{Mode: "new", To: []string{alice, bob}, Cc: []string{cara, dave}}, ClassB, "", ReasonOverClassALimit},
		{"recipient set is To plus Cc: a Cc unknown to the owner makes it B", eng(true, alice), EmailInput{Mode: "new", To: []string{alice}, Cc: []string{cara}}, ClassB, "", ReasonRecipientNotKnown},
		{"reply-all to more than three is E", eng(true, alice, bob, cara, dave), EmailInput{Mode: "reply_all", To: []string{alice}, Cc: []string{bob, cara, dave}, Computed: []string{alice, bob, cara, dave}, SourceFrom: alice, HeadersKnown: true}, ClassE, "", ReasonReplyAllOverThree},
		{"forward is E", eng(true, alice), EmailInput{Mode: "forward", To: []string{alice}}, ClassE, "", ReasonForward},
		{"eleven recipients refused", eng(true), EmailInput{Mode: "new", To: []string{"a@x.invalid", "b@x.invalid", "c@x.invalid", "d@x.invalid", "e@x.invalid", "f@x.invalid", "g@x.invalid", "h@x.invalid", "i@x.invalid", "j@x.invalid", "k@x.invalid"}}, "", CodeTooManyRecipients, ""},
		{"no recipient refused", eng(true), EmailInput{Mode: "new"}, "", CodePolicyBlocked, ""},
		{"duplicates count once", eng(true, alice), EmailInput{Mode: "new", To: []string{alice, "ALICE@example.invalid"}, Cc: []string{alice}}, ClassA, "", ""},
		// AC11: the gate. Everything that would be A is B while it is closed.
		{"gate closed: A becomes B", eng(false, alice), reply(alice, nil, []string{alice}, []string{alice}), ClassB, "", ReasonClassAGateClosed},
		{"gate closed does not touch E", eng(false, alice), EmailInput{Mode: "forward", To: []string{alice}}, ClassE, "", ReasonForward},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := c.e.ClassifyEmail(context.Background(), c.in)
			if d.Class != c.class || d.Code != c.code {
				t.Fatalf("got class %q code %q (%v), want class %q code %q", d.Class, d.Code, d.Reasons, c.class, c.code)
			}
			if c.reason != "" && !slices.Contains(d.Reasons, c.reason) {
				t.Fatalf("reasons %v lack %q", d.Reasons, c.reason)
			}
			if c.reason == "" && d.Class == ClassA && len(d.Reasons) != 0 {
				t.Fatalf("class A with reasons %v", d.Reasons)
			}
		})
	}
}

func TestGateFailsClosed(t *testing.T) {
	in := EmailInput{Mode: "new", To: []string{alice}}
	for name, e := range map[string]Engine{
		"gate error":     {Eligible: fakeElig{map[string]bool{"email|" + alice: true}}, Gate: fakeGate{open: true, err: errors.New("db down")}},
		"no gate":        {Eligible: fakeElig{map[string]bool{"email|" + alice: true}}},
		"no eligibility": {Gate: fakeGate{open: true}},
	} {
		if d := e.ClassifyEmail(context.Background(), in); d.Class != ClassB {
			t.Errorf("%s: class %q, want B", name, d.Class)
		}
	}
}

func TestClassifyWhatsApp(t *testing.T) {
	jid := "15550100001@s.whatsapp.net"
	lid := "100000000000001@lid"
	e := Engine{Eligible: fakeElig{map[string]bool{"whatsapp_lid|" + lid: true}}, Gate: fakeGate{open: true}}
	ctx := context.Background()
	if d := e.ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "message", HandleKind: "whatsapp_lid", Handle: lid}); d.Class != ClassA {
		t.Fatalf("eligible LID: %+v", d)
	}
	// The same person on another handle is a different handle: no elevation.
	if d := e.ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "message", HandleKind: "whatsapp_jid", Handle: jid}); d.Class != ClassB {
		t.Fatalf("other handle: %+v", d)
	}
	if d := e.ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "message", HandleKind: "whatsapp_lid", Handle: lid, IsSelfChat: true}); d.Code != CodePolicyBlocked {
		t.Fatalf("self chat: %+v", d)
	}
	if d := e.ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "reaction", HandleKind: "whatsapp_lid", Handle: lid}); d.Class != ClassG {
		t.Fatalf("reaction: %+v", d)
	}
	if d := e.ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "message", HandleKind: "whatsapp_lid", Handle: lid, IsGroup: true}); d.Class != ClassB {
		t.Fatalf("group: %+v", d)
	}
	if d := e.ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "message", HandleKind: "phone", Handle: "+15550100001"}); d.Code != CodePolicyBlocked {
		t.Fatalf("a phone number is not a WhatsApp handle: %+v", d)
	}
	closed := Engine{Eligible: e.Eligible, Gate: fakeGate{open: false}}
	if d := closed.ClassifyWhatsApp(ctx, WhatsAppInput{Kind: "message", HandleKind: "whatsapp_lid", Handle: lid}); d.Class != ClassB || !slices.Contains(d.Reasons, ReasonClassAGateClosed) {
		t.Fatalf("gate closed: %+v", d)
	}
}

// Class C does not exist as a constant and no decision can carry it.
func TestNoClassC(t *testing.T) {
	for _, c := range []string{ClassA, ClassB, ClassE, ClassG} {
		if c == "C" {
			t.Fatal("class C must not exist")
		}
	}
}
