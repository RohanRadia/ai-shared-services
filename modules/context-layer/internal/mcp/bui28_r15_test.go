package mcp

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/sendpolicy"
	"github.com/example-org/ai-context-layer/internal/store"
)

// BUI-28 r15: the corpus Sent-folder scan has its own 5 s budget. When it runs
// out, draft_email / draft_whatsapp_message still create the draft (well inside
// the 30 s tool deadline) as for a new recipient, class B, with the warnings
// recipient_not_known and prior_contact_unknown; approve_with_owner_words then
// flags each recipient with prior_contact_unknown true. Fake example.invalid /
// +15550100xxx handles only; nothing sends.

const r15NewAddr = "r15-new-person@example.invalid"

func (e *mcpEnv) r15EmailIdentity(addr string) {
	e.t.Helper()
	ctx := context.Background()
	var pid, id uuid.UUID
	if err := e.adm.Pool.QueryRow(ctx, `INSERT INTO people (display_name) VALUES ('Confirmed Person') RETURNING id`).Scan(&pid); err != nil {
		e.t.Fatal(err)
	}
	if err := e.adm.Pool.QueryRow(ctx, `INSERT INTO identities (person_id, kind, value, source) VALUES ($1, 'email', $2, 'contacts') RETURNING id`, pid, addr).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	// Email has no owner CLI confirm; set the column through the owner role,
	// its only writer (as the r12 tests do).
	if _, err := e.owner.Pool.Exec(ctx, `UPDATE identities SET owner_confirmed_at = now(), confirmed = true WHERE id = $1`, id); err != nil {
		e.t.Fatal(err)
	}
}

func (e *mcpEnv) r15NewEmail(client, to string) (toolResp, time.Duration) {
	e.t.Helper()
	start := time.Now()
	r := e.call(e.urlA, client, "draft_email", map[string]any{"mode": "new", "subject": "Hello",
		"body_text": "Thursday works for me.", "idempotency_key": key(),
		"to": []map[string]any{{"address": to}}})
	return r, time.Since(start)
}

func r15Warnings(r toolResp) []string {
	var out []string
	ws, _ := r.Body["warnings"].([]any)
	for _, w := range ws {
		out = append(out, fmt.Sprint(w))
	}
	return out
}

func TestBUI28R15_CodesAgree(t *testing.T) {
	if store.ClassAPriorContactUnknown != sendpolicy.ReasonPriorContactUnknown {
		t.Fatalf("store %q != sendpolicy %q", store.ClassAPriorContactUnknown, sendpolicy.ReasonPriorContactUnknown)
	}
}

