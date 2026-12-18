package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 r11 (Security Reviewer SA-RPT-127, migration 061): approve_with_owner_words accepts
// classes A, B and F; its result lists the resolved recipients, risk_class and
// warnings (D4); draft_whatsapp_message accepts recipient.phone_e164. Fake
// example.invalid / +15550100xxx handles only; nothing sends.

func (e *mcpEnv) r11Setup() {
	e.t.Helper()
	e.seed()
	e.enableEmail()
	e.openGate()
	testutil.OpenRGateForTest(e.t, e.owner)
}

var r11Pos int64 = 5400

func (e *mcpEnv) ownerWords(client string, d toolResp) toolResp {
	e.t.Helper()
	r11Pos++
	nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	return e.call(e.urlA, client, "approve_with_owner_words", map[string]any{
		"draft_id": d.str("draft_id"), "content_hash": d.str("content_sha256"),
		"words_at": nowTS,
		"verified_by": map[string]any{"ash_position": r11Pos,
			"timestamp": nowTS, "exact_words": "yes send it"}})
}

func paths(r toolResp) string {
	a, _ := r.Body["approval"].(map[string]any)
	return fmt.Sprint(a["paths"])
}

func TestBUI28R11_ClassBEmailOwnerWordsResultAndAudit(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	// A reply to an unknown sender is class B with recipient_not_known.
	d := e.draft(AshOwnerClient, "spam", nil)
	if d.IsError || d.str("risk_class") != "B" || fmt.Sprint(d.Body["warnings"]) != "[recipient_not_known]" {
		t.Fatalf("class B draft: %s", d.Raw)
	}
	// The draft tells primary bot that class B can be approved with its words.
	if p := paths(d); !strings.Contains(p, "owner_words") {
		t.Fatalf("approval paths %s lack owner_words", p)
	}
	// Another client's class B draft does not advertise it.
	if o := e.draft("grokbot-drafter", "spam", nil); o.IsError || strings.Contains(paths(o), "owner_words") {
		t.Fatalf("grokbot paths: %s", o.Raw)
	} else {
		e.free(o)
	}

	r := e.ownerWords(AshOwnerClient, d)
	if r.Status != 200 || r.IsError || r.str("code") != "ok" {
		t.Fatalf("approve class B: %s", r.Raw)
	}
	if r.str("risk_class") != "B" || r.str("channel") != "email" || r.str("hold_until") == "" ||
		fmt.Sprint(r.Body["warnings"]) != "[recipient_not_known]" || r.Body["warnings_recorded"] != true {
		t.Fatalf("result fields: %s", r.Raw)
	}
	rc, _ := r.Body["recipients"].([]any)
	if len(rc) != 1 {
		t.Fatalf("recipients: %s", r.Raw)
	}
	r0, _ := rc[0].(map[string]any)
	if r0["field"] != "to" || r0["address"] != spamAddr || r0["name"] != "Someone" || r0["name_source"] != "people" {
		t.Fatalf("recipient: %v", r0)
	}
	// D5: the approved event records the class and the warnings.
	var class, raw string
	if err := e.adm.Pool.QueryRow(context.Background(),
		`SELECT risk_class, detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`,
		d.str("draft_id")).Scan(&class, &raw); err != nil {
		t.Fatal(err)
	}
	var det map[string]any
	_ = json.Unmarshal([]byte(raw), &det)
	if class != "B" || det["warnings"] != "recorded" || det["warning_1"] != "recipient_not_known" || strings.Contains(raw, spamAddr) {
		t.Fatalf("approved event: %s %s", class, raw)
	}
	// D3: the same draft cannot be approved twice; a used ash_position is refused.
	r11Pos--
	d2 := e.draft(AshOwnerClient, "replyto_elsewhere", nil)
	if d2.IsError {
		t.Fatalf("second draft: %s", d2.Raw)
	}
	if r := e.ownerWords(AshOwnerClient, d2); !r.IsError || r.str("error") != "words_reused" {
		t.Fatalf("replayed ash_position: %s", r.Raw)
	}
	// The hold applies: cancel_draft still voids the class B approval.
	if c := e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": d.str("draft_id")}); c.IsError || c.str("state") != "cancelled" {
		t.Fatalf("cancel during hold: %s", c.Raw)
	}
}

