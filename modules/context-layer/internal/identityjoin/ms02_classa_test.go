package identityjoin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/sendpolicy"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-02 AC6b / AC6c (C-00a-1, 50-r1 C4): class A's existing-contact path calls
// Store.ClassAEligibleIdentity with the exact JID/LID being addressed. The policy
// package cannot see people, person_id or a merge, so the only things that can
// lift an identity out of class B are an owner confirm of that exact row and
// outbound history to that exact handle in 90 days. These tests run the real
// policy engine over the real store as the MCP role.

type classAEnv struct {
	*env
	mcp  *store.Store
	disp *store.Store
	pol  sendpolicy.Engine
}

func newClassAEnv(t *testing.T) *classAEnv {
	t.Helper()
	e := newEnv(t)
	mcp := testutil.OpenRole(t, "context_mcp", 3)
	return &classAEnv{env: e, mcp: mcp, disp: testutil.OpenRole(t, "context_dispatcher", 2),
		pol: sendpolicy.Engine{Eligible: mcp, Gate: mcp}}
}

func (c *classAEnv) openGate(t *testing.T) {
	t.Helper()
	if _, err := c.own.ClassAGateSet(context.Background(), true, "owner_cli", "test_open"); err != nil {
		t.Fatal(err)
	}
}

func (c *classAEnv) classify(handleKind, handle string) sendpolicy.Decision {
	return c.pol.ClassifyWhatsApp(context.Background(), sendpolicy.WhatsAppInput{Kind: "message", HandleKind: handleKind, Handle: handle})
}

func (c *classAEnv) mustClass(t *testing.T, want, handleKind, handle, why string) sendpolicy.Decision {
	t.Helper()
	d := c.classify(handleKind, handle)
	if d.Class != want || d.Code != "" {
		t.Fatalf("%s: class %q (%v) code %q, want %q", why, d.Class, d.Reasons, d.Code, want)
	}
	return d
}

// 1:1 chat, from_me, in the chat named chat (a JID or a LID).
func (c *classAEnv) outboundDoc(chat string, at time.Time, isGroup bool) {
	c.t.Helper()
	m := groupMsg("", "", "", "")
	m.ChatJID, m.FromMe, m.IsGroup, m.Timestamp, m.Text = chat, true, isGroup, at, "sent by owner"
	c.wa(m)
	c.drain(c.p)
}

