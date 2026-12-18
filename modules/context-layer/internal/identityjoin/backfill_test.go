package identityjoin

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"

	"github.com/example-org/ai-context-layer/internal/payload"
)

// AC6: the backfill is a dry run unless told to apply, reports counts only,
// is idempotent, never attaches an unknown LID to someone else, uses only a
// SenderAlt that is a phone JID for old rows, and is reversible by un-merge.
func TestAC6BackfillDryRunApplyIdempotentReversible(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	old := e.processor(noJoin{}) // rows processed before MS-00a: no join happened
	contact := func() {
		e.contact("card-alice", "Alice Example", []string{"+1 555 010 0001"}, []string{"alice@example.test"})
		e.drain(old)
	}
	contact()
	e.wa(groupMsg(lidA, jidAlice, "", "ally"))                            // old row with a phone-JID alt: joinable
	e.wa(groupMsg(lidUnknown, "", "", "Alice Example"))                   // unknown LID, same push name as the contact
	e.wa(groupMsg("100000000000003@lid", "200000000000003@lid", "", "x")) // LID alt is not a phone: ignored
	e.wa(groupMsg("100000000000004@lid", jidBob, jidCara, "y"))           // disagreement
	e.wa(payload.WhatsApp{SenderJID: "owner@lid", FromMe: true, Text: "mine"})
	e.drain(old)

	people := e.count(`SELECT count(*) FROM people`)
	idents := e.count(`SELECT count(*) FROM identities`)

	dry, err := e.proc.BackfillSenderJoins(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	// The LID person and the person made from its phone-JID alt are both
	// WhatsApp-only and both move onto the contact: two merges, one sender.
	if dry.Proposed != 2 || dry.Senders != 4 {
		t.Fatalf("dry-run report %+v", dry)
	}
	if dry.Refused["lid_pn_conflict"] != 1 || dry.NoPhone != 2 {
		t.Fatalf("refusal codes %+v", dry)
	}
	if e.count(`SELECT count(*) FROM people`) != people || e.count(`SELECT count(*) FROM identities`) != idents || e.merges() != 0 {
		t.Fatal("dry run changed the database")
	}
	// The artifact is counts only: no phone-length digits, no JID.
	b, _ := json.Marshal(dry)
	if regexp.MustCompile(`[0-9]{7,}|@|\+`).Match(b) {
		t.Fatalf("dry-run report carries an identifier: %s", b)
	}

	applied, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Proposed != 2 || e.merges() != 2 {
		t.Fatalf("apply %+v merges=%d", applied, e.merges())
	}
	cp := e.personOf("phone", phoneAlice)
	if e.personOf("whatsapp_lid", lidA) != cp {
		t.Fatal("old row not joined onto the contact")
	}
	if e.personOf("whatsapp_lid", lidUnknown) == cp {
		t.Fatal("unknown LID attached to the contact")
	}
	if e.hasIdentity("phone", phoneBob) || e.hasIdentity("phone", phoneCara) {
		t.Fatal("conflicting row wrote a phone")
	}
	peopleAfter := e.count(`SELECT count(*) FROM people`)

	second, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if second.Proposed != 0 || second.Already != 1 || e.merges() != 2 || e.count(`SELECT count(*) FROM person_merges`) != 2 ||
		e.count(`SELECT count(*) FROM people`) != peopleAfter {
		t.Fatalf("second run is not a no-op: %+v", second)
	}

	// Reversible by the owner path; the backfill then leaves the split alone.
	rows, err := e.adm.Pool.Query(ctx, `SELECT id, origin FROM person_merges`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for rows.Next() {
		var id, origin string
		if err := rows.Scan(&id, &origin); err != nil {
			t.Fatal(err)
		}
		if origin != "backfill" {
			t.Fatalf("origin %s", origin)
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if _, err := e.own.UnmergePeople(ctx, mustUUID(t, id)); err != nil {
			t.Fatal(err)
		}
	}
	if e.personOf("whatsapp_lid", lidA) == cp || e.personOf("whatsapp_jid", jidAlice) == cp {
		t.Fatal("not restored")
	}
	third, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if third.Proposed != 0 || third.Refused["owner_split"] != 1 || e.merges() != 0 {
		t.Fatalf("backfill re-made a split merge: %+v", third)
	}
}
