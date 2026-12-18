package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 r6 (Security Reviewer SA-RPT-122): MCP registry rules, scope isolation,
// approve_with_owner_words tool validation, hold/cancel, and log/audit privacy.

func TestBUI28OwnerWords_RegistryPolicyAndScopeIsolation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	row := func(name string, tools, syncSources []string, life time.Duration) map[string]any {
		m := map[string]any{
			"name":       name,
			"hash":       HashToken("tok-" + name),
			"created_at": now.Format(time.RFC3339),
			"tools":      tools,
		}
		if life > 0 {
			m["expires_at"] = now.Add(life).Format(time.RFC3339)
		}
		if len(syncSources) > 0 {
			m["sync_sources"] = syncSources
		}
		return m
	}

	// 1. Valid primary-bot-drafter entry (<= 30 days) loads intact; every invalid
	// combination loads as default-deny.
	regDoc, _ := json.Marshal(map[string]any{"tokens": []map[string]any{
		row(AshOwnerClient, AshOwnerDrafterTools(), nil, 30*24*time.Hour),
		row("grokbot-drafter", Templates()[TemplateGrokbotDrafter].Tools, nil, 60*24*time.Hour),
		row("owner-approver", Templates()[TemplateOwnerApprover].Tools, nil, 10*24*time.Hour),
		row("owner-audit", Templates()[TemplateOwnerAudit].Tools, nil, 60*24*time.Hour),
		row("grokbot-box", Templates()[TemplateGrokbotBox].Tools, Templates()[TemplateGrokbotBox].SyncSources, 60*24*time.Hour),
		row("claude-code", Templates()[TemplateClaudeCode].Tools, Templates()[TemplateClaudeCode].SyncSources, 60*24*time.Hour),
		row("box-reconcile", Templates()[TemplateBoxReconcile].Tools, nil, 60*24*time.Hour),
		row("existing-client", Templates()[TemplateExisting].Tools, Templates()[TemplateExisting].SyncSources, 0),
		// Misnamed entry holding approve_with_owner_words => default-deny.
		row("other-bot", AshOwnerDrafterTools(), nil, 10*24*time.Hour),
		row("grokbot-drafter-ow", []string{"approve_with_owner_words"}, nil, 10*24*time.Hour),
	}})
	clients, err := ParseTokenRegistry(string(regDoc))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]ClientCredential{}
	for _, c := range clients {
		byName[c.Name] = c
	}
	if !slices.Equal(byName[AshOwnerClient].Tools, AshOwnerDrafterTools()) {
		t.Fatalf("primary-bot-drafter loaded tools = %v, want %v", byName[AshOwnerClient].Tools, AshOwnerDrafterTools())
	}
	for _, denied := range []string{"owner-approver", "other-bot", "grokbot-drafter-ow"} {
		if len(byName[denied].Tools) != 0 {
			t.Errorf("%s loaded with tools %v, want default-deny", denied, byName[denied].Tools)
		}
	}

	// Entries named primary-bot-drafter that violate tool purity, sync_sources, or 30-day expiry => default-deny.
	badAshCases := []struct {
		desc  string
		entry map[string]any
	}{
		{"mixed with mail tool", row(AshOwnerClient, append(AshOwnerDrafterTools(), "search"), nil, 10*24*time.Hour)},
		{"mixed with notes tool", row(AshOwnerClient, append(AshOwnerDrafterTools(), "search_notes"), nil, 10*24*time.Hour)},
		{"mixed with ops tool", row(AshOwnerClient, append(AshOwnerDrafterTools(), "source_health"), nil, 10*24*time.Hour)},
		{"mixed with audit tool", row(AshOwnerClient, append(AshOwnerDrafterTools(), "list_send_audit"), nil, 10*24*time.Hour)},
		{"mixed with approve tool", row(AshOwnerClient, append(AshOwnerDrafterTools(), "approve_draft"), nil, 10*24*time.Hour)},
		{"with sync_sources", row(AshOwnerClient, AshOwnerDrafterTools(), []string{"notes"}, 10*24*time.Hour)},
		{"expiry 31 days", row(AshOwnerClient, AshOwnerDrafterTools(), nil, 31*24*time.Hour)},
		{"expiry 90 days", row(AshOwnerClient, AshOwnerDrafterTools(), nil, 90*24*time.Hour)},
		{"no expiry", row(AshOwnerClient, AshOwnerDrafterTools(), nil, 0)},
	}
	for _, tc := range badAshCases {
		b, _ := json.Marshal(map[string]any{"tokens": []map[string]any{tc.entry}})
		cs, err := ParseTokenRegistry(string(b))
		if err != nil {
			t.Fatalf("%s: parse error: %v", tc.desc, err)
		}
		if len(cs) != 1 || len(cs[0].Tools) != 0 || len(cs[0].SyncSources) != 0 {
			t.Errorf("%s: loaded %+v, want default-deny", tc.desc, cs)
		}
	}

	// 2. HTTP enforcement: every other token/template gets 403 for approve_with_owner_words
	// and does not see it in tools/list. approve_draft is refused for every client including primary-bot-drafter.
	// The per-IP limiter allows a burst of 30 requests; each phase gets its own
	// server (fresh limiter) so the assertions see the real 403, never a 429.
	newSrv := func() *httptest.Server {
		s := New(nil, embed.Hash{}, AuthConfig{
			LegacyToken:     "tok-legacy",
			Clients:         clients,
			RatePerMinute:   10000,
			IPRatePerMinute: 10000,
		})
		srv := httptest.NewServer(s.Handler())
		t.Cleanup(srv.Close)
		return srv
	}

	otherClients := []string{
		"grokbot-drafter", "owner-approver", "owner-audit", "grokbot-box",
		"claude-code", "box-reconcile", "existing-client", "other-bot", "grokbot-drafter-ow", "legacy",
	}
	owCall := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve_with_owner_words","arguments":{}}}`
	approveDraftCall := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"approve_draft","arguments":{"draft_id":"00000000-0000-4000-8000-000000000001","content_sha256":"` + strings.Repeat("a", 64) + `"}}}`

	for _, name := range otherClients {
		srv := newSrv()
		tok := "tok-" + name
		st, body := rpc(t, srv.URL, tok, owCall)
		if st != http.StatusForbidden || !strings.Contains(body, "tool_not_permitted") {
			t.Errorf("%s calling approve_with_owner_words: status %d body %s, want 403", name, st, body)
		}
		st, list := rpc(t, srv.URL, tok, listBody)
		if st != http.StatusOK {
			t.Fatalf("%s tools/list: %d %s", name, st, list)
		}
		if slices.Contains(listedTools(t, list), "approve_with_owner_words") {
			t.Errorf("%s tools/list exposes approve_with_owner_words", name)
		}
		st, body = rpc(t, srv.URL, tok, approveDraftCall)
		if st != http.StatusForbidden {
			t.Errorf("%s calling approve_draft: status %d body %s, want 403", name, st, body)
		}
	}

	// primary-bot-drafter sees approve_with_owner_words in tools/list with additionalProperties: false,
	// and gets 403 on approve_draft.
	srv := newSrv()
	st, list := rpc(t, srv.URL, "tok-"+AshOwnerClient, listBody)
	if st != http.StatusOK {
		t.Fatalf("primary-bot-drafter tools/list: %d %s", st, list)
	}
	if !slices.Contains(listedTools(t, list), "approve_with_owner_words") {
		t.Fatalf("primary-bot-drafter tools/list missing approve_with_owner_words: %s", list)
	}
	if !strings.Contains(list, `"additionalProperties":false`) {
		t.Errorf("tools/list schema missing additionalProperties:false: %s", list)
	}
	if st, body := rpc(t, srv.URL, "tok-"+AshOwnerClient, approveDraftCall); st != http.StatusForbidden {
		t.Errorf("primary-bot-drafter calling approve_draft: status %d body %s, want 403", st, body)
	}

	// 3. Belt-and-braces handler check: even if a misnamed client bypassed ParseTokenRegistry,
	// the approve_with_owner_words handler refuses it with not_permitted.
	bypass := New(nil, embed.Hash{}, AuthConfig{
		Clients: []ClientCredential{
			scopedClient("not-primary", "tok-not-primary", Scope{Tools: []string{"approve_with_owner_words", "approve_draft"}}, now.Add(time.Hour)),
		},
		RatePerMinute:   1000,
		IPRatePerMinute: 1000,
	})
	bypassSrv := httptest.NewServer(bypass.Handler())
	t.Cleanup(bypassSrv.Close)
	st, body := rpc(t, bypassSrv.URL, "tok-not-primary", owCall)
	if st != http.StatusOK || !strings.Contains(body, `not_permitted`) {
		t.Errorf("misnamed client handler check: status %d body %s, want not_permitted", st, body)
	}
	st, body = rpc(t, bypassSrv.URL, "tok-not-primary", approveDraftCall)
	if st != http.StatusOK || !strings.Contains(body, tokenApprovalDisabled) {
		t.Errorf("approve_draft handler check: status %d body %s, want %s", st, body, tokenApprovalDisabled)
	}
}

func TestBUI28OwnerWords_EndToEndFlowValidationHoldCancelAndLogPrivacy(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	if _, err := e.owner.ControlEnable(context.Background(), "email", "owner_cli", "test_ow"); err != nil {
		t.Fatal(err)
	}
	testutil.OpenRGateForTest(t, e.owner)

	// Build an MCP server with primary-bot-drafter + grokbot-drafter.
	exp := time.Now().Add(20 * 24 * time.Hour)
	ashTok := "tok-primary-bot-drafter"
	grokTok := "tok-grokbot-drafter"
	srv := New(e.mcpA, embed.Hash{}, AuthConfig{
		Clients: []ClientCredential{
			scopedClient(AshOwnerClient, ashTok, Templates()[TemplateAshOwnerDrafter], exp),
			scopedClient("grokbot-drafter", grokTok, Templates()[TemplateGrokbotDrafter], exp),
		},
		RatePerMinute:   100000,
		IPRatePerMinute: 100000,
	})
	if err := srv.SetSendConfig(ownerAddr, []string{ownerAddr}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	callAs := func(tok, tool string, args map[string]any) toolResp {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": args},
		})
		status, raw := rpc(t, ts.URL, tok, string(body))
		out := toolResp{Status: status, Raw: raw}
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if status == 200 && json.Unmarshal([]byte(raw), &env) == nil && len(env.Result.Content) > 0 {
			out.IsError = env.Result.IsError
			_ = json.Unmarshal([]byte(env.Result.Content[0].Text), &out.Body)
		}
		return out
	}

	const secretWords = "OWNER-WORDS-SECRET-7a9d yes please send that email to alice"

	// Create a class A draft as primary-bot-drafter.
	dRes := callAs(ashTok, "draft_email", map[string]any{
		"mode":               "reply",
		"source_document_id": e.srcs["alice"],
		"body_text":          bodySentinel,
		"idempotency_key":    key(),
	})
	if dRes.Status != 200 || dRes.IsError || dRes.str("draft_id") == "" || dRes.str("risk_class") != "A" {
		t.Fatalf("primary-bot draft class A failed: %+v", dRes)
	}
	draftID := dRes.str("draft_id")
	hash := dRes.str("content_sha256")
	nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	// Input validation checks.
	badInputs := []struct {
		name string
		args map[string]any
		want string
	}{
		{"prefix-only 8-hex hash", map[string]any{"draft_id": draftID, "content_hash": hash[:8], "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes"}}, "invalid_argument"},
		{"prefix-only 16-hex hash", map[string]any{"draft_id": draftID, "content_hash": hash[:16], "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes"}}, "invalid_argument"},
		{"unknown outer field", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes"}, "extra": true}, "invalid_argument"},
		{"unknown verified_by field", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes", "extra": 1}}, "invalid_argument"},
		{"missing verified_by", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS}, "verified_by_invalid"},
		{"missing words_at", map[string]any{"draft_id": draftID, "content_hash": hash, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes"}}, "words_at_required"},
		{"blank words_at", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": "   ", "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes"}}, "words_at_required"},
		{"malformed words_at", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": "2026-12-11T12:00:00", "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes"}}, "words_at_invalid"},
		{"zero ash_position", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 0, "timestamp": nowTS, "exact_words": "yes"}}, "verified_by_invalid"},
		{"timestamp without seconds", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": time.Now().UTC().Format("2006-01-02T15:04Z"), "exact_words": "yes"}}, "verified_by_invalid"},
		{"empty timestamp", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": "", "exact_words": "yes"}}, "verified_by_invalid"},
		{"empty exact_words", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "   "}}, "verified_by_invalid"},
		{"bidi in exact_words", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes\u202eno"}}, "verified_by_invalid"},
		{"too long exact_words", map[string]any{"draft_id": draftID, "content_hash": hash, "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": strings.Repeat("y", 501)}}, "verified_by_invalid"},
		{"wrong 64-hex hash", map[string]any{"draft_id": draftID, "content_hash": strings.Repeat("f", 64), "words_at": nowTS, "verified_by": map[string]any{"ash_position": 2500, "timestamp": nowTS, "exact_words": "yes"}}, "hash_mismatch"},
	}
	for _, tc := range badInputs {
		r := callAs(ashTok, "approve_with_owner_words", tc.args)
		// Note: SDK schema validation may return a JSON-RPC error or tool error with IsError=true.
		if tc.name == "unknown outer field" || tc.name == "unknown verified_by field" || tc.name == "missing verified_by" {
			if r.Status == 200 && !r.IsError && r.Body["ok"] == true {
				t.Errorf("%s unexpectedly succeeded: %+v", tc.name, r)
			}
			continue
		}
		if r.Status != 200 || !r.IsError || r.str("error") != tc.want {
			t.Errorf("%s: got status=%d isErr=%v body=%v raw=%s, want error %q", tc.name, r.Status, r.IsError, r.Body, r.Raw, tc.want)
		}
	}

	// Another client's draft -> not_found.
	otherDraft := callAs(grokTok, "draft_email", map[string]any{
		"mode":               "reply",
		"source_document_id": e.srcs["alice"],
		"body_text":          "from grokbot",
		"idempotency_key":    key(),
	})
	if otherDraft.Status != 200 || otherDraft.IsError {
		t.Fatalf("grokbot draft failed: %+v", otherDraft)
	}
	if r := callAs(ashTok, "approve_with_owner_words", map[string]any{
		"draft_id":     otherDraft.str("draft_id"),
		"content_hash": otherDraft.str("content_sha256"),
		"words_at":     nowTS,
		"verified_by":  map[string]any{"ash_position": 2501, "timestamp": nowTS, "exact_words": "yes"},
	}); r.Status != 200 || !r.IsError || r.str("error") != "not_found" {
		t.Errorf("other client's draft: %+v, want not_found", r)
	}
	// Cancel grokbot's draft to keep pending_cap free.
	_ = callAs(grokTok, "cancel_draft", map[string]any{"draft_id": otherDraft.str("draft_id")})

	// Class B draft -> approved since 061 (BUI-28 r11, SA-RPT-127 D1), with the resolved
	// recipient, risk_class and warnings in the result (D4).
	classBDraft := callAs(ashTok, "draft_email", map[string]any{
		"mode":               "reply",
		"source_document_id": e.srcs["spam"],
		"body_text":          "reply to unknown sender",
		"idempotency_key":    key(),
	})
	if classBDraft.Status != 200 || classBDraft.IsError || classBDraft.str("risk_class") != "B" {
		t.Fatalf("class B draft failed: %+v", classBDraft)
	}
	if r := callAs(ashTok, "approve_with_owner_words", map[string]any{
		"draft_id":     classBDraft.str("draft_id"),
		"content_hash": classBDraft.str("content_sha256"),
		"words_at":     nowTS,
		"verified_by":  map[string]any{"ash_position": 2502, "timestamp": nowTS, "exact_words": "yes"},
	}); r.Status != 200 || r.IsError || r.str("code") != "ok" || r.str("risk_class") != "B" || r.str("channel") != "email" ||
		fmt.Sprint(r.Body["warnings"]) != "[recipient_not_known]" || len(asList(r.Body["recipients"])) != 1 {
		t.Errorf("class B draft: %+v, want ok with class B, warnings and recipients", r)
	}
	_ = callAs(ashTok, "cancel_draft", map[string]any{"draft_id": classBDraft.str("draft_id")})

	// Capture slog output around a successful approve_with_owner_words call.
	buf := captureLogs(t)
	okRes := callAs(ashTok, "approve_with_owner_words", map[string]any{
		"draft_id":     draftID,
		"content_hash": hash,
		"words_at":     nowTS,
		"verified_by": map[string]any{
			"ash_position": 2505,
			"timestamp":    nowTS,
			"exact_words":  secretWords,
		},
	})
	if okRes.Status != 200 || okRes.IsError || okRes.Body["ok"] != true || okRes.str("code") != "ok" ||
		okRes.str("draft_id") != draftID || okRes.str("hash_prefix") != hash[:8] || okRes.str("hold_until") == "" {
		t.Fatalf("approve_with_owner_words failed: %+v", okRes)
	}
	holdUntil, err := time.Parse(time.RFC3339Nano, okRes.str("hold_until"))
	if err != nil {
		t.Fatalf("parse hold_until %q: %v", okRes.str("hold_until"), err)
	}
	if rem := time.Until(holdUntil); rem > 5*time.Second || rem < -30*time.Second {
		t.Fatalf("hold_until remaining = %v, want ~0s (BUI-33 / 067)", rem)
	}

	// Verify slog privacy: has tool, client, draft_id, code, hash_prefix; NEVER body, subject, address, or exact_words.
	logs := buf.String()
	for _, want := range []string{`"mcp.draft"`, `"approve_with_owner_words"`, AshOwnerClient, draftID, hash[:8]} {
		if !strings.Contains(logs, want) {
			t.Errorf("slog missing %q:\n%s", want, logs)
		}
	}
	for _, leak := range []string{bodySentinel, subjectSentinel, aliceAddr, ownerAddr, spamAddr, secretWords} {
		if strings.Contains(logs, leak) {
			t.Errorf("slog leaked %q:\n%s", leak, logs)
		}
	}

	// Verify DB audit rows contain no body, subject, address, or exact_words.
	var auditAll string
	if err := e.adm.Pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(detail::text, E'\n'), '') FROM send_audit.events WHERE draft_id = $1::uuid`, draftID).Scan(&auditAll); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{bodySentinel, subjectSentinel, aliceAddr, ownerAddr, secretWords} {
		if strings.Contains(auditAll, leak) {
			t.Errorf("send_audit.events leaked %q:\n%s", leak, auditAll)
		}
	}

	// Verify approvals.owner_words stored verified_by verbatim.
	var storedWords string
	if err := e.adm.Pool.QueryRow(context.Background(),
		`SELECT owner_words::text FROM outbox.approvals WHERE draft_id = $1::uuid`, draftID).Scan(&storedWords); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(storedWords, secretWords) || !strings.Contains(storedWords, "2505") {
		t.Errorf("approvals.owner_words = %s, want exact_words and ash_position", storedWords)
	}

	// Before dispatch: cancel_draft voids the approved draft so dispatcher cannot claim it.
	can := callAs(ashTok, "cancel_draft", map[string]any{"draft_id": draftID})
	if can.Status != 200 || can.IsError || can.str("state") != "cancelled" {
		t.Fatalf("cancel_draft before dispatch: %+v", can)
	}
	disp := testutil.OpenRole(t, "context_dispatcher", 2)
	c, err := disp.OutboxClaim(context.Background(), "email", "<ow-hold-check-0001@example.invalid>", 5*time.Minute)
	if err != nil || c.Code != "none" {
		t.Fatalf("claim after cancel: %+v %v, want none", c, err)
	}
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}
