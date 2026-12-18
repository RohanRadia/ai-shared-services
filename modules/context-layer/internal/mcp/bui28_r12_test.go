package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 r12 (Security Reviewer SA-RPT-128 S2 and N2): every owner-words recipient says where its name
// came from (name_source), and the result's warnings are always a list with warnings_recorded
// beside it. Fake example.invalid / +15550100xxx handles only; nothing sends.

func r12Recipients(t *testing.T, s *Server, channel string, target any) []map[string]any {
	t.Helper()
	raw, _ := json.Marshal(target)
	return s.ownerWordsRecipients(context.Background(), channel, raw, false)
}

func r12Expect(t *testing.T, got []map[string]any, want ...map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("recipients %v, want %v", got, want)
	}
	for i := range want {
		if fmt.Sprint(got[i]) != fmt.Sprint(want[i]) {
			t.Errorf("recipient %d: %v, want %v", i, got[i], want[i])
		}
	}
}

func TestBUI28R12_RecipientNameSource(t *testing.T) {
	st := testutil.Store(t)
	mcpStore := testutil.OpenRole(t, "context_mcp", 1)
	owner := testutil.OpenRole(t, "context_owner", 1)
	ctx := context.Background()
	s := &Server{Store: mcpStore}
	ident := func(name, kind, value string, confirmed, ownerConfirm bool) {
		t.Helper()
		var id string
		if err := st.Pool.QueryRow(ctx, `WITH p AS (INSERT INTO people (display_name) VALUES ($1) RETURNING id)
			INSERT INTO identities (person_id, kind, value, source, confirmed) SELECT p.id, $2, $3, 'contacts', $4 FROM p RETURNING id::text`,
			name, kind, value, confirmed).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if ownerConfirm {
			if _, err := owner.Pool.Exec(ctx, `UPDATE identities SET owner_confirmed_at = now(), confirmed = true WHERE id = $1::uuid`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	title := func(chat, title string) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, `
			WITH r AS (INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			           VALUES ('whatsapp', $1 || '/m1', '{}', $1, now(), 'done') RETURNING id)
			INSERT INTO documents (raw_item_id, source, source_id, kind, thread_id, title, body, occurred_at)
			SELECT r.id, 'whatsapp', $1 || '/m1', 'whatsapp', $1, $2, 'hi', now() FROM r`, chat, title); err != nil {
			t.Fatal(err)
		}
	}
	ident("Mum", "email", "mum@example.invalid", true, true)
	ident("Card Person", "email", "card@example.invalid", true, false) // contact-card confirmed without owner_confirmed_at -> people
	ident("Owner Confirmed WA", "whatsapp_jid", "15550100301@s.whatsapp.net", true, true)
	ident("Push Name", "whatsapp_jid", "15550100302@s.whatsapp.net", false, false)
	title("15550100303@s.whatsapp.net", "Title Says Mum")
	title("15550100302@s.whatsapp.net", "Ignored Title")
	title("120363000000000009@g.us", "Family Group")
	ident("+15550100304", "whatsapp_jid", "15550100304@s.whatsapp.net", true, true) // number-like name: dropped

	// Email: identity_confirmed, people, none; the address is always present.
	r12Expect(t, r12Recipients(t, s, "email", map[string]any{"mode": "new", "from": "owner@example.invalid",
		"to": []string{"Mum@example.invalid", "card@example.invalid"}, "cc": []string{"nobody@example.invalid"}}),
		map[string]any{"field": "to", "address": "Mum@example.invalid", "name": "Mum", "name_source": "identity_confirmed", "prior_contact_unknown": false},
		map[string]any{"field": "to", "address": "card@example.invalid", "name": "Card Person", "name_source": "people", "prior_contact_unknown": false},
		map[string]any{"field": "cc", "address": "nobody@example.invalid", "name": "", "name_source": "none", "prior_contact_unknown": false})

	wa := func(jid string, group bool) []map[string]any {
		return r12Recipients(t, s, "whatsapp", map[string]any{"chat_jid": jid, "is_group": group})
	}
	r12Expect(t, wa("15550100301@s.whatsapp.net", false),
		map[string]any{"kind": "1:1", "is_group": false, "thread_id": "", "name": "Owner Confirmed WA", "name_source": "identity_confirmed", "handle": "****0301", "prior_contact_unknown": false})
	// A person name wins over the chat title, and is unverified.
	r12Expect(t, wa("15550100302@s.whatsapp.net", false),
		map[string]any{"kind": "1:1", "is_group": false, "thread_id": "", "name": "Push Name", "name_source": "people", "handle": "****0302", "prior_contact_unknown": false})
	r12Expect(t, wa("15550100303@s.whatsapp.net", false),
		map[string]any{"kind": "1:1", "is_group": false, "thread_id": "", "name": "Title Says Mum", "name_source": "chat_title", "handle": "****0303", "prior_contact_unknown": false})
	r12Expect(t, wa("15550100304@s.whatsapp.net", false),
		map[string]any{"kind": "1:1", "is_group": false, "thread_id": "", "name": "", "name_source": "none", "handle": "****0304", "prior_contact_unknown": false})
	r12Expect(t, wa("15550100399@s.whatsapp.net", false),
		map[string]any{"kind": "1:1", "is_group": false, "thread_id": "", "name": "", "name_source": "none", "handle": "****0399", "prior_contact_unknown": false})
	// Groups: name_source describes group_name; no chat_jid returned.
	r12Expect(t, wa("120363000000000009@g.us", true),
		map[string]any{"kind": "GROUP", "is_group": true, "thread_id": "", "group_name": "Family Group", "name_source": "chat_title", "handle": "", "prior_contact_unknown": false})
	r12Expect(t, wa("120363000000000010@g.us", true),
		map[string]any{"kind": "GROUP", "is_group": true, "thread_id": "", "group_name": "", "name_source": "none", "handle": "", "prior_contact_unknown": false})

	// A failed lookup gives none and never an error (the approval is already recorded).
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	raw, _ := json.Marshal(map[string]any{"chat_jid": "15550100301@s.whatsapp.net"})
	r12Expect(t, s.ownerWordsRecipients(cctx, "whatsapp", raw, false),
		map[string]any{"kind": "1:1", "is_group": false, "thread_id": "", "name": "", "name_source": "none", "handle": "****0301", "prior_contact_unknown": false})
}

// N2: warnings is always an array; a draft with no recorded warnings (created before 061)
// returns [] and warnings_recorded false, never the string "unrecorded".
func TestBUI28R12_WarningsAlwaysArray(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	d := e.draft(AshOwnerClient, "spam", nil)
	if d.IsError || d.str("risk_class") != "B" {
		t.Fatalf("class B draft: %s", d.Raw)
	}
	tx, err := e.adm.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE outbox.items SET warnings = NULL WHERE id = $1::uuid`, d.str("draft_id")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := e.ownerWords(AshOwnerClient, d)
	if r.IsError || r.str("code") != "ok" {
		t.Fatalf("approve: %s", r.Raw)
	}
	w, ok := r.Body["warnings"].([]any)
	if !ok || len(w) != 0 || r.Body["warnings_recorded"] != false {
		t.Fatalf("unrecorded warnings: %s, want [] and warnings_recorded false", r.Raw)
	}
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": d.str("draft_id")})

	// A recorded draft with no warnings: [] and warnings_recorded true.
	a := e.draft(AshOwnerClient, "alice", nil)
	if a.IsError {
		t.Fatalf("draft: %s", a.Raw)
	}
	ra := e.ownerWords(AshOwnerClient, a)
	if ra.IsError {
		t.Fatalf("approve: %s", ra.Raw)
	}
	if _, ok := ra.Body["warnings"].([]any); !ok || ra.Body["warnings_recorded"] != true {
		t.Fatalf("recorded warnings: %s", ra.Raw)
	}
}

// S2 / SA-RPT-129 F-3 / BUI-34 Q2: the tool text tells primary bot to show the email
// address first (for email) and GROUP vs 1:1 + masked handle + wa: thread id
// first (for WhatsApp, never raw JID/number), and that name_source
// identity_confirmed means the owner confirmed the handle while the name text
// itself may still have come from the other side.
func TestBUI28R12_AddressFirstWording(t *testing.T) {
	e := newMCPEnv(t)
	_, raw := rpc(t, e.urlA, e.tokens[AshOwnerClient], `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	for _, want := range []string{"For email recipients show the address FIRST, before any name",
		"For WhatsApp recipients show GROUP vs 1:1 FIRST",
		"name_source identity_confirmed means the owner confirmed the handle",
		"name text itself may still have come from the other side",
		"warnings_recorded"} {
		if !strings.Contains(raw, want) {
			t.Errorf("tools/list lacks %q", want)
		}
	}
	if strings.Contains(raw, "owner_confirmed") {
		t.Errorf("tools/list still mentions owner_confirmed")
	}
}
