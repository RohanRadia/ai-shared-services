package identityjoin

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/waid"
)

func groupMsg(sender, alt, pn, push string) payload.WhatsApp {
	return payload.WhatsApp{SenderJID: sender, SenderAlt: alt, SenderPN: pn, PushName: push}
}

// AC7: a LID group sender that maps to a unique phone JID matching a CardDAV
// phone shares the contact's person, for display and search, and is not
// confirmed (so not class A).
func TestAC7LIDGroupSenderJoinsContact(t *testing.T) {
	e := newEnv(t)
	contact := e.aliceContact()
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)

	if got := e.personOf("whatsapp_lid", lidA); got != contact {
		t.Fatalf("LID person %v, want the contact's person %v", got, contact)
	}
	if got := e.docPerson("120363000000000001@g.us/M0001"); got != contact {
		t.Fatalf("document person %v, want %v", got, contact)
	}
	if e.merges() != 1 {
		t.Fatalf("merges=%d, want 1 recorded", e.merges())
	}
	if e.confirmed("whatsapp_lid", lidA) {
		t.Fatal("a join must not confirm the identity")
	}
	var name string
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT display_name FROM people WHERE id=$1`, contact).Scan(&name); err != nil || name != "Alice Example" {
		t.Fatalf("contact person display %q err %v: the merge must go ONTO the contact, never the reverse", name, err)
	}
	ok, reason := e.adm.ClassAEligibleIdentity(context.Background(), "whatsapp_lid", lidA)
	if ok {
		t.Fatalf("AC13(i): auto-join must not be class A eligible (%s)", reason)
	}
}

// The same join when the card arrives after the WhatsApp message.
func TestContactArrivingAfterWhatsAppJoinsOntoTheContact(t *testing.T) {
	e := newEnv(t)
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)
	lidPerson := e.personOf("whatsapp_lid", lidA)
	if !e.hasIdentity("phone", phoneAlice) {
		t.Fatal("derived phone row should be recorded when nobody holds the number")
	}
	contact := e.aliceContact()
	if contact == lidPerson {
		t.Fatal("the card must get its own person, never the WhatsApp person")
	}
	if got := e.personOf("whatsapp_lid", lidA); got != contact {
		t.Fatalf("LID person %v, want contact %v", got, contact)
	}
	var origin, reason string
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT origin, reason FROM person_merges`).Scan(&origin, &reason); err != nil || origin != "contact_arrival" {
		t.Fatalf("origin %q reason %q err %v", origin, reason, err)
	}
	// Under the default MergeDocMoveLimit (0), existing documents stay on the
	// source person and the merge is recorded as phone_match_docs_deferred.
	if reason != store.MergeReasonDocsDeferred {
		t.Fatalf("reason %q, want %q", reason, store.MergeReasonDocsDeferred)
	}
	if e.docPerson("120363000000000001@g.us/M0001") != lidPerson {
		t.Fatal("existing document should stay on source person when deferred under default limit 0")
	}
}

// AC3 / AC9: GetPNForLID and SenderAlt disagree -> no merge, no phone row.
func TestAC9LIDAndAltDisagreeRefusesToMerge(t *testing.T) {
	e := newEnv(t)
	contact := e.aliceContact()
	e.wa(groupMsg(lidA, jidBob, jidAlice, "x"))
	e.drain(e.p)
	if e.personOf("whatsapp_lid", lidA) == contact || e.personOf("whatsapp_jid", jidBob) == contact {
		t.Fatal("conflicting phone JIDs must not merge")
	}
	if e.merges() != 0 || e.hasIdentity("phone", phoneBob) {
		t.Fatal("conflict must write no merge and no phone identity")
	}
}

// AC9: malformed JIDs, and digits that only look like a number.
func TestAC9MalformedJIDsAndNoDigitsOnlyGuess(t *testing.T) {
	e := newEnv(t)
	contact := e.aliceContact()
	cases := []payload.WhatsApp{
		groupMsg(lidA, "", "07700900001@s.whatsapp.net", ""),    // national form, no country code
		groupMsg(lidB, "", "abc15550100001@s.whatsapp.net", ""), // not digits
		groupMsg("15550100001@lid", "", "", ""),                 // digits in a LID are not a phone
		groupMsg("15550100001", "", "", ""),                     // bare digits, no server
		groupMsg("15550100001:12@lid", "", "", ""),              // device LID
		groupMsg("100000000000007@lid", "", "+15550100001", ""), // '+' form, not a JID
	}
	for _, c := range cases {
		e.wa(c)
	}
	e.drain(e.p)
	if n := e.merges(); n != 0 {
		t.Fatalf("merges=%d, want 0", n)
	}
	if n := e.count(`SELECT count(*) FROM identities WHERE person_id=$1`, contact); n != 2 {
		// the card's e-mail identity lives on another person; the phone person holds exactly its phone
		if n != 1 {
			t.Fatalf("contact person identities=%d", n)
		}
	}
	if e.hasIdentity("phone", "+7700900001") || e.hasIdentity("phone", "07700900001") {
		t.Fatal("a digits-only guess was written as a phone identity")
	}
}

