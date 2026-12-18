package identityjoin

import (
	"context"
	"testing"

	"github.com/example-org/ai-context-layer/internal/sendpolicy"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-02 AC6d (Architect 53-r1 M2, ADR-0013 C-1): the email-only class A route "a
// live CardDAV card lists exactly this address". No owner confirm and no
// outbound history are set up in any of these tests, so the card is the only
// thing that can make an address eligible. Fake data only.

const (
	cardAddr   = "carol@example.invalid"
	otherAddr  = "carol.work@example.invalid"
	lookalike  = "carol@example.invalid.attacker.invalid"
	cardUID    = "card-carol"
	cardPerson = "Carol Example"
)

func (c *classAEnv) email(to ...string) sendpolicy.Decision {
	return c.pol.ClassifyEmail(context.Background(), sendpolicy.EmailInput{Mode: "new", To: to})
}

func (c *classAEnv) card(emails ...string) {
	c.t.Helper()
	c.contact(cardUID, cardPerson, []string{phoneAlice}, emails)
	c.drain(c.p)
}

// (i) a live card lists the address, nothing else counts: class A with the
// email_in_contacts route.
func TestMS02AC6dLiveCardMakesAnEmailClassA(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	if ok, why := c.mcp.ClassAEligibleIdentity(ctx, "email", cardAddr); !ok || why != store.ClassAEmailInContacts {
		t.Fatalf("eligible=%v reason=%q", ok, why)
	}
	d := c.email(cardAddr)
	if d.Class != sendpolicy.ClassA || len(d.Routes) != 1 || d.Routes[0] != store.ClassAEmailInContacts {
		t.Fatalf("decision %+v", d)
	}
	// Upper case in the draft is the same canonical address; the other class A
	// rules still apply (a fourth recipient takes it to B).
	if ok, _ := c.mcp.ClassAEligibleIdentity(ctx, "email", "Carol@Example.Invalid"); !ok {
		t.Fatal("case folding failed")
	}
	if d := c.email(cardAddr, "a@example.invalid", "b@example.invalid", "c@example.invalid"); d.Class == sendpolicy.ClassA {
		t.Fatalf("four recipients stayed class A: %+v", d)
	}
	// Nothing was owner-confirmed and nothing was sent.
	if n := c.count(`SELECT count(*) FROM identities WHERE owner_confirmed_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d owner confirmations", n)
	}
}

// (ii) the address is on no live card: this path does not apply. A name, a
// domain, a prefix or a look-alike of a listed address is not a match.
func TestMS02AC6dAddressOnNoCardIsNotEligible(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	for _, a := range []string{"nobody@example.invalid", lookalike, "carol@example.invalid.", "arol@example.invalid", "carol+tag@example.invalid", otherAddr} {
		if ok, why := c.mcp.ClassAEligibleIdentity(ctx, "email", a); ok {
			t.Errorf("%s eligible (%s)", a, why)
		}
	}
	if d := c.email("nobody@example.invalid"); d.Class != sendpolicy.ClassB || len(d.Routes) != 0 {
		t.Fatalf("decision %+v", d)
	}
}

// (iii) a deleted card stops counting. The real path: tombstone_source_item (011)
// removes the raw row, the document cascades, and a tombstones row is left.
func TestMS02AC6dTombstonedCardStopsCounting(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	if ok, _ := c.mcp.ClassAEligibleIdentity(ctx, "email", cardAddr); !ok {
		t.Fatal("setup: the live card did not count")
	}
	w := testutil.OpenRole(t, "context_writer", 2)
	if found, err := w.TombstoneSourceItem(ctx, "contacts", cardUID); err != nil || !found {
		t.Fatalf("tombstone: %v %v", found, err)
	}
	if n := c.count(`SELECT count(*) FROM documents WHERE source = 'contacts'`); n != 0 {
		t.Fatalf("%d contacts documents remain", n)
	}
	if n := c.count(`SELECT count(*) FROM tombstones WHERE source = 'contacts'`); n != 1 {
		t.Fatalf("%d tombstones", n)
	}
	if ok, why := c.mcp.ClassAEligibleIdentity(ctx, "email", cardAddr); ok {
		t.Fatalf("a tombstoned card still counts (%s)", why)
	}
	if d := c.email(cardAddr); d.Class != sendpolicy.ClassB {
		t.Fatalf("decision %+v", d)
	}
	// The person and identity rows survive a card deletion (011), and they do
	// not make the address eligible: only a live card does.
	if !c.hasIdentity("email", cardAddr) {
		t.Fatal("setup: the identity row was expected to survive the tombstone")
	}
}

// (iv) another address on the same person (or a merge) does not count. The
// card lists only cardAddr; otherAddr is made the same person's identity by
// hand, and by a WhatsApp merge onto the card's person.
func TestMS02AC6dAnotherAddressOfTheSamePersonDoesNotCount(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	person := c.personOf("email", cardAddr)
	if _, err := c.adm.Pool.Exec(ctx, `INSERT INTO identities (person_id, kind, value, source, confirmed)
		VALUES ($1, 'email', $2, 'email', true)`, person, otherAddr); err != nil {
		t.Fatal(err)
	}
	// A WhatsApp-only sender merged onto the card's person through the phone.
	c.wa(groupMsg(lidA, "", jidAlice, "ally"))
	c.drain(c.p)
	if c.merges() != 1 {
		t.Fatal("setup: no merge onto the card's person")
	}
	if ok, why := c.mcp.ClassAEligibleIdentity(ctx, "email", otherAddr); ok {
		t.Fatalf("a sibling address of the card's person is eligible (%s)", why)
	}
	if d := c.email(otherAddr); d.Class != sendpolicy.ClassB {
		t.Fatalf("decision %+v", d)
	}
	if d := c.email(cardAddr, otherAddr); d.Class != sendpolicy.ClassB {
		t.Fatalf("one eligible and one sibling recipient: %+v", d)
	}
}

// (v) the same string is not eligible for a WhatsApp kind, and a card never
// makes a JID or LID eligible.
func TestMS02AC6dCardAddressIsNotEligibleForWhatsAppKinds(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.card(cardAddr)
	for _, kind := range []string{"whatsapp_jid", "whatsapp_lid", "phone"} {
		if ok, why := c.mcp.ClassAEligibleIdentity(ctx, kind, cardAddr); ok {
			t.Errorf("%s: the card address is eligible (%s)", kind, why)
		}
	}
	// The card's phone number does not make a WhatsApp handle eligible either.
	if d := c.classify("whatsapp_jid", jidAlice); d.Class != sendpolicy.ClassB {
		t.Fatalf("a JID of the card's phone: %+v", d)
	}
	if ok, why := c.mcp.ClassAEligibleIdentity(ctx, "email", cardAddr); !ok || why != store.ClassAEmailInContacts {
		t.Fatalf("the email route itself: %v %s", ok, why)
	}
}
