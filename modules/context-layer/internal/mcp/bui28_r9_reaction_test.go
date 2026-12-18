package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
)

// BUI-28 r9: reaction hardening in code for primary-bot-drafter.
// draft_whatsapp_reaction is refused both in sendViolation (registry load) and
// in the draftWhatsAppReaction handler (defence in depth), without changing
// behaviour for other clients.

func TestBUI28R9_AshOwnerDrafterReactionHardening(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	parseSingle := func(name string, tools []string, life time.Duration) ClientCredential {
		t.Helper()
		entry := map[string]any{
			"name":       name,
			"hash":       HashToken("tok-" + name),
			"created_at": now.Format(time.RFC3339),
			"expires_at": now.Add(life).Format(time.RFC3339),
			"tools":      tools,
		}
		raw, err := json.Marshal(map[string]any{"tokens": []map[string]any{entry}})
		if err != nil {
			t.Fatal(err)
		}
		cs, err := parseTokenRegistryAt(string(raw), now)
		if err != nil {
			t.Fatalf("parseTokenRegistryAt(%s): %v", name, err)
		}
		if len(cs) != 1 {
			t.Fatalf("got %d credentials, want 1", len(cs))
		}
		return cs[0]
	}

	// (i) primary-bot-drafter with the 6 tools and 30-day expiry loads intact.
	t.Run("ash_six_tools_loads_intact", func(t *testing.T) {
		c := parseSingle(AshOwnerClient, AshOwnerDrafterTools(), 30*24*time.Hour)
		if !slices.Equal(c.Tools, AshOwnerDrafterTools()) {
			t.Fatalf("loaded tools = %v, want %v", c.Tools, AshOwnerDrafterTools())
		}
	})

	// (ii) the same entry plus draft_whatsapp_reaction loads as default-deny.
	t.Run("ash_six_tools_plus_reaction_default_deny", func(t *testing.T) {
		withReaction := append(slices.Clone(AshOwnerDrafterTools()), "draft_whatsapp_reaction")
		c := parseSingle(AshOwnerClient, withReaction, 30*24*time.Hour)
		if len(c.Tools) != 0 || len(c.SyncSources) != 0 {
			t.Fatalf("loaded %+v, want default-deny (empty tools)", c)
		}
	})

	// (iii) primary-bot-drafter with draft tools + draft_whatsapp_reaction and NO owner-words => default-deny.
	t.Run("ash_draft_tools_plus_reaction_without_owner_words_default_deny", func(t *testing.T) {
		draftOnlyWithReaction := slices.Clone(DraftTools) // includes draft_whatsapp_reaction, no OwnerWordsTools
		c := parseSingle(AshOwnerClient, draftOnlyWithReaction, 30*24*time.Hour)
		if len(c.Tools) != 0 || len(c.SyncSources) != 0 {
			t.Fatalf("loaded %+v, want default-deny (empty tools)", c)
		}
	})

	// (iv) THE LIVE v16 ROW: exact sorted 6-tool list, no sync_sources, 30 days expiry => loads intact.
	t.Run("live_v16_row_loads_intact", func(t *testing.T) {
		liveV16Tools := []string{
			"approve_with_owner_words",
			"cancel_draft",
			"draft_email",
			"draft_whatsapp_message",
			"get_draft",
			"list_drafts",
		}
		c := parseSingle(AshOwnerClient, liveV16Tools, 30*24*time.Hour)
		if !slices.Equal(c.Tools, liveV16Tools) {
			t.Fatalf("live v16 row loaded tools = %v, want %v", c.Tools, liveV16Tools)
		}
		if len(c.SyncSources) != 0 {
			t.Fatalf("live v16 row sync_sources = %v, want empty", c.SyncSources)
		}
	})

	// (v) Handler defence in depth: even if primary-bot-drafter bypassed ParseTokenRegistry
	// and had draft_whatsapp_reaction in its Scope, the handler refuses with not_permitted
	// and logs no arguments or content.
	t.Run("handler_refuses_ash_owner_client", func(t *testing.T) {
		const secretEmoji = "SECRET-REACTION-EMOJI"
		const secretDocID = "00000000-0000-4000-8000-000000000099"
		const secretKey = "idem-secret-r9-reaction"

		bypass := New(nil, embed.Hash{}, AuthConfig{
			Clients: []ClientCredential{
				scopedClient(AshOwnerClient, "tok-primary-bypass", Scope{Tools: []string{"draft_whatsapp_reaction"}}, now.Add(time.Hour)),
			},
			RatePerMinute:   1000,
			IPRatePerMinute: 1000,
		})
		srv := httptest.NewServer(bypass.Handler())
		t.Cleanup(srv.Close)

		buf := captureLogs(t)
		callBody, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "draft_whatsapp_reaction",
				"arguments": map[string]any{
					"target_document_id": secretDocID,
					"emoji":              secretEmoji,
					"idempotency_key":    secretKey,
				},
			},
		})
		st, raw := rpc(t, srv.URL, "tok-primary-bypass", string(callBody))
		if st != http.StatusOK {
			t.Fatalf("status = %d, raw = %s, want 200 tool error", st, raw)
		}
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(raw), &env); err != nil || !env.Result.IsError || len(env.Result.Content) == 0 {
			t.Fatalf("unexpected response: %s", raw)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &body); err != nil {
			t.Fatalf("parse tool error body: %v (%s)", err, raw)
		}
		msg, _ := body["message"].(string)
		if body["error"] != "not_permitted" || !strings.Contains(msg, "draft_whatsapp_reaction") {
			t.Fatalf("tool error = %v, want error=not_permitted mentioning draft_whatsapp_reaction", body)
		}
		logs := buf.String()
		for _, leak := range []string{secretEmoji, secretDocID, secretKey} {
			if strings.Contains(logs, leak) {
				t.Errorf("logs leaked %q:\n%s", leak, logs)
			}
		}
		if strings.Contains(raw, secretEmoji) || strings.Contains(raw, secretDocID) || strings.Contains(raw, secretKey) {
			t.Errorf("response leaked arguments: %s", raw)
		}
	})

	// (vi) Other clients are unchanged: grokbot-drafter with DraftTemplateTools()
	// and grokbot-drafter with full DraftTools (incl. both WhatsApp tools, no owner-words)
	// still load intact.
	t.Run("other_clients_unchanged", func(t *testing.T) {
		gTpl := parseSingle("grokbot-drafter", DraftTemplateTools(), 60*24*time.Hour)
		if !slices.Equal(gTpl.Tools, DraftTemplateTools()) {
			t.Fatalf("grokbot-drafter DraftTemplateTools loaded %v, want %v", gTpl.Tools, DraftTemplateTools())
		}
		gAll := parseSingle("grokbot-drafter", DraftTools, 60*24*time.Hour)
		if !slices.Equal(gAll.Tools, DraftTools) {
			t.Fatalf("grokbot-drafter DraftTools loaded %v, want %v", gAll.Tools, DraftTools)
		}
	})
}