// sentOutbox runs a real outbox row to state sent for a chat JID/LID (the
// channel is enabled only inside this test's database, never anywhere real).
func (c *classAEnv) sentOutbox(t *testing.T, chat string) {
	t.Helper()
	ctx := context.Background()
	// The claim re-asks class A eligibility (MS-04). This helper is how history
	// is created in the first place, so the claim here is allowed; the real
	// check has its own tests (internal/bridge/ms04_test.go).
	c.disp.SetClassAEligibility(allowAllEligible{})
	if _, err := c.own.ControlEnable(ctx, "whatsapp", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	d, err := c.mcp.CreateDraft(ctx, "grokbot-drafter", "idem-"+chat[:6], "whatsapp", "message", "A",
		mustJSON(map[string]any{"chat_jid": chat}), mustJSON(map[string]any{"text": "hi"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := testutil.ApproveTokenForTest(t, c.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("approve: %+v %v", r, err)
	}
	row, err := c.disp.OutboxClaim(ctx, "whatsapp", "WAMID-"+chat[:6], 5*time.Minute)
	if err != nil || row.Code != "ok" {
		t.Fatalf("claim: %+v %v", row, err)
	}
	if err := c.disp.MarkSent(ctx, row.ID, chat); err != nil {
		t.Fatal(err)
	}
}

// AC6b (i): a LID maps to a unique CardDAV phone, there is no outbound to that
// JID, and owner_confirmed_at is NULL -> class B, even with the gate open.
func TestMS02AC6bAutoJoinedIdentityIsClassB(t *testing.T) {
	c := newClassAEnv(t)
	c.openGate(t)
	contact := c.aliceContact()
	c.wa(groupMsg(lidA, "", jidAlice, "ally"))
	c.drain(c.p)
	if c.personOf("whatsapp_lid", lidA) != contact {
		t.Fatal("fixture: the join did not happen")
	}
	d := c.mustClass(t, "B", "whatsapp_lid", lidA, "auto-joined LID")
	if d.Reasons[0] != sendpolicy.ReasonRecipientNotKnown {
		t.Fatalf("reasons %v", d.Reasons)
	}
	// The contact's own phone JID is a different handle, equally unconfirmed.
	c.mustClass(t, "B", "whatsapp_jid", jidAlice, "the card's phone JID")
}

// AC6b (ii): after an owner confirm of that exact identity it may be class A,
// and only while the gate is open (AC11).
func TestMS02AC6bOwnerConfirmedMayBeClassA(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.aliceContact()
	c.wa(groupMsg(lidA, "", jidAlice, "ally"))
	c.drain(c.p)
	if _, err := c.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil {
		t.Fatal(err)
	}
	if ok, why := c.mcp.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); !ok || why != store.ClassAOwnerConfirmed {
		t.Fatalf("owner-confirmed: %v %s", ok, why)
	}
	// Gate closed (the default): the same identity is class B with the reason.
	d := c.mustClass(t, "B", "whatsapp_lid", lidA, "gate closed")
	if d.Reasons[len(d.Reasons)-1] != sendpolicy.ReasonClassAGateClosed {
		t.Fatalf("reasons %v", d.Reasons)
	}
	c.openGate(t)
	c.mustClass(t, "A", "whatsapp_lid", lidA, "owner-confirmed, gate open")
	// Only that exact identity.
	c.wa(groupMsg(lidB, "", "", "b"))
	c.drain(c.p)
	c.mustClass(t, "B", "whatsapp_lid", lidB, "another LID")
	// Closing the gate drops it again immediately.
	if _, err := c.ret.ClassAGateSet(ctx, false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	c.mustClass(t, "B", "whatsapp_lid", lidA, "gate closed again")
}

// AC6b (iii): a WhatsApp-only person with a derived phone row, no CardDAV and no
// outbound is never class A.
func TestMS02AC6bWhatsAppOnlyPersonIsNeverClassA(t *testing.T) {
	c := newClassAEnv(t)
	c.openGate(t)
	c.wa(groupMsg(lidA, "", jidCara, "cara"))
	c.drain(c.p)
	if !c.hasIdentity("phone", phoneCara) {
		t.Fatal("fixture: expected the derived phone row")
	}
	c.mustClass(t, "B", "whatsapp_lid", lidA, "WhatsApp-only LID")
	// confirmed=true alone (the processor can write it) does not qualify.
	if _, err := c.adm.Pool.Exec(context.Background(), `UPDATE identities SET confirmed = true WHERE value = $1`, lidA); err != nil {
		t.Fatal(err)
	}
	c.mustClass(t, "B", "whatsapp_lid", lidA, "confirmed flag alone")
	// A phone number is not a WhatsApp handle at all.
	if d := c.pol.ClassifyWhatsApp(context.Background(), sendpolicy.WhatsAppInput{Kind: "message", HandleKind: "phone", Handle: phoneCara}); d.Code != sendpolicy.CodePolicyBlocked {
		t.Fatalf("phone handle: %+v", d)
	}
}

// AC6c (i) and (iii): outbound to that exact JID or LID within 90 days is enough
// without any owner confirm, from the corpus (from_me) or from an outbox `sent`.
func TestMS02AC6cOutboundHistoryToTheSameHandleIsEnough(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.aliceContact()
	c.wa(groupMsg(lidA, "", jidAlice, "ally"))
	c.drain(c.p)
	c.mustClass(t, "B", "whatsapp_lid", lidA, "joined, no outbound yet")

	// Corpus: the owner wrote in the 1:1 chat with that LID.
	c.outboundDoc(lidA, time.Now().Add(-5*24*time.Hour), false)
	ok, why := c.mcp.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA)
	if !ok || why != store.ClassAOutboundHistory {
		t.Fatalf("from_me document: %v %s", ok, why)
	}
	c.mustClass(t, "A", "whatsapp_lid", lidA, "outbound to that LID, no owner confirm")

	// Outbox: a sent row to the other handle (the phone JID) makes only that
	// exact JID eligible.
	c.mustClass(t, "B", "whatsapp_jid", jidAlice, "no outbound to the JID yet")
	c.sentOutbox(t, jidAlice)
	ok, why = c.mcp.ClassAEligibleIdentity(ctx, "whatsapp_jid", jidAlice)
	if !ok || why != store.ClassAOutboundHistory {
		t.Fatalf("outbox sent: %v %s", ok, why)
	}
	c.mustClass(t, "A", "whatsapp_jid", jidAlice, "outbox sent to that JID")
}

// AC6c (ii) and AC6b (iv): outbound only to a different handle of the same
// person, or older than 90 days, or in a group, does not satisfy the path.
func TestMS02AC6cOtherHandleOldOrGroupOutboundDoesNotCount(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.aliceContact()
	c.wa(groupMsg(lidA, "", jidAlice, "ally"))
	c.drain(c.p)

	// Outbound to the phone JID only: the LID of the same (joined) person stays B.
	c.outboundDoc(jidAlice, time.Now().Add(-2*24*time.Hour), false)
	c.mustClass(t, "A", "whatsapp_jid", jidAlice, "outbound to the JID itself")
	c.mustClass(t, "B", "whatsapp_lid", lidA, "outbound only to a different handle of the same person")
	if ok, _ := c.mcp.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); ok {
		t.Fatal("outbound to the phone JID leaked to the LID through the person")
	}

	// Older than 90 days.
	c.wa(groupMsg(lidB, "", "", "b"))
	c.drain(c.p)
	c.outboundDoc(lidB, time.Now().Add(-100*24*time.Hour), false)
	c.mustClass(t, "B", "whatsapp_lid", lidB, "outbound 100 days ago")

	// A from_me message in a group is not outbound to a person.
	c.wa(groupMsg(lidUnknown, "", "", "u"))
	c.drain(c.p)
	c.outboundDoc(group, time.Now().Add(-time.Hour), true)
	c.mustClass(t, "B", "whatsapp_lid", lidUnknown, "group chat outbound")

	// An outbox row older than 90 days.
	c.sentOutbox(t, lidB)
	c.mustClass(t, "A", "whatsapp_lid", lidB, "fresh outbox sent")
	tx, err := c.adm.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE outbox.items SET sent_at = now() - interval '100 days'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	c.mustClass(t, "B", "whatsapp_lid", lidB, "outbox sent 100 days ago")
}

// AC6c (iii) / AC6b: either owner confirm OR history is sufficient; an
// automatic join satisfies neither, and un-merging drops nothing that was never
// derived from the join.
func TestMS02AC6cEitherHalfSufficesJoinSatisfiesNeither(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.openGate(t)
	c.aliceContact()
	c.wa(groupMsg(lidA, "", jidAlice, "ally"))
	c.wa(groupMsg(lidB, "", jidBob, "bob"))
	c.drain(c.p)
	c.mustClass(t, "B", "whatsapp_lid", lidA, "join only")
	c.mustClass(t, "B", "whatsapp_lid", lidB, "join only")
	if _, err := c.own.ConfirmIdentity(ctx, "whatsapp_lid", lidA); err != nil {
		t.Fatal(err)
	}
	c.outboundDoc(lidB, time.Now().Add(-time.Hour), false)
	c.mustClass(t, "A", "whatsapp_lid", lidA, "owner confirm alone")
	c.mustClass(t, "A", "whatsapp_lid", lidB, "history alone")
}

// A role with no EXECUTE on the outbox function still gets the corpus half and
// never an error that opens a door.
func TestMS02EligibilityFailsClosedForARoleWithoutOutboxAccess(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	c.wa(groupMsg(lidA, "", "", "x"))
	c.drain(c.p)
	if ok, _ := c.proc.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); ok {
		t.Fatal("eligible with nothing recorded")
	}
	c.outboundDoc(lidA, time.Now().Add(-time.Hour), false)
	if ok, why := c.proc.ClassAEligibleIdentity(ctx, "whatsapp_lid", lidA); !ok || why != store.ClassAOutboundHistory {
		t.Fatalf("corpus half for a role without outbox access: %v %s", ok, why)
	}
}

// AC11: the gate is closed by default, only context_owner opens it, and closing
// is the fail-safe direction.
func TestMS02ClassAGateDefaultsClosedAndIsOwnerOnly(t *testing.T) {
	ctx := context.Background()
	c := newClassAEnv(t)
	g, err := c.mcp.ClassAGateGet(ctx)
	if err != nil || g.Open {
		t.Fatalf("default gate: %+v %v", g, err)
	}
	for name, st := range map[string]*store.Store{
		"context_mcp":        c.mcp,
		"context_dispatcher": c.disp,
		"context_retention":  c.ret,
		"context_processor":  c.proc,
		"context_writer":     testutil.OpenRole(t, "context_writer", 2),
		"context_notes":      testutil.OpenRole(t, "context_notes", 2),
	} {
		if _, err := st.ClassAGateSet(ctx, true, "owner_cli", "test_open"); err == nil {
			t.Errorf("%s opened the class A gate", name)
		}
	}
	if g, _ := c.mcp.ClassAGateGet(ctx); g.Open {
		t.Fatal("the gate opened")
	}
	if changed, err := c.own.ClassAGateSet(ctx, true, "owner_cli", "owner_credential_provisioned"); err != nil || !changed {
		t.Fatalf("owner open: %v %v", changed, err)
	}
	if g, _ := c.mcp.ClassAGateGet(ctx); !g.Open || g.Reason != "owner_credential_provisioned" {
		t.Fatalf("gate after open: %+v", g)
	}
	if changed, _ := c.own.ClassAGateSet(ctx, true, "owner_cli", "again_x"); changed {
		t.Fatal("opening an open gate reported a change")
	}
	if changed, err := c.ret.ClassAGateSet(ctx, false, "owner_cli", "housekeeping_close"); err != nil || !changed {
		t.Fatalf("retention close: %v %v", changed, err)
	}
	// Both directions are in the audit chain, codes only.
	rows, err := c.mcp.AuditList(ctx, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Event == "kill_switch" && string(r.Detail) != "" && strings.Contains(string(r.Detail), `"gate": "class_a"`) {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("gate changes in the audit: %d, want 2 (%v)", n, rows)
	}
}

// allowAllEligible stands in for the eligibility checker in a test whose subject
// is something else.
type allowAllEligible struct{}

func (allowAllEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, "test"
}
