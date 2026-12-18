package mcp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// BUI-28 M3 (SA-RPT-118 s5.2): an owner-approver registry entry (and any entry holding an
// approve tool) loads as default-deny with the reason token_approval_disabled, and the log
// line says to use the R card. The other entries in the same registry load intact.
func TestBUI28M3_ApproverEntryLoadsAsDefaultDeny(t *testing.T) {
	buf := captureLogs(t)
	now := time.Now().UTC().Truncate(time.Second)
	row := func(name string, tools []string, life time.Duration) map[string]any {
		return map[string]any{"name": name, "hash": HashToken(name), "created_at": now.Format(time.RFC3339),
			"expires_at": now.Add(life).Format(time.RFC3339), "tools": tools}
	}
	b, _ := json.Marshal(map[string]any{"tokens": []map[string]any{
		row("owner-approver", Templates()[TemplateOwnerApprover].Tools, 24*time.Hour),
		row("viewer", []string{"get_draft_for_approval"}, 24*time.Hour),
		row("grokbot-drafter", DraftTemplateTools(), 24*time.Hour),
	}})
	cs, err := ParseTokenRegistry(string(b))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, c := range cs {
		got[c.Name] = c.Tools
	}
	if len(got["owner-approver"]) != 0 || len(got["viewer"]) != 0 {
		t.Fatalf("approve entries loaded with tools: %v", got)
	}
	if len(got["grokbot-drafter"]) != len(DraftTemplateTools()) {
		t.Fatalf("drafter lost its tools: %v", got["grokbot-drafter"])
	}
	logs := buf.String()
	if strings.Count(logs, "mcp token loaded as default-deny") != 2 ||
		strings.Count(logs, "token_approval_disabled (token approval is disabled; use the R card)") != 2 {
		t.Fatalf("default-deny log lines:\n%s", logs)
	}
}