// AC5 / AC9: an unknown LID stays on its own unconfirmed person, even when its
// push name equals a contact's name. Push name is never a merge key.
func TestAC5UnknownLIDStaysSeparateAndPushNameIsNotAKey(t *testing.T) {
	e := newEnv(t)
	contact := e.aliceContact()
	e.wa(groupMsg(lidUnknown, "", "", "Alice Example"))
	e.drain(e.p)
	p := e.personOf("whatsapp_lid", lidUnknown)
	if p == contact {
		t.Fatal("unknown LID attached to a contact on push name")
	}
	if e.confirmed("whatsapp_lid", lidUnknown) {
		t.Fatal("push name must not confirm")
	}
	if e.merges() != 0 || e.count(`SELECT count(*) FROM identities WHERE kind='phone' AND source='whatsapp'`) != 0 {
		t.Fatal("no phone, so no join and no derived phone")
	}
}

// AC9: a number that is on two cards under different names is ambiguous.
func TestAC9SharedPhoneAcrossContactsRefuses(t *testing.T) {
	e := newEnv(t)
	e.contact("card-1", "Alice Example", []string{"+1 555 010 0001"}, []string{"a1@example.test"})
	e.contact("card-2", "Alicia Other", []string{"+1 555 010 0001"}, []string{"a2@example.test"})
	e.drain(e.p)
	e.wa(groupMsg(lidA, "", jidAlice, "x"))
	e.drain(e.p)
	if e.merges() != 0 {
		t.Fatal("ambiguous phone must not merge")
	}
	if e.personOf("whatsapp_lid", lidA) == e.personOf("phone", phoneAlice) {
		t.Fatal("LID attached to an ambiguous contact")
	}
}

// A person that is not WhatsApp-only is never moved.
func TestPersonWithOtherIdentitiesIsNotMoved(t *testing.T) {
	e := newEnv(t)
	e.aliceContact()
	e.wa(groupMsg(lidA, "", "", "x"))
	e.drain(e.p)
	w := e.personOf("whatsapp_lid", lidA)
	if _, err := e.adm.Pool.Exec(context.Background(),
		`INSERT INTO identities (person_id, kind, value, source) VALUES ($1,'email','someone@example.test','email')`, w); err != nil {
		t.Fatal(err)
	}
	e.wa(groupMsg(lidA, "", jidAlice, "x"))
	e.drain(e.p)
	if e.merges() != 0 || e.personOf("whatsapp_lid", lidA) != w {
		t.Fatal("a person with an e-mail identity was merged")
	}
}

// Re-processing and a redelivery do not make a second merge or person.
func TestJoinIsIdempotent(t *testing.T) {
	e := newEnv(t)
	e.aliceContact()
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)
	people := e.count(`SELECT count(*) FROM people`)
	if _, err := e.adm.Pool.Exec(context.Background(), `UPDATE raw_items SET process_status='pending', claim_token=NULL`); err != nil {
		t.Fatal(err)
	}
	e.drain(e.p)
	if e.merges() != 1 || e.count(`SELECT count(*) FROM person_merges`) != 1 || e.count(`SELECT count(*) FROM people`) != people {
		t.Fatal("second pass changed merges or people")
	}
}

// AC4: the display name of a WhatsApp-created person follows the name order,
// and none of it confirms anything.
func TestAC4NameOrderAndNoConfirmation(t *testing.T) {
	e := newEnv(t)
	m := groupMsg(lidA, "", "", "pushy")
	m.SenderContactName = "Address Book Name"
	e.wa(m)
	e.wa(groupMsg(lidB, "", "", "Only Push"))
	e.drain(e.p)
	for lid, want := range map[string]string{lidA: "Address Book Name", lidB: "Only Push"} {
		var name string
		if err := e.adm.Pool.QueryRow(context.Background(),
			`SELECT p.display_name FROM people p JOIN identities i ON i.person_id=p.id WHERE i.value=$1`, lid).Scan(&name); err != nil || name != want {
			t.Fatalf("display %q, want %q (err %v)", name, want, err)
		}
		if e.confirmed("whatsapp_lid", lid) {
			t.Fatal("name confirmed an identity")
		}
	}
}

