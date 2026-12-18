package identityjoin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
)

// dryRefusals lands the given messages with the pre-join normaliser (so only
// the backfill joins them) and returns the dry-run report.
func (e *env) dryRefusals(msgs ...payload.WhatsApp) store.BackfillCounts {
	e.t.Helper()
	pre := e.processor(noJoin{})
	for _, m := range msgs {
		e.wa(m)
	}
	e.drain(pre)
	c, err := e.proc.BackfillSenderJoins(context.Background(), false)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func wantRefusal(t *testing.T, c store.BackfillCounts, code string) {
	t.Helper()
	if c.Refused[code] != 1 || len(c.Refused) != 1 {
		t.Fatalf("refusals %v, want exactly one %s", c.Refused, code)
	}
}

// S3 (F09): every refusal code has its own test.

func TestS3RefusalWAOnlyHolder(t *testing.T) {
	e := newEnv(t)
	// lidA records the derived number; lidB then finds it held by another
	// WhatsApp-only person.
	c := e.dryRefusals(groupMsg(lidA, "", jidAlice, "a"), groupMsg(lidB, "", jidAlice, "b"))
	if c.Refused[store.ReasonWAOnlyHolder] != 1 || c.Recorded != 1 {
		t.Fatalf("%+v", c)
	}
}

func TestS3RefusalPhoneConflict(t *testing.T) {
	e := newEnv(t)
	e.aliceContact()
	pre := e.processor(noJoin{})
	e.wa(groupMsg(lidA, "", jidAlice, "a"))
	e.drain(pre)
	// The sender's person already carries a different WhatsApp-derived number.
	if _, err := e.adm.Pool.Exec(context.Background(),
		`INSERT INTO identities (person_id, kind, value, display, confidence, confirmed, source) VALUES ($1,'phone',$2,$2,0.5,false,'whatsapp')`,
		e.personOf("whatsapp_lid", lidA), phoneBob); err != nil {
		t.Fatal(err)
	}
	c, err := e.proc.BackfillSenderJoins(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, c, store.ReasonPhoneConflict)
}

func TestS3RefusalNoContactDoc(t *testing.T) {
	e := newEnv(t)
	// A contacts-sourced number with no contacts document that lists it.
	holder := uuid.New()
	ctx := context.Background()
	if _, err := e.adm.Pool.Exec(ctx, `INSERT INTO people (id, display_name) VALUES ($1, 'Ghost')`, holder); err != nil {
		t.Fatal(err)
	}
	if _, err := e.adm.Pool.Exec(ctx, `INSERT INTO identities (person_id, kind, value, display, confidence, confirmed, source) VALUES ($1,'phone',$2,'Ghost',1,false,'contacts')`, holder, phoneAlice); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, e.dryRefusals(groupMsg(lidA, "", jidAlice, "a")), store.ReasonNoContactDoc)
}

func TestS3RefusalContactConflict(t *testing.T) {
	e := newEnv(t)
	e.contact("card-1", "Alice Example", []string{"+1 555 010 0001"}, []string{"a1@example.test"})
	e.contact("card-2", "Alicia Other", []string{"+1 555 010 0001"}, []string{"a2@example.test"})
	e.drain(e.p)
	wantRefusal(t, e.dryRefusals(groupMsg(lidA, "", jidAlice, "a")), store.ReasonContactConflict)
}

func TestS3RefusalPersonNotWAOnly(t *testing.T) {
	e := newEnv(t)
	e.aliceContact()
	pre := e.processor(noJoin{})
	e.wa(groupMsg(lidA, "", jidAlice, "a"))
	e.drain(pre)
	// The WhatsApp person also holds an e-mail address: it is not WhatsApp-only.
	if _, err := e.adm.Pool.Exec(context.Background(),
		`INSERT INTO identities (person_id, kind, value, display, confidence, confirmed, source) VALUES ($1,'email','x@example.test','x',1,false,'email')`,
		e.personOf("whatsapp_lid", lidA)); err != nil {
		t.Fatal(err)
	}
	c, err := e.proc.BackfillSenderJoins(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, c, store.ReasonNotWAOnly)
}

func TestS3RefusalNotContactsSourced(t *testing.T) {
	e := newEnv(t)
	holder := uuid.New()
	ctx := context.Background()
	if _, err := e.adm.Pool.Exec(ctx, `INSERT INTO people (id, display_name) VALUES ($1, 'Mail')`, holder); err != nil {
		t.Fatal(err)
	}
	if _, err := e.adm.Pool.Exec(ctx, `INSERT INTO identities (person_id, kind, value, display, confidence, confirmed, source) VALUES ($1,'phone',$2,'Mail',1,false,'email')`, holder, phoneAlice); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, e.dryRefusals(groupMsg(lidA, "", jidAlice, "a")), store.ReasonNotContacts)
}

