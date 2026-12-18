package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 r13 follow-up (migration 064): MCP approve_with_owner_words words_at
// input field, 24 h window, verified_by.timestamp without a time window, and
// updated schema/description wording.

func TestBUI28R13b_WordsAtEndToEndAndRefusals(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.enableEmail()
	e.openGate()

	callOW := func(d toolResp, pos int64, verifiedTS string, wordsAt any, includeWordsAt bool) toolResp {
		t.Helper()
		args := map[string]any{
			"draft_id":     d.str("draft_id"),
			"content_hash": d.str("content_sha256"),
			"verified_by": map[string]any{
				"ash_position": pos,
				"timestamp":    verifiedTS,
				"exact_words":  "yes send it",
			},
		}
		if includeWordsAt {
			args["words_at"] = wordsAt
		}
		return e.call(e.urlA, AshOwnerClient, "approve_with_owner_words", args)
	}

	now := time.Now().UTC().Truncate(time.Second)
	nowTS := now.Format(time.RFC3339)

	// 0. R gate closed (default state before opening) -> r_not_enabled.
	d := e.draft(AshOwnerClient, "alice", nil)
	if d.IsError {
		t.Fatalf("draft: %s", d.Raw)
	}
	if r := callOW(d, 8099, nowTS, nowTS, true); !r.IsError || r.str("error") != "r_not_enabled" {
		t.Fatalf("R gate closed: %s, want r_not_enabled", r.Raw)
	}
	testutil.OpenRGateForTest(t, e.owner)

	// 1. Missing / blank / malformed / future / >24h words_at are refused with clear errors.
	refusals := []struct {
		name           string
		wordsAt        any
		includeWordsAt bool
		wantCode       string
	}{
		{"missing words_at", nil, false, "words_at_required"},
		{"empty words_at", "", true, "words_at_required"},
		{"blank words_at", "   ", true, "words_at_required"},
		{"malformed no tz", "2026-12-11T12:00:00", true, "words_at_invalid"},
		{"malformed garbage", "yesterday", true, "words_at_invalid"},
		{"malformed over 40 chars", "2026-12-11T12:00:00.12345678901234567890Z", true, "words_at_invalid"},
		{"future words_at", now.Add(2 * time.Minute).Format(time.RFC3339), true, "words_at_future"},
		{"older than 24 h", now.Add(-24*time.Hour - time.Minute).Format(time.RFC3339), true, "words_at_too_old"},
	}
	for i, tc := range refusals {
		r := callOW(d, int64(8100+i), nowTS, tc.wordsAt, tc.includeWordsAt)
		if r.Status != 200 || !r.IsError || r.str("error") != tc.wantCode {
			t.Errorf("%s: got status=%d isErr=%v body=%v raw=%s, want %q", tc.name, r.Status, r.IsError, r.Body, r.Raw, tc.wantCode)
		}
		if !strings.Contains(r.str("message"), "words_at") {
			t.Errorf("%s: message %q does not mention words_at", tc.name, r.str("message"))
		}
	}

	// 2. words_at 23 h old is accepted (also proves words spoken before draft creation within 24 h are accepted).
	words23h := now.Add(-23 * time.Hour).Format(time.RFC3339)
	if r := callOW(d, 8110, nowTS, words23h, true); r.Status != 200 || r.IsError || r.str("code") != "ok" {
		t.Fatalf("23 h old words_at: %s", r.Raw)
	}
	// Audit detail carries words_at = words23h and verified_at = nowTS.
	var rawDet string
	if err := e.adm.Pool.QueryRow(context.Background(),
		`SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`,
		d.str("draft_id")).Scan(&rawDet); err != nil {
		t.Fatal(err)
	}
	var det map[string]any
	if err := json.Unmarshal([]byte(rawDet), &det); err != nil {
		t.Fatal(err)
	}
	if det["words_at"] != words23h || det["verified_at"] != nowTS {
		t.Fatalf("approved audit detail = %v, want words_at=%q verified_at=%q", det, words23h, nowTS)
	}

	// 3. A verified_by.timestamp that is 90 minutes old no longer refuses when words_at is fresh.
	d2 := e.draft(AshOwnerClient, "alice", nil)
	if d2.IsError {
		t.Fatalf("draft 2: %s", d2.Raw)
	}
	verified90m := now.Add(-90 * time.Minute).Format(time.RFC3339)
	freshWords := now.Add(-1 * time.Minute).Format(time.RFC3339)
	if r := callOW(d2, 8111, verified90m, freshWords, true); r.Status != 200 || r.IsError || r.str("code") != "ok" {
		t.Fatalf("90m-old verified_by.timestamp with fresh words_at: %s", r.Raw)
	}

	// 4. Replay, hash mismatch, and daily cap still refuse as before.
	d3 := e.draft(AshOwnerClient, "alice", nil)
	if d3.IsError {
		t.Fatalf("draft 3: %s", d3.Raw)
	}
	// Replay (reusing pos 8111).
	if r := callOW(d3, 8111, nowTS, nowTS, true); !r.IsError || r.str("error") != "words_reused" {
		t.Fatalf("replay: %s, want words_reused", r.Raw)
	}
	// Hash mismatch.
	badHash := e.call(e.urlA, AshOwnerClient, "approve_with_owner_words", map[string]any{
		"draft_id":     d3.str("draft_id"),
		"content_hash": strings.Repeat("b", 64),
		"words_at":     nowTS,
		"verified_by":  map[string]any{"ash_position": 8112, "timestamp": nowTS, "exact_words": "yes"},
	})
	if !badHash.IsError || badHash.str("error") != "hash_mismatch" {
		t.Fatalf("wrong hash: %s, want hash_mismatch", badHash.Raw)
	}
	// Fill remaining cap slots (#3, #4, #5), then #6 hits r_daily_cap.
	for i := 0; i < 3; i++ {
		cur := d3
		if i > 0 {
			cur = e.draft(AshOwnerClient, "alice", nil)
			if cur.IsError {
				t.Fatalf("cap draft %d: %s", i, cur.Raw)
			}
		}
		if r := callOW(cur, int64(8112+i), nowTS, nowTS, true); r.IsError || r.str("code") != "ok" {
			t.Fatalf("cap approve %d: %s", i, r.Raw)
		}
	}
	d6 := e.draft(AshOwnerClient, "alice", nil)
	if d6.IsError {
		t.Fatalf("draft 6: %s", d6.Raw)
	}
	if r := callOW(d6, 8116, nowTS, nowTS, true); !r.IsError || r.str("error") != "r_daily_cap" {
		t.Fatalf("6th approval: %s, want r_daily_cap", r.Raw)
	}
}