// AC13(iii): a WhatsApp-only person with a derived phone and no contact is
// never class A; nor is a phone-kind row; only an owner confirm of that exact
// identity is (and un-merge drops it).
func TestAC13ClassAEligibilityIsOwnerConfirmOnly(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.wa(groupMsg(lidA, "", jidCara, "cara"))
	e.drain(e.p)
	if !e.hasIdentity("phone", phoneCara) {
		t.Fatal("expected a derived phone row")
	}
	for _, c := range [][2]string{{"whatsapp_lid", lidA}, {"phone", phoneCara}, {"whatsapp_lid", "nobody@lid"}} {
		if ok, _ := e.adm.ClassAEligibleIdentity(ctx, c[0], c[1]); ok {
			t.Fatalf("AC13(iii): %s must not be eligible", c[0])
		}
	}
	// A confirmed=true flag without an owner action is still not eligible.
	if _, err := e.adm.Pool.Exec(ctx, `UPDATE identities SET confirmed=true WHERE value=$1`, lidA); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.adm.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); ok {
		t.Fatal("confirmed alone must not satisfy class A")
	}
	if _, err := e.adm.Pool.Exec(ctx, `UPDATE identities SET confirmed=false WHERE value=$1`, lidA); err != nil {
		t.Fatal(err)
	}
	if _, err := e.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil {
		t.Fatal(err)
	}
	if ok, why := e.adm.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); !ok || why != "owner_confirmed" {
		t.Fatalf("after owner confirm: %v %s", ok, why)
	}
	// Only that exact identity.
	e.wa(groupMsg(lidB, "", "", "b"))
	e.drain(e.p)
	if ok, _ := e.adm.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidB); ok {
		t.Fatal("confirm leaked to another identity")
	}
	if _, err := e.own.ConfirmIdentity(ctx, "phone", phoneCara); err == nil {
		t.Fatal("only WhatsApp identities may be owner-confirmed")
	}
}

// The processor role cannot mark an identity owner-confirmed.
func TestProcessorCannotSetOwnerConfirmed(t *testing.T) {
	e := newEnv(t)
	e.wa(groupMsg(lidA, "", "", "x"))
	e.drain(e.p)
	_, err := e.proc.Pool.Exec(context.Background(), `UPDATE identities SET owner_confirmed_at = now()`)
	if err == nil {
		t.Fatal("context_processor must not be able to write owner_confirmed_at")
	}
	if _, err := e.proc.Pool.Exec(context.Background(), `UPDATE identities SET confirmed = true WHERE value=$1`, lidA); err != nil {
		t.Fatalf("processor lost the grants it needs: %v", err)
	}
}