// D1/D6: any other client gets 403 for approve_with_owner_words, class B included.
func TestBUI28R11_OtherClientsGet403(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	d := e.draft(AshOwnerClient, "spam", nil)
	if d.IsError || d.str("risk_class") != "B" {
		t.Fatalf("class B draft: %s", d.Raw)
	}
	for _, c := range []string{"grokbot-drafter", "owner-approver", "owner-audit", "wa-drafter"} {
		if r := e.ownerWords(c, d); r.Status != 403 {
			t.Errorf("%s: status %d (%s), want 403", c, r.Status, r.Raw)
		}
	}
	if st := e.waState(d.str("draft_id")); st != "draft" {
		t.Fatalf("state after refused calls: %s", st)
	}
}

// E and G stay refused at the MCP level too (G via an email row is not constructible
// through the tools; E is a forward).
func TestBUI28R11_ClassEStillRefused(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	d := e.draft(AshOwnerClient, "alice", map[string]any{"mode": "forward", "to": []map[string]any{{"address": "x@example.invalid"}}})
	if d.IsError || d.str("risk_class") != "E" {
		t.Fatalf("class E draft: %s", d.Raw)
	}
	if strings.Contains(paths(d), "owner_words") {
		t.Fatalf("class E advertises owner_words: %s", d.Raw)
	}
	if r := e.ownerWords(AshOwnerClient, d); !r.IsError || r.str("error") != "class_a_only" {
		t.Fatalf("class E: %s", r.Raw)
	}
}