func TestS3RefusalNoIdentity(t *testing.T) {
	e := newEnv(t)
	pre := e.processor(noJoin{})
	e.wa(groupMsg(lidA, "", jidAlice, "a"))
	e.drain(pre)
	if _, err := e.adm.Pool.Exec(context.Background(), `DELETE FROM identities WHERE kind='whatsapp_lid'`); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, func() store.BackfillCounts {
		c, err := e.proc.BackfillSenderJoins(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}(), store.ReasonNoIdentity)
}

func TestS3RefusalOwnerSplit(t *testing.T) {
	e := newEnv(t)
	e.aliceContact()
	e.wa(groupMsg(lidA, "", jidAlice, "a"))
	e.drain(e.p)
	ms, err := e.own.ListMerges(context.Background(), true, 10)
	if err != nil || len(ms) != 1 {
		t.Fatalf("fixture %v %v", ms, err)
	}
	if _, err := e.own.UnmergePeople(context.Background(), ms[0].ID); err != nil {
		t.Fatal(err)
	}
	c, err := e.proc.BackfillSenderJoins(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, c, store.ReasonOwnerSplit)
}

func TestS3RefusalLIDPNConflictAndMalformed(t *testing.T) {
	e := newEnv(t)
	c := e.dryRefusals(
		groupMsg(lidA, jidAlice, jidBob, "a"), // alternate says one number, GetPNForLID another
		groupMsg(lidB, "", "12345@s.whatsapp.net", "b"),
	)
	if c.Refused["lid_pn_conflict"] != 1 || c.Refused["malformed_jid"] != 1 {
		t.Fatalf("%v", c.Refused)
	}
}

// S3: a merge of a person at a raised inline document move limit completes,
// moves every document, and un-merges exactly.
func TestS3LargeMergeAndUnmerge(t *testing.T) {
	const n = 200
	withMergeDocMoveLimit(t, n)
	e := newEnv(t)
	contact := e.aliceContact()
	pre := e.processor(noJoin{})
	for i := 0; i < n; i++ {
		m := groupMsg(lidA, "", jidAlice, "a")
		m.Text = fmt.Sprintf("bulk %d", i)
		e.wa(m)
	}
	for {
		done, _, err := pre.Drain(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if done == 0 {
			break
		}
	}
	ctx := context.Background()
	c, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil || c.Proposed != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if got := e.count(`SELECT count(*) FROM documents WHERE source='whatsapp' AND person_id = $1`, contact); got != n {
		t.Fatalf("%d documents on the contact, want %d", got, n)
	}
	if got := e.count(`SELECT count(*) FROM person_merge_items WHERE document_id IS NOT NULL`); got != n {
		t.Fatalf("%d ledger items, want %d", got, n)
	}
	ms, err := e.own.ListMerges(ctx, true, 10)
	if err != nil || len(ms) != 1 {
		t.Fatalf("%v %v", ms, err)
	}
	res, err := e.own.UnmergePeople(ctx, ms[0].ID)
	if err != nil || res.Documents != n {
		t.Fatalf("unmerge %+v %v", res, err)
	}
	if got := e.count(`SELECT count(*) FROM documents WHERE source='whatsapp' AND person_id = $1`, contact); got != 0 {
		t.Fatalf("%d documents left on the contact", got)
	}
}

// S1 (F06): each sender commits on its own and carries the run id, so one run
// is split with --run while another run's merges stay.
func TestS1RunIDSplitsExactlyOneRun(t *testing.T) {
	e := newEnv(t)
	e.contact("card-alice", "Alice Example", []string{"+1 555 010 0001"}, nil)
	e.contact("card-bob", "Bob Example", []string{"+1 555 010 0002"}, nil)
	e.drain(e.p)
	pre := e.processor(noJoin{})
	e.wa(groupMsg(lidA, "", jidAlice, "a"))
	e.drain(pre)
	ctx := context.Background()
	run1, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil || run1.Proposed != 1 || run1.RunID == uuid.Nil {
		t.Fatalf("%+v %v", run1, err)
	}
	e.wa(groupMsg(lidB, "", jidBob, "b"))
	e.drain(pre)
	run2, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil || run2.Proposed != 1 || run2.RunID == run1.RunID {
		t.Fatalf("%+v %v", run2, err)
	}
	if got := e.count(`SELECT count(DISTINCT backfill_run) FROM person_merges WHERE backfill_run IS NOT NULL`); got != 2 {
		t.Fatalf("%d run ids recorded", got)
	}
	n, _, err := e.own.UnmergeBulk(ctx, store.OriginBackfill, time.Time{}, run1.RunID)
	if err != nil || n != 1 {
		t.Fatalf("split run 1: %d %v", n, err)
	}
	if e.merges() != 1 || e.personOf("whatsapp_lid", lidB) != e.personOf("phone", phoneBob) {
		t.Fatal("run 2's merge must stay")
	}
	// A dry run records no run id and makes no merge.
	if d, _ := e.proc.BackfillSenderJoins(ctx, false); d.RunID != uuid.Nil {
		t.Fatal("a dry run has a run id")
	}
}

// S2 (F08): the owner's list has identity id, safe display name and a masked
// handle, and no number or JID anywhere in its JSON.
func TestS2ListUnconfirmedShowsNoNumberOrJID(t *testing.T) {
	e := newEnv(t)
	e.aliceContact()
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))                                       // joined to Alice
	e.wa(groupMsg(lidB, "", "", "+15550100777"))                                     // a push name that is a number
	e.wa(payload.WhatsApp{ChatJID: jidCara, SenderJID: jidCara, Text: "one to one"}) // phone JID
	e.drain(e.p)
	ctx := context.Background()
	if _, err := e.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil {
		t.Fatal(err)
	}
	rows, err := e.own.ListUnconfirmed(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rows)
	if m := leak.FindString(string(raw)); m != "" || strings.Contains(withoutIDs(string(raw)), "7700") {
		t.Fatalf("list leaks %q: %s", m, raw)
	}
	if len(rows) != 2 { // lidB and jidCara; lidA is confirmed
		t.Fatalf("%d rows: %s", len(rows), raw)
	}
	handles := map[string]bool{}
	for _, r := range rows {
		handles[r.Handle] = true
		if r.IdentityID == uuid.Nil {
			t.Fatal("no identity id")
		}
	}
	if !handles["lid"] || !handles["****0003"] {
		t.Fatalf("handles %v", handles)
	}
	// The confirmed identity is gone from the list; unmerged ones return.
	for _, r := range rows {
		if r.Kind == "whatsapp_lid" && r.DisplayName != "" {
			t.Fatalf("a number-like push name was shown: %q", r.DisplayName)
		}
	}
}