// AC12 (and AC13 ii): merge, owner confirm, un-merge; the LID returns to its
// own unconfirmed person, documents return, class A no longer applies, the
// audit holds codes and ids only, and the next ingest does not re-merge.
func TestAC12UnmergeRestoresAndDropsClassA(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	contact := e.aliceContact()
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)
	w := e.adm
	var mergeID uuid.UUID
	var from uuid.UUID
	if err := w.Pool.QueryRow(ctx, `SELECT id, from_person FROM person_merges`).Scan(&mergeID, &from); err != nil {
		t.Fatal(err)
	}
	if _, err := e.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil {
		t.Fatal(err)
	}
	if ok, _ := w.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); !ok {
		t.Fatal("AC13(ii): owner-confirmed identity should be eligible")
	}
	res, err := e.own.UnmergePeople(ctx, mergeID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Identities == 0 || res.Documents == 0 {
		t.Fatalf("nothing restored: %+v", res)
	}
	if got := e.personOf("whatsapp_lid", lidA); got != from || got == contact {
		t.Fatalf("LID person %v, want its own %v", got, from)
	}
	if e.docPerson("120363000000000001@g.us/M0001") != from {
		t.Fatal("document not returned")
	}
	if e.confirmed("whatsapp_lid", lidA) {
		t.Fatal("un-merge must leave the identity unconfirmed")
	}
	if ok, _ := w.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); ok {
		t.Fatal("class A must not apply after un-merge")
	}
	if _, err := e.own.UnmergePeople(ctx, mergeID); err == nil {
		t.Fatal("second un-merge must fail")
	}
	// A message from the same LID later lands on the restored person and the
	// join is not re-made (the owner split it).
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)
	if e.personOf("whatsapp_lid", lidA) != from || e.merges() != 0 {
		t.Fatal("ingest re-made a merge the owner split")
	}
	// Audit: codes and ids only.
	rows, err := w.Pool.Query(ctx, `SELECT action, code FROM identity_audit ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var a, c string
		if err := rows.Scan(&a, &c); err != nil {
			t.Fatal(err)
		}
		n++
		if waid.LooksLikeIdentifier(a + c) {
			t.Fatalf("audit row carries an identifier: %s %s", a, c)
		}
	}
	if n != 2 {
		t.Fatalf("audit rows=%d, want confirm + unmerge", n)
	}
}

// AC8: titles are as before: group name, else push name, else chat JID.
func TestAC8TitlesUnchanged(t *testing.T) {
	cases := []struct {
		m    payload.WhatsApp
		want string
	}{
		{payload.WhatsApp{ChatJID: jidBob, ChatName: "Bob", PushName: "bobby", SenderJID: jidBob}, "Bob"},
		{payload.WhatsApp{ChatJID: jidBob, PushName: "bobby", SenderJID: jidBob}, "bobby"},
		{payload.WhatsApp{ChatJID: jidBob, SenderJID: jidBob}, jidBob},
		{payload.WhatsApp{ChatJID: group, ChatName: "Flat", PushName: "p", SenderJID: lidA}, "Flat"},
	}
	for _, c := range cases {
		doc, _, err := wan.Normalize(mustJSON(c.m))
		if err != nil || doc.Title != c.want {
			t.Fatalf("title %q want %q err %v", doc.Title, c.want, err)
		}
	}
}

// Regression (r107): contacts documents whose metadata->'phones' is JSON null
// or a JSON scalar string must not break contactsHoldingPhone / WhatsApp joins
// with SQLSTATE 22023 ("cannot extract elements from a scalar").
func TestContactGuardIgnoresNullAndScalarPhones(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	contact := e.aliceContact()

	// Seed two cards whose metadata->'phones' are JSON null and a JSON string scalar,
	// matching the 57 production cards written before the normalizer emitted [].
	e.contact("card-null-phones", "Null Phones", nil, []string{"nullphones@example.test"})
	e.contact("card-scalar-phone", "Scalar Phone", nil, []string{"scalarphone@example.test"})
	e.drain(e.p)
	if _, err := e.adm.Pool.Exec(ctx,
		`UPDATE documents SET metadata = jsonb_set(metadata, '{phones}', 'null'::jsonb)
		 WHERE source = 'contacts' AND source_id = 'card-null-phones'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.adm.Pool.Exec(ctx,
		`UPDATE documents SET metadata = jsonb_set(metadata, '{phones}', '"+15550100099"'::jsonb)
		 WHERE source = 'contacts' AND source_id = 'card-scalar-phone'`); err != nil {
		t.Fatal(err)
	}
	var nullType, scalarType string
	if err := e.adm.Pool.QueryRow(ctx,
		`SELECT jsonb_typeof(metadata->'phones') FROM documents WHERE source='contacts' AND source_id='card-null-phones'`).Scan(&nullType); err != nil || nullType != "null" {
		t.Fatalf("card-null-phones typeof=%q err=%v, want null", nullType, err)
	}
	if err := e.adm.Pool.QueryRow(ctx,
		`SELECT jsonb_typeof(metadata->'phones') FROM documents WHERE source='contacts' AND source_id='card-scalar-phone'`).Scan(&scalarType); err != nil || scalarType != "string" {
		t.Fatalf("card-scalar-phone typeof=%q err=%v, want string", scalarType, err)
	}

	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	done, failed, err := e.p.Drain(ctx)
	if err != nil {
		t.Fatalf("drain err: %v", err)
	}
	if failed != 0 || done != 1 {
		var procErr string
		_ = e.adm.Pool.QueryRow(ctx, `SELECT COALESCE(process_error, '') FROM raw_items WHERE source = 'whatsapp' LIMIT 1`).Scan(&procErr)
		t.Fatalf("drain done=%d failed=%d process_error=%q, want done=1 failed=0", done, failed, procErr)
	}
	if got := e.personOf("whatsapp_lid", lidA); got != contact {
		t.Fatalf("LID person %v, want contact %v", got, contact)
	}
	if e.merges() != 1 {
		t.Fatalf("merges=%d, want 1", e.merges())
	}
}