func TestBUI28R11_WhatsAppRecipientShapes(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	e.enableWA()
	e.waIdentity(waChatCardOnly, false) // unconfirmed: class B, named "Fake Person"
	wa := func(rcpt map[string]any, idem string) toolResp {
		return e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
			"text": "Fake message body.", "idempotency_key": idem, "recipient": rcpt})
	}
	byJID := wa(map[string]any{"chat_jid": waChatCardOnly}, key())
	byPhone := wa(map[string]any{"phone_e164": "+" + strings.TrimSuffix(waChatCardOnly, "@s.whatsapp.net")}, key())
	if byJID.IsError || byPhone.IsError {
		t.Fatalf("drafts: %s / %s", byJID.Raw, byPhone.Raw)
	}
	// Classified exactly as the chat_jid: same class, same warnings, same content hash.
	if byPhone.str("risk_class") != byJID.str("risk_class") || byPhone.str("risk_class") != "B" ||
		byPhone.str("content_sha256") != byJID.str("content_sha256") || fmt.Sprint(byPhone.Body["warnings"]) != fmt.Sprint(byJID.Body["warnings"]) {
		t.Fatalf("phone draft differs from chat_jid draft:\n%s\n%s", byPhone.Raw, byJID.Raw)
	}
	var tj, tp string
	q := `SELECT target::text FROM outbox.items WHERE id = $1::uuid`
	if err := e.adm.Pool.QueryRow(context.Background(), q, byJID.str("draft_id")).Scan(&tj); err != nil {
		t.Fatal(err)
	}
	if err := e.adm.Pool.QueryRow(context.Background(), q, byPhone.str("draft_id")).Scan(&tp); err != nil {
		t.Fatal(err)
	}
	if tj != tp || !strings.Contains(tp, waChatCardOnly) {
		t.Fatalf("targets differ: %s vs %s", tj, tp)
	}
	if !strings.Contains(paths(byPhone), "owner_words") {
		t.Fatalf("WhatsApp class B paths: %s", byPhone.Raw)
	}
	// Owner-words approval of the 1:1 class B draft: the result names the person and masked handle (never raw chat_jid; BUI-34).
	r := e.ownerWords(AshOwnerClient, byPhone)
	if r.IsError || r.str("risk_class") != "B" || r.str("channel") != "whatsapp" {
		t.Fatalf("approve WhatsApp class B: %s", r.Raw)
	}
	rc, _ := r.Body["recipients"].([]any)
	if len(rc) != 1 || fmt.Sprint(rc[0]) != fmt.Sprint(map[string]any{"kind": "1:1", "is_group": false, "thread_id": "", "name": "Fake Person", "name_source": "people", "handle": "****0202", "prior_contact_unknown": false}) {
		t.Fatalf("WhatsApp recipient: %s", r.Raw)
	}
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": byJID.str("draft_id")})
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": byPhone.str("draft_id")})

	// A group: class B with group_chat; the result flags the group without leaking chat_jid (BUI-34).
	g := wa(map[string]any{"chat_jid": "120363000000000001@g.us"}, key())
	if g.IsError || g.str("risk_class") != "B" || fmt.Sprint(g.Body["warnings"]) != "[group_chat]" {
		t.Fatalf("group draft: %s", g.Raw)
	}
	r = e.ownerWords(AshOwnerClient, g)
	rc, _ = r.Body["recipients"].([]any)
	if r.IsError || len(rc) != 1 {
		t.Fatalf("approve group: %s", r.Raw)
	}
	if g0, _ := rc[0].(map[string]any); g0["is_group"] != true || g0["kind"] != "GROUP" {
		t.Fatalf("group recipient: %v", g0)
	} else if _, hasJID := g0["chat_jid"]; hasJID {
		t.Fatalf("group recipient leaked chat_jid: %v", g0)
	} else if _, ok := g0["group_name"]; !ok || g0["name_source"] != "none" {
		t.Fatalf("group recipient has no group_name or a wrong name_source: %v", g0)
	}
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": g.str("draft_id")})

	// Refusals: malformed phone (invalid_argument naming the form), group_name
	// (recipient_form_unsupported, a clear message), unknown person_id (recipient_not_found),
	// two fields or none (invalid_argument).
	for _, bad := range []string{"15550100202", "+0447700900", "+12345", "+1555999999912345", "+44 7700900202", "+44-7700900202"} {
		r := wa(map[string]any{"phone_e164": bad}, key())
		if !r.IsError || r.str("error") != "invalid_argument" || !strings.Contains(r.str("message"), "E.164") {
			t.Errorf("phone %q: %s", bad, r.Raw)
		}
	}
	if r := wa(map[string]any{"group_name": "Family"}, key()); !r.IsError || r.str("error") != "recipient_form_unsupported" || !strings.Contains(r.str("message"), "recipient.chat_jid") {
		t.Errorf("group_name: %s", r.Raw)
	}
	if r := wa(map[string]any{"person_id": "11111111-2222-4333-8444-555555555555"}, key()); !r.IsError || r.str("error") != "recipient_not_found" {
		t.Errorf("unknown person_id: %s", r.Raw)
	}
	for _, rcpt := range []map[string]any{{}, {"chat_jid": waChatCardOnly, "phone_e164": "+15550100202"}, {"chat_jid": waChatCardOnly, "person_id": "x"}} {
		if r := wa(rcpt, key()); !r.IsError || r.str("error") != "invalid_argument" {
			t.Errorf("%v: %s", rcpt, r.Raw)
		}
	}
	if n := e.count(`SELECT count(*) FROM outbox.items WHERE state = 'draft' AND created_by = 'primary-bot-drafter'`); n != 0 {
		t.Fatalf("a refused recipient left %d drafts", n)
	}
}

// The tool schema documents every recipient shape.
func TestBUI28R11_RecipientSchemaAndWording(t *testing.T) {
	e := newMCPEnv(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	_, raw := rpc(t, e.urlA, e.tokens[AshOwnerClient], body)
	for _, want := range []string{"phone_e164", "E.164", "recipient_form_unsupported", "chat turn number (tNNN)",
		"never words taken from", "class A, B or F"} {
		if !strings.Contains(raw, want) {
			t.Errorf("tools/list lacks %q", want)
		}
	}
	if strings.Contains(raw, "transcript position") {
		t.Error("tools/list still says transcript position")
	}
}

func (e *mcpEnv) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.adm.Pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}
