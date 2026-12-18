package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// MS-05 shoulds (Architect 56-r1 / 58-r1): the WhatsApp draft tools are enabled, and
// approve_draft (switched off by BUI-28 M3) refuses every WhatsApp draft. Fake +15550100xxx handles only; nothing sends.

const (
	waChatConfirmed = "15550100201@s.whatsapp.net"
	waChatCardOnly  = "15550100202@s.whatsapp.net"
)

func (e *mcpEnv) enableWA() {
	e.t.Helper()
	if _, err := e.owner.ControlEnable(context.Background(), "whatsapp", "owner_cli", "test_enable"); err != nil {
		e.t.Fatal(err)
	}
}

// identity inserts a WhatsApp identity row for a fake chat; confirmed rows get
// owner_confirmed_at through the owner role (the only writer of it).
func (e *mcpEnv) waIdentity(jid string, confirm bool) uuid.UUID {
	e.t.Helper()
	ctx := context.Background()
	var pid uuid.UUID
	if err := e.adm.Pool.QueryRow(ctx, `INSERT INTO people (display_name) VALUES ('Fake Person') RETURNING id`).Scan(&pid); err != nil {
		e.t.Fatal(err)
	}
	var id uuid.UUID
	if err := e.adm.Pool.QueryRow(ctx, `INSERT INTO identities (person_id, kind, value, source) VALUES ($1, 'whatsapp_jid', $2, 'whatsapp') RETURNING id`, pid, jid).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	if confirm {
		if err := e.owner.ConfirmIdentityByID(ctx, id); err != nil {
			e.t.Fatal(err)
		}
	}
	return id
}

func (e *mcpEnv) waDraftCall(jid string) toolResp {
	return e.call(e.urlA, "wa-drafter", "draft_whatsapp_message", map[string]any{
		"text": "Fake message body.", "idempotency_key": key(), "recipient": map[string]any{"chat_jid": jid}})
}