// Merge update batching (r107/r107b/r107c): with a raised MergeDocMoveLimit,
// a merge moving > 1000 and <= limit documents moves all of them in batches of
// 1000 inside the same transaction, records all of them in person_merge_items,
// and logs one identifier-free summary line.
func TestMergeBatchesOver1000Documents(t *testing.T) {
	withMergeDocMoveLimit(t, 2000)
	ctx := context.Background()
	e := newEnv(t)
	contact := e.aliceContact()
	contactDocsBefore := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact)

	// Create a WhatsApp-only person with 1 initial document, then attach 1,499
	// more cheap rows so tryMerge must move 1,500 documents (2 batches).
	e.wa(groupMsg(lidA, "", "", "ally"))
	e.drain(e.p)
	waPerson := e.personOf("whatsapp_lid", lidA)

	e.bulkWhatsAppDocs(waPerson, "BULK", 1499)
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != 1500 {
		t.Fatalf("waPerson docs before merge=%d, want 1500", got)
	}

	logs := testutil.CaptureLogs(t)
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)

	if e.merges() != 1 {
		t.Fatalf("merges=%d, want 1", e.merges())
	}
	if got := e.personOf("whatsapp_lid", lidA); got != contact {
		t.Fatalf("LID person %v, want contact %v", got, contact)
	}
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != 0 {
		t.Fatalf("waPerson docs after merge=%d, want 0", got)
	}
	wantContactDocs := contactDocsBefore + 1500 + 1
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact); got != wantContactDocs {
		t.Fatalf("contact docs after merge=%d, want %d", got, wantContactDocs)
	}
	var mergeID uuid.UUID
	var reason string
	if err := e.adm.Pool.QueryRow(ctx, `SELECT id, reason FROM person_merges WHERE undone_at IS NULL`).Scan(&mergeID, &reason); err != nil {
		t.Fatal(err)
	}
	if reason != store.MergeReasonPhoneMatch {
		t.Fatalf("person_merges.reason=%q, want %q", reason, store.MergeReasonPhoneMatch)
	}
	if got := e.count(`SELECT count(*) FROM person_merge_items WHERE merge_id = $1 AND document_id IS NOT NULL`, mergeID); got != 1500 {
		t.Fatalf("person_merge_items documents=%d, want 1500", got)
	}
	logOut := logs.String()
	if got := strings.Count(logOut, `"person merge documents moved"`); got != 1 {
		t.Errorf("merge log lines=%d, want 1:\n%s", got, logOut)
	}
	for _, want := range []string{`"merge_id":"` + mergeID.String() + `"`, `"documents":1500`, `"batches":2`} {
		if !strings.Contains(logOut, want) {
			t.Errorf("merge log missing %q:\n%s", want, logOut)
		}
	}
	testutil.AssertNoIdentifiers(t, "merge logs", logOut, phoneAlice, "15550100001", "Alice Example", "ally")
}

