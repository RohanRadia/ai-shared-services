package mcp

import (
	"testing"
)

// BUI-28 r13 follow-up (Security Reviewer SA-RPT-129 F-1): draft_whatsapp_message refuses
// any chat_jid whose user part (before the first "@") contains "." or ":" (such
// as agent-suffixed "<digits>.0@s.whatsapp.net" or device-suffixed
// "<digits>:5@s.whatsapp.net" JIDs) with invalid_argument, while normal phone,
// LID and group JIDs (and phone_e164) still draft. Fake +15550100xxx handles
// only; nothing sends.
func TestBUI28R13_ChatJIDUserPartRefusesDotAndColon(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.enableWA()
	e.openGate()

	for _, bad := range []string{
		"15550100123.0@s.whatsapp.net",
		"15550100123:5@s.whatsapp.net",
		"198765432100123.0@lid",
		"198765432100123:5@lid",
		"120363000000000001.0@g.us",
		"120363000000000001:5@g.us",
		"@s.whatsapp.net",
	} {
		r := e.waDraftCall(bad)
		if !r.IsError || r.str("error") != "invalid_argument" {
			t.Errorf("chat_jid %q: got %s, want invalid_argument", bad, r.Raw)
		}
	}

	for _, good := range []string{
		"15550100123@s.whatsapp.net",
		"198765432100123@lid",
		"120363000000000001@g.us",
	} {
		r := e.waDraftCall(good)
		if r.IsError || r.str("state") != "draft" {
			t.Errorf("normal chat_jid %q: got %s, want draft", good, r.Raw)
		}
	}

	r := e.call(e.urlA, "wa-drafter", "draft_whatsapp_message", map[string]any{
		"text": "Fake message body.", "idempotency_key": key(),
		"recipient": map[string]any{"phone_e164": "+15550100124"},
	})
	if r.IsError || r.str("state") != "draft" {
		t.Errorf("phone_e164 draft: got %s, want draft", r.Raw)
	}
}
