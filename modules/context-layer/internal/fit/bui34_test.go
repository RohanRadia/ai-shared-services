package fit

import (
	"regexp"
	"strings"
	"testing"
)

// BUI-34 (Security Reviewer 34-r0): static fitness checks for migration 068,
// strict WhatsApp target shape (no resolved_from), and updated docs.

func TestBUI34_Migration068ShapeAndDocs(t *testing.T) {
	sql := read(t, "migrations/068_bui34_wa_dedupe_words.sql")
	code := regexp.MustCompile(`(?m)^\s*--.*$`).ReplaceAllString(sql, "")

	mustContain(t, "068", norm(code),
		"SET LOCAL ROLE context_outbox_owner;",
		"INSERT INTO outbox.limits (name, value) VALUES ('wa_duplicate_window_minutes', 10)",
		"INSERT INTO outbox.result_codes (code, kind) VALUES ('broadcast_body', 'failed')",
		"DROP INDEX outbox.approvals_owner_words_once;",
		"CREATE INDEX approvals_owner_words_pos ON outbox.approvals",
		"CREATE FUNCTION outbox._owner_words_reuse_ok(",
		"CREATE FUNCTION outbox.approvals_owner_words_pos_guard() RETURNS trigger",
		"CREATE TRIGGER approvals_owner_words_pos_guard BEFORE INSERT ON outbox.approvals",
		"CREATE OR REPLACE FUNCTION outbox.outbox_wa_refuse_duplicate(p_id uuid)",
		"CREATE OR REPLACE FUNCTION outbox.outbox_approve_owner_words(",
		"CREATE FUNCTION outbox.outbox_approve_owner_words_batch(",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_wa_refuse_duplicate(uuid) TO context_dispatcher;",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text) TO context_mcp;",
		"GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words_batch(uuid[], text[], text, jsonb, text) TO context_mcp;",
		"approve_token_still_executable",
		"RESET ROLE;",
	)
	if regexp.MustCompile(`(?i)GRANT\s+(ALL|SELECT|INSERT|UPDATE|DELETE|TRUNCATE|REFERENCES|TRIGGER)[^;]*\bON\s+(TABLE|ALL TABLES|outbox\.|send_audit\.)`).MatchString(code) {
		t.Error("068 grants a table privilege")
	}
	if regexp.MustCompile(`(?i)GRANT[^;]*\bTO\s+PUBLIC`).MatchString(code) {
		t.Error("068 grants to PUBLIC")
	}
	if regexp.MustCompile(`(?i)\bCREATE\s+(ROLE|USER)`).MatchString(code) {
		t.Error("068 creates a role")
	}
	// Pure ASCII.
	for i, r := range sql {
		if r > 0x7f {
			t.Errorf("068 contains non-ASCII rune U+%04X at byte %d", r, i)
			break
		}
	}

	// MF1: no resolved_from key written into stored WhatsApp targets.
	for _, rel := range []string{"internal/mcp/draft.go", "internal/mcp/wa_resolve.go", "internal/mcp/ownerwords_recipients.go"} {
		if strings.Contains(read(t, rel), "resolved_from") {
			t.Errorf("%s mentions resolved_from: stored WhatsApp target must stay strictly compatible with approval/canon.go", rel)
		}
	}

	// MF9: docs updated with BUI-34 decisions, forward-only 068 note, and approved-plan route.
	mustContain(t, "AGENTS.md", read(t, "AGENTS.md"), "BUI-34", "broadcast_body", "wa_duplicate_window_minutes", "internal/mcp/wa_resolve.go")
	mustContain(t, "docs/DECISIONS.md", read(t, "docs/DECISIONS.md"), "BUI-34", "34-r0", "068_bui34_wa_dedupe_words.sql", "forward-only", "approved-plan route")
	mustContain(t, "docs/RUNBOOK.md", read(t, "docs/RUNBOOK.md"), "BUI-34", "broadcast_body", "drafts[]", "approved-plan route", "forward-only")
}