// Default limit=0 (r107c): every merge defers the document move whenever the
// source person holds 1+ documents, while a source person with 0 documents
// still records phone_match (nothing to defer).
func TestMergeDefaultLimitZeroDefersAnyDocuments(t *testing.T) {
	if store.DefaultMergeDocMoveLimit != 0 || store.MergeDocMoveLimit != 0 {
		t.Fatalf("default limit=%d current=%d, want 0/0", store.DefaultMergeDocMoveLimit, store.MergeDocMoveLimit)
	}

	t.Run("with_documents_defers", func(t *testing.T) {
		ctx := context.Background()
		e := newEnv(t)
		contact := e.aliceContact()
		contactDocsBefore := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact)

		// Create a WhatsApp-only person with 5 documents (1 initial + 4 cheap bulk).
		e.wa(groupMsg(lidA, "", "", "ally"))
		e.drain(e.p)
		waPerson := e.personOf("whatsapp_lid", lidA)
		e.bulkWhatsAppDocs(waPerson, "LIM0", 4)
		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != 5 {
			t.Fatalf("waPerson docs before merge=%d, want 5", got)
		}

		logs := testutil.CaptureLogs(t)
		e.wa(groupMsg(lidA, "", jidAlice, "ally"))
		done, failed, err := e.p.Drain(ctx)
		if err != nil {
			t.Fatalf("drain err: %v", err)
		}
		if done != 1 || failed != 0 {
			t.Fatalf("drain done=%d failed=%d, want done=1 failed=0", done, failed)
		}

		if e.merges() != 1 {
			t.Fatalf("merges=%d, want 1", e.merges())
		}
		if got := e.personOf("whatsapp_lid", lidA); got != contact {
			t.Fatalf("LID person %v, want contact %v", got, contact)
		}
		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != 5 {
			t.Fatalf("waPerson docs after deferred merge=%d, want 5 (unchanged)", got)
		}
		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact); got != contactDocsBefore+1 {
			t.Fatalf("contact docs after deferred merge=%d, want %d", got, contactDocsBefore+1)
		}

		var mergeID uuid.UUID
		var reason string
		if err := e.adm.Pool.QueryRow(ctx, `SELECT id, reason FROM person_merges WHERE undone_at IS NULL`).Scan(&mergeID, &reason); err != nil {
			t.Fatal(err)
		}
		if reason != store.MergeReasonDocsDeferred {
			t.Fatalf("person_merges.reason=%q, want %q", reason, store.MergeReasonDocsDeferred)
		}
		if got := e.count(`SELECT count(*) FROM person_merge_items WHERE merge_id = $1 AND identity_id IS NOT NULL`, mergeID); got != 1 {
			t.Fatalf("person_merge_items identities=%d, want 1", got)
		}
		if got := e.count(`SELECT count(*) FROM person_merge_items WHERE merge_id = $1 AND document_id IS NOT NULL`, mergeID); got != 0 {
			t.Fatalf("person_merge_items documents=%d, want 0", got)
		}

		var op, summary string
		if err := e.adm.Pool.QueryRow(ctx, `
			SELECT op, summary FROM change_log WHERE entity = 'person_merge' AND entity_id = $1`, mergeID).Scan(&op, &summary); err != nil {
			t.Fatal(err)
		}
		if op != "merge" || summary != "docs_deferred" {
			t.Fatalf("change_log op=%q summary=%q, want merge / docs_deferred", op, summary)
		}

		logOut := logs.String()
		if got := strings.Count(logOut, `"person merge documents deferred"`); got != 1 {
			t.Errorf("deferred log lines=%d, want 1:\n%s", got, logOut)
		}
		if strings.Contains(logOut, `"person merge documents moved"`) {
			t.Errorf("unexpected moved log line on deferred merge:\n%s", logOut)
		}
		for _, want := range []string{`"merge_id":"` + mergeID.String() + `"`, `"documents":1`, `"limit":0`} {
			if !strings.Contains(logOut, want) {
				t.Errorf("deferred log missing %q:\n%s", want, logOut)
			}
		}
		testutil.AssertNoIdentifiers(t, "deferred merge logs", logOut,
			phoneAlice, "15550100001", "Alice Example", "ally", waPerson.String(), contact.String())
	})

	t.Run("zero_documents_records_phone_match", func(t *testing.T) {
		ctx := context.Background()
		e := newEnv(t)
		contact := e.aliceContact()

		// First WhatsApp message arrives after the contact exists: the fresh
		// WhatsApp-only person has 0 existing documents at merge time.
		logs := testutil.CaptureLogs(t)
		e.wa(groupMsg(lidA, "", jidAlice, "ally"))
		e.drain(e.p)

		if got := e.personOf("whatsapp_lid", lidA); got != contact {
			t.Fatalf("LID person %v, want contact %v", got, contact)
		}
		var mergeID uuid.UUID
		var reason string
		if err := e.adm.Pool.QueryRow(ctx, `SELECT id, reason FROM person_merges WHERE undone_at IS NULL`).Scan(&mergeID, &reason); err != nil {
			t.Fatal(err)
		}
		if reason != store.MergeReasonPhoneMatch {
			t.Fatalf("person_merges.reason=%q, want %q", reason, store.MergeReasonPhoneMatch)
		}
		var summary string
		if err := e.adm.Pool.QueryRow(ctx, `
			SELECT summary FROM change_log WHERE entity = 'person_merge' AND entity_id = $1`, mergeID).Scan(&summary); err != nil {
			t.Fatal(err)
		}
		if summary != store.MergeReasonPhoneMatch {
			t.Fatalf("change_log summary=%q, want %q", summary, store.MergeReasonPhoneMatch)
		}
		if strings.Contains(logs.String(), `"person merge documents deferred"`) {
			t.Errorf("unexpected deferral log for 0-document merge:\n%s", logs.String())
		}
	})
}

