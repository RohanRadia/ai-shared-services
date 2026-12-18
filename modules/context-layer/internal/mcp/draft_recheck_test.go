package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/payload"
)

// ADR-0013 / Architect 53-r1 / Security Reviewer 53-r1: AC6e (the approval card shows the
// class A route per recipient), AC6f (approve-time re-check), S1 and S2.
// Obviously fake data only.

// contactCard lands and processes one CardDAV card listing addr.
func (e *mcpEnv) contactCard(uid, addr string) {
	e.t.Helper()
	proc := &ingest.Processor{Store: e.proc, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{"contacts": normalize.Contact{}}}
	raw, _ := json.Marshal(payload.Contact{UID: uid, Name: "Card " + uid, Emails: []string{addr}})
	if _, err := e.adm.Land(context.Background(), "contacts", uid, raw, "", time.Now()); err != nil {
		e.t.Fatal(err)
	}
	if _, err := proc.Once(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *mcpEnv) enableEmail() {
	e.t.Helper()
	if _, err := e.owner.ControlEnable(context.Background(), "email", "owner_cli", "test_enable"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *mcpEnv) newTo(addrs ...string) toolResp {
	e.t.Helper()
	var to []map[string]any
	for _, a := range addrs {
		to = append(to, map[string]any{"address": a})
	}
	return e.mustDraft("", map[string]any{"mode": "new", "subject": "Hello", "to": to})
}

// AC6e / R53-F3 / C-3: each recipient's route is shown to the approver as a
// code and a label, the stored value is codes only, and no address reaches the
// audit detail.
func TestMS02ApprovalCardShowsTheRoutePerRecipient(t *testing.T) {
	e := newMCPEnv(t)
	e.seed() // Alice has outbound history (Sent folder)
	e.contactCard("card-bob", bobAddr)
	e.openGate()
	d := e.newTo(aliceAddr, bobAddr)
	if d.str("risk_class") != "A" {
		t.Fatalf("expected class A: %s", d.Raw)
	}
	r := e.call(e.urlA, "owner-approver", "get_draft_for_approval", map[string]any{"draft_id": d.str("draft_id")})
	if r.IsError {
		t.Fatalf("get_draft_for_approval: %s", r.Raw)
	}
	rows, _ := r.Body["class_a_routes"].([]any)
	if len(rows) != 2 {
		t.Fatalf("routes: %s", r.Raw)
	}
	want := map[string][2]string{
		aliceAddr: {"outbound_history", "outbound to this address in the last 90 days"},
		bobAddr:   {"email_in_contacts", "on a contact card"},
	}
	for _, x := range rows {
		m := x.(map[string]any)
		w, ok := want[m["recipient"].(string)]
		if !ok || m["route"] != w[0] || m["route_label"] != w[1] {
			t.Errorf("route row %v, want %v", m, want)
		}
	}
	// Stored as codes only.
	var stored string
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT class_a_routes FROM outbox.items WHERE id = $1::uuid`, d.str("draft_id")).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "outbound_history:email_in_contacts" || strings.Contains(stored, "@") {
		t.Fatalf("stored routes %q", stored)
	}
	// A class B draft has no routes block.
	b := e.newTo("unknown@example.invalid")
	if rb := e.call(e.urlA, "owner-approver", "get_draft_for_approval", map[string]any{"draft_id": b.str("draft_id")}); rb.Body["class_a_routes"] != nil {
		t.Fatalf("class B draft shows routes: %s", rb.Raw)
	}
	// The drafter cannot write routes onto someone else's draft or an existing set again.
	if ok, _ := e.mcpA.SetClassARoutes(context.Background(), d.str("draft_id"), "grokbot-drafter", []string{"owner_confirmed", "owner_confirmed"}); ok {
		t.Fatal("routes are write-once")
	}
	if ok, _ := e.mcpA.SetClassARoutes(context.Background(), d.str("draft_id"), "other-drafter", []string{"owner_confirmed"}); ok {
		t.Fatal("another client wrote routes")
	}
}

// AC6f (approve-time re-check on the token path) is retired with the token path (BUI-28 M3):
// approve_draft refuses every client (TestBUI28M3_ApproveDraftRefusedForEveryClient), and the R
// card re-checks the gate and eligibility at request, tap and claim (internal/approval,
// internal/outboxfit, internal/identityjoin).

// R53-F4 / S1: the audit has a handler-level name check, and a drafter token is
// refused at the scope layer.
func TestMS02ListSendAuditHandlerNameCheck(t *testing.T) {
	e := newMCPEnv(t)
	if a := e.call(e.urlA, "grokbot-drafter", "list_send_audit", nil); a.Status != 403 {
		t.Fatalf("drafter: %d", a.Status)
	}
	if a := e.call(e.urlA, "other-audit", "list_send_audit", nil); a.Status != 200 || a.str("error") != "not_permitted" {
		t.Fatalf("wrong name past the scope layer: %d %s", a.Status, a.Raw)
	}
	if a := e.call(e.urlA, "owner-audit", "list_send_audit", nil); a.IsError {
		t.Fatalf("owner-audit: %s", a.Raw)
	}
}

// S2: the draft filter runs in SQL, so a filtered page is full when more rows
// exist than the page size, and next_after_id pages through them.
func TestMS02ListSendAuditFiltersInSQL(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	e.enableEmail()
	target := e.mustDraft("alice", nil)
	id := target.str("draft_id")
	// Noise from other drafts lands between the target's audit rows.
	for i := 0; i < 3; i++ {
		e.free(e.mustDraft("alice", map[string]any{"body_text": strings.Repeat("n", i+1)}))
	}
	// A second event on the target (the token approve path is gone, BUI-28 M3): cancel it.
	if r := e.call(e.urlA, "grokbot-drafter", "cancel_draft", map[string]any{"draft_id": id}); r.IsError {
		t.Fatalf("cancel: %s", r.Raw)
	}
	page := func(after float64) (events []any, next float64) {
		r := e.call(e.urlA, "owner-audit", "list_send_audit", map[string]any{"draft_id": id, "limit": 1, "after_id": after})
		if r.IsError {
			t.Fatalf("audit: %s", r.Raw)
		}
		events, _ = r.Body["events"].([]any)
		next, _ = r.Body["next_after_id"].(float64)
		return
	}
	var seen []string
	after := float64(0)
	for i := 0; i < 5; i++ {
		ev, next := page(after)
		if len(ev) == 0 {
			break
		}
		if len(ev) != 1 {
			t.Fatalf("page of 1 returned %d", len(ev))
		}
		m := ev[0].(map[string]any)
		if m["draft_id"] != id {
			t.Fatalf("another draft's row: %v", m)
		}
		seen = append(seen, m["event"].(string))
		after = next
	}
	if len(seen) != 2 || seen[0] != "created" || seen[1] != "cancelled" {
		t.Fatalf("filtered pages of 1 saw %v, want [created cancelled]", seen)
	}
}