func (e *mcpEnv) waState(id string) string {
	var st string
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT state FROM outbox.items WHERE id = $1::uuid`, id).Scan(&st); err != nil {
		e.t.Fatal(err)
	}
	return st
}

func TestMS05WhatsAppDraftToolsAreEnabledBehindTheControlRow(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	// Default: the control row is off, so the tool refuses and writes nothing.
	if r := e.waDraftCall(waChatConfirmed); !r.IsError || r.str("error") != "channel_disabled" {
		t.Fatalf("disabled channel: %s", r.Raw)
	}
	e.enableWA()
	e.openGate()
	e.waIdentity(waChatConfirmed, true)
	e.waIdentity(waChatCardOnly, false)
	r := e.waDraftCall(waChatConfirmed)
	if r.IsError || r.str("risk_class") != "A" || r.str("state") != "draft" {
		t.Fatalf("confirmed 1:1 draft: %s", r.Raw)
	}
	// Not confirmed and no outbound history: class B, never A.
	if r = e.waDraftCall(waChatCardOnly); r.IsError || r.str("risk_class") != "B" {
		t.Fatalf("unconfirmed 1:1 draft: %s", r.Raw)
	}
	// A group is class B; a missing recipient or a person is refused. Since BUI-28 r11 a
	// phone_e164 is accepted as that number's 1:1 chat (bui28_r11_test.go).
	if r = e.waDraftCall("120363000000000001@g.us"); r.IsError || r.str("risk_class") != "B" {
		t.Fatalf("group draft: %s", r.Raw)
	}
	bad := e.call(e.urlA, "wa-drafter", "draft_whatsapp_message", map[string]any{
		"text": "x", "idempotency_key": key(), "recipient": map[string]any{}})
	if !bad.IsError || bad.str("error") != "invalid_argument" {
		t.Fatalf("empty recipient: %s", bad.Raw)
	}
	bad = e.call(e.urlA, "wa-drafter", "draft_whatsapp_message", map[string]any{
		"text": "x", "idempotency_key": key(), "recipient": map[string]any{"group_name": "Family"}})
	if !bad.IsError || bad.str("error") != "recipient_form_unsupported" {
		t.Fatalf("group_name recipient: %s", bad.Raw)
	}
	bad = e.call(e.urlA, "wa-drafter", "draft_whatsapp_message", map[string]any{
		"text": "x", "idempotency_key": key(), "recipient": map[string]any{"person_id": "11111111-2222-4333-8444-555555555555"}})
	if !bad.IsError || bad.str("error") != "recipient_not_found" {
		t.Fatalf("unknown person recipient: %s", bad.Raw)
	}
	// Not in the drafter template (explicit grant only).
	if r = e.call(e.urlA, "grokbot-drafter", "draft_whatsapp_message", map[string]any{"text": "x"}); r.Status != 403 {
		t.Fatalf("drafter template: %d", r.Status)
	}
}

// Approve-time, WhatsApp: gate closed, confirmation revoked, a contacts-card-only number and
// a still-eligible chat are each refused with no state change. Since BUI-28 M3 the token
// path refuses every draft (token_approval_disabled); the R card is the only approval path
// and re-checks eligibility itself (internal/approval).
func TestMS05WhatsAppApproveTimeRecheck(t *testing.T) {
	approve := func(e *mcpEnv, d toolResp) toolResp {
		return e.call(e.urlA, "owner-approver", "approve_draft", map[string]any{"draft_id": d.str("draft_id"), "content_sha256": d.str("content_sha256")})
	}
	setup := func(t *testing.T) *mcpEnv {
		e := newMCPEnv(t)
		e.seed()
		e.enableWA()
		e.openGate()
		return e
	}

	t.Run("gate_closed_after_draft", func(t *testing.T) {
		e := setup(t)
		e.waIdentity(waChatConfirmed, true)
		d := e.waDraftCall(waChatConfirmed)
		if d.str("risk_class") != "A" {
			t.Fatalf("draft: %s", d.Raw)
		}
		if _, err := e.owner.ClassAGateSet(context.Background(), false, "owner_cli", "test_close"); err != nil {
			t.Fatal(err)
		}
		if r := approve(e, d); !r.IsError || r.str("error") != "token_approval_disabled" || e.waState(d.str("draft_id")) != "draft" {
			t.Fatalf("closed gate: %s state %s", r.Raw, e.waState(d.str("draft_id")))
		}
	})

	t.Run("confirmation_revoked_after_draft", func(t *testing.T) {
		e := setup(t)
		id := e.waIdentity(waChatConfirmed, true)
		d := e.waDraftCall(waChatConfirmed)
		if err := e.owner.UnconfirmIdentityByID(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if r := approve(e, d); !r.IsError || r.str("error") != "token_approval_disabled" || e.waState(d.str("draft_id")) != "draft" {
			t.Fatalf("revoked: %s", r.Raw)
		}
	})

	t.Run("contacts_card_only_number_is_refused", func(t *testing.T) {
		e := setup(t)
		id := e.waIdentity(waChatCardOnly, true)
		d := e.waDraftCall(waChatCardOnly)
		if err := e.owner.UnconfirmIdentityByID(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		// A live contact card lists the number (and the email route would accept it
		// for mail). WhatsApp never uses the card route.
		if _, err := e.adm.Pool.Exec(context.Background(), `
			INSERT INTO identities (person_id, kind, value, source)
			SELECT person_id, 'phone', '+15550100202', 'contacts' FROM identities WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if r := approve(e, d); !r.IsError || r.str("error") != "token_approval_disabled" || e.waState(d.str("draft_id")) != "draft" {
			t.Fatalf("card-only: %s", r.Raw)
		}
	})

	t.Run("still_eligible_is_refused_too", func(t *testing.T) {
		e := setup(t)
		e.waIdentity(waChatConfirmed, true)
		d := e.waDraftCall(waChatConfirmed)
		if r := approve(e, d); !r.IsError || r.str("error") != "token_approval_disabled" || e.waState(d.str("draft_id")) != "draft" {
			t.Fatalf("eligible: %s", r.Raw)
		}
	})

	t.Run("logs_carry_no_handle", func(t *testing.T) {
		e := setup(t)
		buf := captureLogs(t)
		e.waIdentity(waChatConfirmed, true)
		d := e.waDraftCall(waChatConfirmed)
		if _, err := e.owner.ClassAGateSet(context.Background(), false, "owner_cli", "test_close"); err != nil {
			t.Fatal(err)
		}
		approve(e, d)
		for _, f := range []string{"15550100201", "@s.whatsapp.net", "Fake message body"} {
			if strings.Contains(buf.String(), f) {
				t.Errorf("logs contain %q", f)
			}
		}
	})
}
