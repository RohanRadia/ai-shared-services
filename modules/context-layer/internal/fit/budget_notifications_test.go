package fit

import (
	"regexp"
	"strings"
	"testing"
)

// The Budget API rejects disable_default_iam_recipients = true unless the
// same rule names at least one monitoring channel; a Pub/Sub topic alone is
// not enough (400 "invalid argument" on notes_vertex_kill, 24 Nov 20:36).
// Every budget notification rule in the config must satisfy that, and the
// two Pub/Sub kill-switch budgets must publish to their topics.
func TestBudgetNotificationRulesAreAcceptedByTheAPI(t *testing.T) {
	tfs := tfFiles(t)
	header := regexp.MustCompile(`resource "google_billing_budget" "(\w+)"`)
	rule := regexp.MustCompile(`(all_updates_rule|content)\s*\{`)
	seen := map[string]bool{}
	for name, src := range tfs {
		for _, m := range header.FindAllStringSubmatch(src, -1) {
			body := block(t, src, m[0])
			seen[m[1]] = true
			for _, loc := range rule.FindAllStringIndex(body, -1) {
				r := norm(block(t, body[loc[0]:], body[loc[0]:loc[1]-1]))
				if strings.Contains(r, "disable_default_iam_recipients = true") && !strings.Contains(r, "monitoring_notification_channels") {
					t.Errorf("%s budget %s: disable_default_iam_recipients = true with no monitoring channel: %s", name, m[1], r)
				}
			}
		}
	}
	for _, b := range []string{"cap", "notes_vertex_alert", "notes_vertex_kill"} {
		if !seen[b] {
			t.Errorf("budget %s not found; the check is vacuous", b)
		}
	}
	kill := norm(block(t, tfs["notes_vertex_budget.tf"], `resource "google_billing_budget" "notes_vertex_kill"`))
	mustContain(t, "notes_vertex_kill", kill, "pubsub_topic = google_pubsub_topic.notes_vertex_budget[0].id", "disable_default_iam_recipients = false", `units = "10"`)
	capb := norm(block(t, tfs["billing.tf"], `resource "google_billing_budget" "cap"`))
	mustContain(t, "cap", capb, "pubsub_topic = google_pubsub_topic.billing_cap[0].id")
}