// Raised-limit boundary (r107c): with MergeDocMoveLimit=200, exactly 200
// existing documents move inline (phone_match) and 201 documents are deferred.
func TestMergeDocMoveLimitBoundary(t *testing.T) {
	const limit = 200
	withMergeDocMoveLimit(t, limit)

	t.Run("at_limit_200_moves_inline", func(t *testing.T) {
		ctx := context.Background()
		e := newEnv(t)
		contact := e.aliceContact()
		contactDocsBefore := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact)

		e.wa(groupMsg(lidA, "", "", "ally"))
		e.drain(e.p)
		waPerson := e.personOf("whatsapp_lid", lidA)
		e.bulkWhatsAppDocs(waPerson, "BND200_", limit-1)
		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != limit {
			t.Fatalf("waPerson docs before merge=%d, want %d", got, limit)
		}

		e.wa(groupMsg(lidA, "", jidAlice, "ally"))
		e.drain(e.p)

		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != 0 {
			t.Fatalf("waPerson docs after inline merge=%d, want 0", got)
		}
		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact); got != contactDocsBefore+limit+1 {
			t.Fatalf("contact docs after inline merge=%d, want %d", got, contactDocsBefore+limit+1)
		}
		var mergeID uuid.UUID
		var reason string
		if err := e.adm.Pool.QueryRow(ctx, `SELECT id, reason FROM person_merges WHERE undone_at IS NULL`).Scan(&mergeID, &reason); err != nil {
			t.Fatal(err)
		}
		if reason != store.MergeReasonPhoneMatch {
			t.Fatalf("person_merges.reason=%q, want %q", reason, store.MergeReasonPhoneMatch)
		}
		if got := e.count(`SELECT count(*) FROM person_merge_items WHERE merge_id = $1 AND document_id IS NOT NULL`, mergeID); got != limit {
			t.Fatalf("person_merge_items documents=%d, want %d", got, limit)
		}
	})

	t.Run("over_limit_201_defers", func(t *testing.T) {
		ctx := context.Background()
		e := newEnv(t)
		contact := e.aliceContact()
		contactDocsBefore := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact)

		e.wa(groupMsg(lidA, "", "", "ally"))
		e.drain(e.p)
		waPerson := e.personOf("whatsapp_lid", lidA)
		e.bulkWhatsAppDocs(waPerson, "BND201_", limit)
		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != limit+1 {
			t.Fatalf("waPerson docs before merge=%d, want %d", got, limit+1)
		}

		logs := testutil.CaptureLogs(t)
		e.wa(groupMsg(lidA, "", jidAlice, "ally"))
		e.drain(e.p)

		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != limit+1 {
			t.Fatalf("waPerson docs after deferred merge=%d, want %d", got, limit+1)
		}
		if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact); got != contactDocsBefore+1 {
			t.Fatalf("contact docs after deferred merge=%d, want %d", got, contactDocsBefore+1)
		}
		var mergeID uuid.UUID
		var reason string
		if err := e.adm.Pool.QueryRow(ctx, `SELECT id, reason FROM person_merges WHERE undone_at IS NULL`).Scan(&mergeID, &reason); err != nil {
			t.Fatal(err)
		}
		if reason != store.MergeReasonDocsDeferred {
			t.Fatalf("person_merges.reason=%q, want %q", reason, store.MergeReasonDocsDeferred)
		}
		if got := e.count(`SELECT count(*) FROM person_merge_items WHERE merge_id = $1 AND document_id IS NOT NULL`, mergeID); got != 0 {
			t.Fatalf("person_merge_items documents=%d, want 0", got)
		}
		logOut := logs.String()
		for _, want := range []string{`"person merge documents deferred"`, `"documents":201`, `"limit":200`} {
			if !strings.Contains(logOut, want) {
				t.Errorf("deferred log missing %q:\n%s", want, logOut)
			}
		}
	})
}

// Deferred document move (r107b/r107c): when a WhatsApp-only person holds more
// than the active MergeDocMoveLimit documents, tryMerge moves identities and
// records the merge normally, but skips the inline document move and document
// ledger rows, tagging person_merges.reason = 'phone_match_docs_deferred' and
// change_log summary = 'docs_deferred', with one scrubbed slog line.
func TestMergeDefersDocumentsOverLimit(t *testing.T) {
	const limit = 10
	const totalDocs = 15
	withMergeDocMoveLimit(t, limit)
	ctx := context.Background()
	e := newEnv(t)
	contact := e.aliceContact()
	contactDocsBefore := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact)

	// Create a WhatsApp-only person with 1 initial document, then attach 14
	// more cheap rows so the person holds 15 documents (> limit).
	e.wa(groupMsg(lidA, "", "", "ally"))
	e.drain(e.p)
	waPerson := e.personOf("whatsapp_lid", lidA)

	e.bulkWhatsAppDocs(waPerson, "DEFER", totalDocs-1)
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != totalDocs {
		t.Fatalf("waPerson docs before merge=%d, want %d", got, totalDocs)
	}

	logs := testutil.CaptureLogs(t)
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	done, failed, err := e.p.Drain(ctx)
	if err != nil {
		t.Fatalf("drain err: %v", err)
	}
	if done != 1 || failed != 0 {
		t.Fatalf("drain done=%d failed=%d, want done=1 failed=0", done, failed)
	}

	if e.merges() != 1 {
		t.Fatalf("merges=%d, want 1", e.merges())
	}
	if got := e.personOf("whatsapp_lid", lidA); got != contact {
		t.Fatalf("LID person %v, want contact %v", got, contact)
	}
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != totalDocs {
		t.Fatalf("waPerson docs after deferred merge=%d, want %d (unchanged)", got, totalDocs)
	}
	// Contact gets only the newly arrived triggering message, none of the existing docs.
	wantContactDocs := contactDocsBefore + 1
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact); got != wantContactDocs {
		t.Fatalf("contact docs after deferred merge=%d, want %d", got, wantContactDocs)
	}

	var mergeID uuid.UUID
	var reason string
	if err := e.adm.Pool.QueryRow(ctx, `SELECT id, reason FROM person_merges WHERE undone_at IS NULL`).Scan(&mergeID, &reason); err != nil {
		t.Fatal(err)
	}
	if reason != store.MergeReasonDocsDeferred {
		t.Fatalf("person_merges.reason=%q, want %q", reason, store.MergeReasonDocsDeferred)
	}
	if got := e.count(`SELECT count(*) FROM person_merge_items WHERE merge_id = $1 AND identity_id IS NOT NULL`, mergeID); got != 1 {
		t.Fatalf("person_merge_items identities=%d, want 1", got)
	}
	if got := e.count(`SELECT count(*) FROM person_merge_items WHERE merge_id = $1 AND document_id IS NOT NULL`, mergeID); got != 0 {
		t.Fatalf("person_merge_items documents=%d, want 0", got)
	}

	var op, summary string
	if err := e.adm.Pool.QueryRow(ctx, `
		SELECT op, summary FROM change_log WHERE entity = 'person_merge' AND entity_id = $1`, mergeID).Scan(&op, &summary); err != nil {
		t.Fatal(err)
	}
	if op != "merge" || summary != "docs_deferred" {
		t.Fatalf("change_log op=%q summary=%q, want merge / docs_deferred", op, summary)
	}

	logOut := logs.String()
	if got := strings.Count(logOut, `"person merge documents deferred"`); got != 1 {
		t.Errorf("deferred log lines=%d, want 1:\n%s", got, logOut)
	}
	if strings.Contains(logOut, `"person merge documents moved"`) {
		t.Errorf("unexpected moved log line on deferred merge:\n%s", logOut)
	}
	for _, want := range []string{`"merge_id":"` + mergeID.String() + `"`, `"documents":11`, `"limit":10`} {
		if !strings.Contains(logOut, want) {
			t.Errorf("deferred log missing %q:\n%s", want, logOut)
		}
	}
	testutil.AssertNoIdentifiers(t, "deferred merge logs", logOut,
		phoneAlice, "15550100001", "Alice Example", "ally", waPerson.String(), contact.String())
}