func TestBUI28R13b_SchemaAndDescriptionDocumentWordsAt(t *testing.T) {
	e := newMCPEnv(t)
	_, raw := rpc(t, e.urlA, e.tokens[AshOwnerClient], `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	var env struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				InputSchema struct {
					Properties map[string]any `json:"properties"`
					Required   []string       `json:"required"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatal(err)
	}
	for _, tool := range env.Result.Tools {
		if tool.Name != "approve_with_owner_words" {
			continue
		}
		if _, ok := tool.InputSchema.Properties["words_at"]; !ok {
			t.Fatalf("approve_with_owner_words schema missing words_at property")
		}
		if !slices.Contains(tool.InputSchema.Required, "words_at") {
			t.Fatalf("approve_with_owner_words required = %v, want words_at included", tool.InputSchema.Required)
		}
		for _, want := range []string{
			"words_at",
			"24 hours",
			"when primary bot verified the words",
			"send once available",
			"specific message or task",
			"re-show the render",
			"For email recipients show the address FIRST",
			"For WhatsApp recipients show GROUP vs 1:1 FIRST",
			"never the time of the approval call, never invented",
		} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("approve_with_owner_words description lacks %q", want)
			}
		}
		return
	}
	t.Fatal("approve_with_owner_words not found in tools/list")
}
