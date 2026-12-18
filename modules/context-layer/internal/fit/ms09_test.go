package fit

import (
	"strings"
	"testing"
)

// MS-09 doc checks. They pin statements the runbook, privacy note and
// requirements must keep making; they test no behaviour.
func TestMS09DocsStateTheDecisions(t *testing.T) {
	rb := read(t, "docs/RUNBOOK.md")
	mustContain(t, "RUNBOOK", rb,
		"context-bridge-egress-apple-smtp", "Residual R-VM", "can send mail without going through the outbox",
		"accepted by the owner", "Annual", "30-day reminder", "Only the bridge service account",
		"Apple ID password change", "unexplained send on port 587", "must not be \"fixed\" by re-pairing",
		"Re-enabling is yours alone", "outbox_resolve_unknown", "0.0176", "Standard", "R61-F2", "SA-RPT-43 C-1")
	mustNotContain(t, "RUNBOOK", rb, "enabling them is MS-05 work")
	mustNotContain(t, "RUNBOOK", strings.ToLower(rb), "dispatcher service account is")
	pv := read(t, "docs/PRIVACY.md")
	mustContain(t, "PRIVACY", pv, "3 years", "No signed-URL grant", "Vertex generative-use settings", "reserved for the addendum",
		"Counsel should be told", "Sent-folder", "not built", "immediately")
	rq := read(t, "docs/REQUIREMENTS.md")
	mustContain(t, "REQUIREMENTS", rq, "No bot ever does", "self-chat", "ctx-approve", "grokbot-approver")
	for _, f := range []string{"docs/adr/ADR-0013-email-carddav-class-a.md", "docs/adr/ADR-0014-whatsapp-media-private-bucket.md"} {
		b := read(t, f)
		mustContain(t, f, b, "Status: proposed")
		mustNotContain(t, f, strings.ToLower(b), "status: accepted")
	}
}
