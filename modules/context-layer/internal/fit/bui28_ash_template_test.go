package fit

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/mcp"
)

// BUI-28 (Security Reviewer SA-RPT-124): align the primary-bot-drafter template with the
// live registry row (the 4 email draft tools + draft_whatsapp_message +
// approve_with_owner_words; never draft_whatsapp_reaction or any ApproveTools).

func TestBUI28AshTemplate_ExactSixTools(t *testing.T) {
	want := sorted([]string{
		"draft_email",
		"list_drafts",
		"get_draft",
		"cancel_draft",
		"draft_whatsapp_message",
		"approve_with_owner_words",
	})
	got := sorted(mcp.AshOwnerDrafterTools())
	if !slices.Equal(got, want) {
		t.Fatalf("AshOwnerDrafterTools() sorted = %v, want %v", got, want)
	}
	tplGot := sorted(mcp.Templates()[mcp.TemplateAshOwnerDrafter].Tools)
	if !slices.Equal(tplGot, want) {
		t.Fatalf("Templates()[primary-bot-drafter].Tools sorted = %v, want %v", tplGot, want)
	}
}

func TestBUI28AshTemplate_OtherTemplatesOmitWhatsApp(t *testing.T) {
	for name, sc := range mcp.Templates() {
		if name == mcp.TemplateAshOwnerDrafter {
			continue
		}
		for _, wa := range []string{"draft_whatsapp_message", "draft_whatsapp_reaction"} {
			if slices.Contains(sc.Tools, wa) {
				t.Errorf("template %s must not grant %s", name, wa)
			}
		}
	}
}

func TestBUI28AshTemplate_NoTemplateGrantsReactionOrApproveTools(t *testing.T) {
	approveForbidden := []string{"approve_draft", "reject_draft", "get_draft_for_approval"}
	for name, sc := range mcp.Templates() {
		if slices.Contains(sc.Tools, "draft_whatsapp_reaction") {
			t.Errorf("template %s must never grant draft_whatsapp_reaction", name)
		}
		// TemplateOwnerApprover is kept in Templates() solely so rotate-mcp-token.sh
		// can refuse it and TestFFVL20_RotateScriptTemplatesMatchGo can pin it; it
		// is retired by BUI-28 M3 and loads as default-deny (verified below).
		if name == mcp.TemplateOwnerApprover {
			continue
		}
		for _, tool := range approveForbidden {
			if slices.Contains(sc.Tools, tool) {
				t.Errorf("template %s must never grant %s", name, tool)
			}
		}
	}

	// Verify the retired owner-approver template loads as default-deny.
	now := time.Now().UTC().Truncate(time.Second)
	raw, err := json.Marshal(map[string]any{
		"tokens": []map[string]any{{
			"name":       mcp.TemplateOwnerApprover,
			"hash":       mcp.HashToken("tok-retired-approver"),
			"created_at": now.Format(time.RFC3339),
			"expires_at": now.Add(10 * 24 * time.Hour).Format(time.RFC3339),
			"tools":      mcp.Templates()[mcp.TemplateOwnerApprover].Tools,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.ParseTokenRegistry(string(raw))
	if err != nil {
		t.Fatalf("ParseTokenRegistry(owner-approver): %v", err)
	}
	if len(cs) != 1 || len(cs[0].Tools) != 0 {
		t.Fatalf("retired owner-approver loaded tools %v, want default-deny", cs)
	}
}

func TestBUI28AshTemplate_RotateScriptList(t *testing.T) {
	script := read(t, "scripts/rotate-mcp-token.sh")
	got := scriptList(t, script, "T_ASH_OWNER_DRAFTER_TOOLS")
	for _, forbidden := range []string{"draft_whatsapp_reaction", "approve_draft", "reject_draft", "get_draft_for_approval"} {
		if slices.Contains(got, forbidden) {
			t.Errorf("T_ASH_OWNER_DRAFTER_TOOLS in scripts/rotate-mcp-token.sh must not contain %s", forbidden)
		}
	}
	if !slices.Equal(sorted(got), sorted(mcp.AshOwnerDrafterTools())) {
		t.Errorf("T_ASH_OWNER_DRAFTER_TOOLS = %v, want %v", got, mcp.AshOwnerDrafterTools())
	}
}

func TestBUI28AshTemplate_SixToolEntryLoadsIntact(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	parseOne := func(tools []string) mcp.ClientCredential {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"tokens": []map[string]any{{
				"name":       mcp.AshOwnerClient,
				"hash":       mcp.HashToken("tok-primary-template"),
				"created_at": now.Format(time.RFC3339),
				"expires_at": now.Add(30 * 24 * time.Hour).Format(time.RFC3339),
				"tools":      tools,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		cs, err := mcp.ParseTokenRegistry(string(raw))
		if err != nil {
			t.Fatalf("ParseTokenRegistry: %v", err)
		}
		if len(cs) != 1 {
			t.Fatalf("got %d clients, want 1", len(cs))
		}
		return cs[0]
	}

	// Valid: the 6 primary-bot-drafter tools with 30-day expiry load intact.
	ok := parseOne(mcp.AshOwnerDrafterTools())
	if !slices.Equal(sorted(ok.Tools), sorted(mcp.AshOwnerDrafterTools())) {
		t.Fatalf("primary-bot-drafter 6-tool entry loaded %v, want %v", ok.Tools, mcp.AshOwnerDrafterTools())
	}
}