// C5: the owner role is the only one that can write the class A columns, and
// the retention role (readable by the housekeeping job) cannot.
func TestC5OwnerRoleGrants(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	col := func(role, priv, table, column string) bool {
		var ok bool
		if err := e.adm.Pool.QueryRow(ctx, `SELECT has_column_privilege($1, $2, $3, $4)`, role, table, column, priv).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for _, c := range []string{"owner_confirmed_at", "confirmed"} {
		if col("context_retention", "UPDATE", "identities", c) {
			t.Errorf("context_retention can UPDATE identities.%s", c)
		}
		if !col("context_owner", "UPDATE", "identities", c) {
			t.Errorf("context_owner cannot UPDATE identities.%s", c)
		}
		for _, r := range []string{"context_writer", "context_processor", "context_mcp", "context_notes"} {
			if col(r, "UPDATE", "identities", c) && !(r == "context_processor" && c == "confirmed") {
				t.Errorf("%s can UPDATE identities.%s", r, c)
			}
		}
	}
	// Erasure still works for retention: it moves identities, it does not confirm.
	for _, c := range []string{"person_id"} {
		if !col("context_retention", "UPDATE", "identities", c) {
			t.Errorf("context_retention lost UPDATE identities.%s that erasure needs", c)
		}
	}
	// The owner role has no DELETE or TRUNCATE anywhere, and no DDL.
	var n int
	if err := e.adm.Pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.role_table_grants
		WHERE grantee = 'context_owner' AND privilege_type IN ('DELETE', 'TRUNCATE', 'TRIGGER', 'REFERENCES')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("context_owner has %d destructive grants (%v)", n, err)
	}
	var create bool
	if err := e.adm.Pool.QueryRow(ctx, `SELECT has_schema_privilege('context_owner', 'public', 'CREATE')`).Scan(&create); err != nil || create {
		t.Error("context_owner can create objects")
	}
	// Retention actually fails to confirm; the owner succeeds.
	e.wa(groupMsg(lidA, "", "", "a"))
	e.drain(e.p)
	if _, err := e.ret.Pool.Exec(ctx, `UPDATE identities SET owner_confirmed_at = now()`); err == nil {
		t.Error("context_retention wrote owner_confirmed_at")
	}
	if _, err := e.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil {
		t.Errorf("owner confirm: %v", err)
	}
}
