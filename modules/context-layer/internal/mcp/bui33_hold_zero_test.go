package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-33 (migration 067): MCP cancel_draft returns already_dispatched (not
// unavailable) once a draft has been claimed or sent, and tool descriptions
// reflect zero post-approval send hold.

func TestBUI33_CancelDraftOnSentDraftReturnsAlreadyDispatched(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	if _, err := e.owner.ControlEnable(context.Background(), "email", "owner_cli", "test_bui33"); err != nil {
		t.Fatal(err)
	}
	testutil.OpenRGateForTest(t, e.owner)

	exp := time.Now().Add(20 * 24 * time.Hour)
	const ashTok = "tok-bui33-primary"
	srv := New(e.mcpA, embed.Hash{}, AuthConfig{
		Clients: []ClientCredential{
			scopedClient(AshOwnerClient, ashTok, Templates()[TemplateAshOwnerDrafter], exp),
		},
		RatePerMinute:   100000,
		IPRatePerMinute: 100000,
	})
	if err := srv.SetSendConfig(ownerAddr, []string{ownerAddr}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	call := func(tool string, args map[string]any) toolResp {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": args},
		})
		status, raw := rpc(t, ts.URL, ashTok, string(body))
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

	// 1. Draft -> approve_with_owner_words -> immediate claim -> MarkSent.
	dr := call("draft_email", map[string]any{
		"mode":               "reply",
		"source_document_id": e.srcs["alice"],
		"body_text":          "Hello Alice, BUI-33 test.",
		"idempotency_key":    key(),
	})
	if dr.Status != 200 || dr.IsError {
		t.Fatalf("draft_email: %+v", dr)
	}
	draftID, hash := dr.str("draft_id"), dr.str("content_sha256")
	nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	ap := call("approve_with_owner_words", map[string]any{
		"draft_id":     draftID,
		"content_hash": hash,
		"words_at":     nowTS,
		"verified_by": map[string]any{
			"ash_position": 9333,
			"timestamp":    nowTS,
			"exact_words":  "yes send it",
		},
	})
	if ap.Status != 200 || ap.IsError || ap.str("code") != "ok" {
		t.Fatalf("approve_with_owner_words: %+v", ap)
	}

	disp := testutil.OpenRole(t, "context_dispatcher", 2)
	disp.SetClassAEligibility(e.mcpA)
	cl, err := disp.OutboxClaim(context.Background(), "email", "<bui33-mcp-0001@example.invalid>", 5*time.Minute)
	if err != nil || cl.Code != "ok" || cl.ID != draftID {
		t.Fatalf("immediate claim: %+v %v, want ok for %s", cl, err, draftID)
	}

	// 2. cancel_draft while sending returns already_dispatched (not unavailable).
	canSending := call("cancel_draft", map[string]any{"draft_id": draftID})
	if canSending.Status != 200 || !canSending.IsError || canSending.str("error") != "already_dispatched" {
		t.Fatalf("cancel_draft while sending = %+v, want error=already_dispatched", canSending)
	}

	// 3. MarkSent, then cancel_draft returns already_dispatched (not unavailable).
	if err := disp.MarkSent(context.Background(), draftID, ""); err != nil {
		t.Fatalf("MarkSent: %v", err)
	}
	canSent := call("cancel_draft", map[string]any{"draft_id": draftID})
	if canSent.Status != 200 || !canSent.IsError || canSent.str("error") != "already_dispatched" {
		t.Fatalf("cancel_draft on sent draft = %+v, want error=already_dispatched", canSent)
	}

	// 4. Verify tool descriptions reflect no send hold and already_dispatched.
	status, raw := rpc(t, ts.URL, ashTok, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if status != 200 {
		t.Fatalf("tools/list status = %d raw = %s", status, raw)
	}
	var listEnv struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &listEnv); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	descs := map[string]string{}
	for _, tl := range listEnv.Result.Tools {
		descs[tl.Name] = tl.Description
	}
	if !strings.Contains(descs["approve_with_owner_words"], "no send hold") ||
		!strings.Contains(descs["approve_with_owner_words"], "already_dispatched") ||
		strings.Contains(descs["approve_with_owner_words"], "30-second hold") {
		t.Errorf("approve_with_owner_words description = %q", descs["approve_with_owner_words"])
	}
	if !strings.Contains(descs["cancel_draft"], "already_dispatched") {
		t.Errorf("cancel_draft description = %q", descs["cancel_draft"])
	}
}