func TestBUI28R15_DraftEmailScanTimeoutIsClassBWithWarning(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup() // seed (Alice has Sent-folder history only), email on, class A gate and R gate open
	const confirmed = "r15-confirmed@example.invalid"
	e.r15EmailIdentity(confirmed)
	defer store.SetCorpusScanBudget(time.Nanosecond)() // every corpus scan times out

	want := []string{sendpolicy.ReasonRecipientNotKnown, sendpolicy.ReasonPriorContactUnknown}

	// A new recipient: the draft is created, class B, both warnings.
	d, took := e.r15NewEmail(AshOwnerClient, r15NewAddr)
	if d.Status != 200 || d.IsError || d.str("draft_id") == "" || d.str("state") != "draft" || d.str("risk_class") != "B" {
		t.Fatalf("new recipient draft: %s", d.Raw)
	}
	if got := r15Warnings(d); !slices.Equal(got, want) {
		t.Fatalf("warnings %v, want %v", got, want)
	}
	if took > 10*time.Second {
		t.Fatalf("draft_email took %v", took)
	}
	// Stored write-once: the same codes are on the draft and cannot be rewritten.
	ctx := context.Background()
	stored, recorded, err := e.mcpA.DraftWarnings(ctx, d.str("draft_id"), AshOwnerClient)
	if err != nil || !recorded || !slices.Equal(stored, want) {
		t.Fatalf("stored warnings %v recorded=%v err=%v", stored, recorded, err)
	}
	if ok, err := e.mcpA.SetDraftWarnings(ctx, d.str("draft_id"), AshOwnerClient, nil); err != nil || ok {
		t.Fatalf("second SetDraftWarnings: ok=%v err=%v, want false", ok, err)
	}

	// A corpus-only contact (Alice) is now also "no prior contact": B, never A.
	a, _ := e.r15NewEmail("grokbot-drafter", aliceAddr)
	if a.IsError || a.str("risk_class") != "B" || !slices.Equal(r15Warnings(a), want) {
		t.Fatalf("corpus-only contact with the scan timed out: %s", a.Raw)
	}
	e.free(a)

	// An owner-confirmed contact is still class A and never carries the warning.
	k, _ := e.r15NewEmail("grokbot-drafter", confirmed)
	if k.IsError || k.str("risk_class") != "A" || slices.Contains(r15Warnings(k), sendpolicy.ReasonPriorContactUnknown) {
		t.Fatalf("owner-confirmed contact: %s", k.Raw)
	}
	e.free(k)

	// approve_with_owner_words flags the recipient.
	r := e.ownerWords(AshOwnerClient, d)
	if r.IsError || r.str("code") != "ok" || r.str("risk_class") != "B" || !slices.Equal(r15Warnings(r), want) {
		t.Fatalf("approve: %s", r.Raw)
	}
	rc, _ := r.Body["recipients"].([]any)
	if len(rc) != 1 {
		t.Fatalf("recipients: %s", r.Raw)
	}
	r0, _ := rc[0].(map[string]any)
	if r0["address"] != r15NewAddr || r0["prior_contact_unknown"] != true {
		t.Fatalf("recipient: %v", r0)
	}
	// The class on the draft is unchanged by the approval.
	var class string
	if err := e.adm.Pool.QueryRow(ctx, `SELECT risk_class FROM outbox.items WHERE id = $1::uuid`, d.str("draft_id")).Scan(&class); err != nil || class != "B" {
		t.Fatalf("risk_class after approval %q (%v), want B", class, err)
	}
	if c := e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": d.str("draft_id")}); c.IsError {
		t.Fatalf("cancel: %s", c.Raw)
	}
}

func TestBUI28R15_NormalBudgetKnownContactUnchanged(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	// With the default budget the Sent-folder history still makes Alice class A.
	a, _ := e.r15NewEmail("grokbot-drafter", aliceAddr)
	if a.IsError || a.str("risk_class") != "A" || len(r15Warnings(a)) != 0 {
		t.Fatalf("Alice with the default budget: %s", a.Raw)
	}
	e.free(a)
	// A new recipient with the default budget: recipient_not_known only.
	d, _ := e.r15NewEmail(AshOwnerClient, r15NewAddr)
	if d.IsError || d.str("risk_class") != "B" || !slices.Equal(r15Warnings(d), []string{sendpolicy.ReasonRecipientNotKnown}) {
		t.Fatalf("new recipient with the default budget: %s", d.Raw)
	}
	r := e.ownerWords(AshOwnerClient, d)
	if r.IsError {
		t.Fatalf("approve: %s", r.Raw)
	}
	rc, _ := r.Body["recipients"].([]any)
	if r0, _ := rc[0].(map[string]any); len(rc) != 1 || r0["prior_contact_unknown"] != false {
		t.Fatalf("recipients: %s", r.Raw)
	}
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": d.str("draft_id")})
}

func TestBUI28R15_DraftWhatsAppScanTimeout(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	e.enableWA()
	const known = "15550100511@s.whatsapp.net"
	e.waIdentity(known, true)
	defer store.SetCorpusScanBudget(time.Nanosecond)()

	d := e.waDraftCall("15550100512@s.whatsapp.net")
	if d.IsError || d.str("state") != "draft" || d.str("risk_class") != "B" ||
		!slices.Equal(r15Warnings(d), []string{sendpolicy.ReasonRecipientNotKnown, sendpolicy.ReasonPriorContactUnknown}) {
		t.Fatalf("new WhatsApp recipient: %s", d.Raw)
	}
	k := e.waDraftCall(known)
	if k.IsError || k.str("risk_class") != "A" || slices.Contains(r15Warnings(k), sendpolicy.ReasonPriorContactUnknown) {
		t.Fatalf("owner-confirmed WhatsApp recipient: %s", k.Raw)
	}
}