// Unmerging a deferred merge (r107b/r107c) restores identities only, drops owner
// confirmation, leaves all documents untouched, and prevents re-merging.
func TestUnmergeDeferredMergeRestoresIdentitiesOnly(t *testing.T) {
	const totalDocs = 5
	ctx := context.Background()
	e := newEnv(t)
	contact := e.aliceContact()
	contactDocsBefore := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact)

	e.wa(groupMsg(lidA, "", "", "ally"))
	e.drain(e.p)
	waPerson := e.personOf("whatsapp_lid", lidA)

	e.bulkWhatsAppDocs(waPerson, "UDEF", totalDocs-1)

	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)

	var mergeID uuid.UUID
	var reason string
	if err := e.adm.Pool.QueryRow(ctx, `SELECT id, reason FROM person_merges WHERE undone_at IS NULL`).Scan(&mergeID, &reason); err != nil {
		t.Fatal(err)
	}
	if reason != store.MergeReasonDocsDeferred {
		t.Fatalf("fixture: reason=%q, want %q", reason, store.MergeReasonDocsDeferred)
	}
	if _, err := e.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil {
		t.Fatal(err)
	}

	waDocsAfterMerge := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson)
	contactDocsAfterMerge := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact)
	if waDocsAfterMerge != totalDocs || contactDocsAfterMerge != contactDocsBefore+1 {
		t.Fatalf("after merge docs wa=%d contact=%d, want %d / %d", waDocsAfterMerge, contactDocsAfterMerge, totalDocs, contactDocsBefore+1)
	}

	res, err := e.own.UnmergePeople(ctx, mergeID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Identities != 1 || res.Unconfirmed != 1 || res.Documents != 0 {
		t.Fatalf("unmerge result=%+v, want identities=1 unconfirmed=1 documents=0", res)
	}
	if got := e.personOf("whatsapp_lid", lidA); got != waPerson {
		t.Fatalf("LID person after unmerge=%v, want %v", got, waPerson)
	}
	if e.confirmed("whatsapp_lid", lidA) {
		t.Fatal("unmerge must clear confirmed")
	}
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, waPerson); got != waDocsAfterMerge {
		t.Fatalf("waPerson docs changed on unmerge: got %d, want %d", got, waDocsAfterMerge)
	}
	if got := e.count(`SELECT count(*) FROM documents WHERE person_id = $1`, contact); got != contactDocsAfterMerge {
		t.Fatalf("contact docs changed on unmerge: got %d, want %d", got, contactDocsAfterMerge)
	}
	if e.merges() != 0 {
		t.Fatalf("open merges=%d, want 0", e.merges())
	}

	// Subsequent message from the same LID must not re-merge (owner_split).
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)
	if e.personOf("whatsapp_lid", lidA) != waPerson || e.merges() != 0 {
		t.Fatal("ingest re-made an unmerged deferred merge")
	}
}
