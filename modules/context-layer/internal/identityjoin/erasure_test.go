package identityjoin

import (
	"context"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
)

func (e *env) ledgerRows() (merges, items, audit int) {
	return e.count(`SELECT count(*) FROM person_merges`), e.count(`SELECT count(*) FROM person_merge_items`),
		e.count(`SELECT count(*) FROM identity_audit`)
}

func (e *env) mergedFixture() {
	ctx := context.Background()
	e.aliceContact()
	m := groupMsg(lidA, "", jidAlice, "ally")
	m.Text = "erase me"
	e.wa(m)
	e.drain(e.p)
	if _, err := e.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil { // makes an audit row
		e.t.Fatal(err)
	}
	if e.merges() != 1 {
		e.t.Fatal("fixture: no merge")
	}
}

// AC14 (C-00a-5): erasing the contact data that justified a join splits the
// merge, and erasing WhatsApp then leaves no person, identity, ledger or audit
// row behind.
func TestAC14ErasureCoversMergeLedgerAndRepointing(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.mergedFixture()
	contact := e.personOf("phone", phoneAlice)

	if _, err := e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorSource, Source: "contacts", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if e.hasIdentity("phone", phoneAlice) {
		t.Fatal("contact phone survived the purge")
	}
	if got := e.personOf("whatsapp_lid", lidA); got == contact {
		t.Fatal("WhatsApp identity still attached to the erased contact's person")
	}
	if e.docPerson("120363000000000001@g.us/M0001") == contact {
		t.Fatal("document still points at the erased contact's person")
	}
	if e.merges() != 0 {
		t.Fatal("a merge whose contact number was erased must be split")
	}

	counts, err := e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorSource, Source: "whatsapp", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if counts.Documents != 1 {
		t.Fatalf("counts %+v", counts)
	}
	m, i, a := e.ledgerRows()
	if m+i+a != 0 {
		t.Fatalf("artifacts left: merges=%d items=%d audit=%d", m, i, a)
	}
	if n := e.count(`SELECT count(*) FROM identities WHERE source='whatsapp'`); n != 0 {
		t.Fatalf("%d whatsapp identities left", n)
	}
	if n := e.count(`SELECT count(*) FROM people WHERE display_name IN ('ally')`); n != 0 {
		t.Fatal("push-name person left behind")
	}
}

// Erasing WhatsApp while the merge stands removes the emptied WhatsApp person,
// the ledger and the audit, and keeps the contact.
func TestAC14ErasingWhatsAppWhileMergedKeepsContactDropsArtifacts(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.mergedFixture()
	contact := e.personOf("phone", phoneAlice)
	people := e.count(`SELECT count(*) FROM people`)

	// Dry run first: same counts, nothing written.
	dry, err := e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorSource, Source: "whatsapp"})
	if err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT count(*) FROM people`) != people || e.merges() != 1 {
		t.Fatal("dry run wrote")
	}
	applied, err := e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorSource, Source: "whatsapp", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry != applied {
		t.Fatalf("dry %+v != apply %+v", dry, applied)
	}
	m, i, a := e.ledgerRows()
	if m+i+a != 0 {
		t.Fatalf("artifacts left: merges=%d items=%d audit=%d", m, i, a)
	}
	if e.personOf("phone", phoneAlice) != contact {
		t.Fatal("contact lost")
	}
	if e.count(`SELECT count(*) FROM people`) != people-1 {
		t.Fatalf("emptied WhatsApp person not removed: %d -> %d", people, e.count(`SELECT count(*) FROM people`))
	}
}
