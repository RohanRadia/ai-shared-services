package fit

import (
	"strings"
	"testing"
)

// SA-RPT-35 C-1 / SA-RPT-36 (c): the worker is pinned to INBOX so a start does
// not run the historical Sent Messages backfill. The pin is the in-place VM
// metadata key context-imap-mailboxes, never the unit (ForceNew).
func TestWorkerUnitPinsIMAPMailboxesInbox(t *testing.T) {
	u := parseUnit(t, workerUnit)
	for _, e := range u["Service"]["Environment"] {
		if k, _, _ := strings.Cut(e, "="); k == "IMAP_MAILBOXES" {
			t.Errorf("the unit must not set IMAP_MAILBOXES (%q): it lives on metadata", e)
		}
	}
	if _, ok := u["Service"]["EnvironmentFile"]; ok {
		t.Error("EnvironmentFile= is forbidden in the worker unit")
	}
	for _, f := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, f, read(t, f), "context-imap-mailboxes", "imap_mailboxes", "IMAP_MAILBOXES")
	}

	tfs := tfFiles(t)
	v := norm(block(t, tfs["variables.tf"], `variable "imap_mailboxes"`))
	mustContain(t, "imap_mailboxes", v, "type = string", `default = "INBOX"`, `contains(["INBOX", "INBOX,Sent"], var.imap_mailboxes)`)
	inst := block(t, tfs["vm.tf"], `resource "google_compute_instance" "bridge"`)
	mustContain(t, "instance metadata", norm(block(t, inst, "metadata = {")), "context-imap-mailboxes = var.imap_mailboxes")
	for _, l := range ignoreChangesLists(t, block(t, inst, "lifecycle {")) {
		for _, item := range strings.Split(l, ",") {
			item = strings.TrimSpace(item)
			if strings.Contains(item, "context-imap-mailboxes") || item == "metadata" {
				t.Errorf("context-imap-mailboxes must not be in ignore_changes (found %q)", item)
			}
		}
	}
	if !modifiedKeyDenyList(t, bridgeNoticeClause(t))["context-imap-mailboxes"] {
		t.Error("bridge_vm_notice_clause deny-list missing context-imap-mailboxes")
	}
	mustContain(t, "worker imap gate", read(t, "internal/worker/imapmailboxes.go"),
		`IMAPMailboxesMetadataKey = "context-imap-mailboxes"`, "computeMetadata/v1/instance/attributes/",
		`IMAPMailboxesFallback = "INBOX"`, `IMAPMailboxesInboxSent = "INBOX,Sent"`)
	mustContain(t, "cmd worker", read(t, "cmd/context/worker.go"), "cfg.IMAPMailboxes = worker.IMAPMailboxesGate{}.Mailboxes(ctx)")

	// The startup script embeds the unit through the unit_worker template
	// variable, which vm.tf fills with this exact file.
	mustContain(t, "startup script", read(t, "infra/vm/startup.sh.tftpl"), "<< 'EOF_UNIT_WORKER'\n${unit_worker}\nEOF_UNIT_WORKER")
	mustContain(t, "vm.tf", read(t, "infra/terraform/vm.tf"),
		`unit_worker         = file("${path.module}/../vm/context-worker.service")`)
}

// Fresh-install seed: the TF-managed icloud-app-password v1 placeholder is
// seeded enabled = true so latest-version lookups succeed on a brand-new
// project, and ignore_changes = [secret_data, enabled] ensures later rotations
// and disabling of v1 are never reverted by Terraform apply.
func TestICloudAppPasswordVersionSeedsEnabledAndIgnoresChanges(t *testing.T) {
	blk := block(t, tfFiles(t)["secrets.tf"], `resource "google_secret_manager_secret_version" "icloud_app_password"`)
	mustContain(t, "icloud_app_password version", norm(blk), "enabled = true", "ignore_changes = [secret_data, enabled]")
}

// Template deploy.yml leaves imap_mailboxes at its safe Terraform default ("INBOX").
func TestDeployDoesNotHardcodeIMAPMailboxes(t *testing.T) {
	wf := read(t, "github-workflows/deploy.yml")
	mustNotContain(t, "deploy.yml", wf, "TF_VAR_imap_mailboxes:", "vars.IMAP_MAILBOXES")
}
