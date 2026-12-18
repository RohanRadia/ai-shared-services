package fit

import (
	"strings"
	"testing"
)

// Step 10: notes enablement is an in-place VM metadata key like
// context-dav-enabled. Terraform owns it (not ignored), it never appears in the
// startup template or the unit (ForceNew would replace the VM), the worker reads
// it at start, and it is on the bridge alert deny-list in the same change.
func TestNotesEnabledIsInPlaceMetadataKeyOnTheDenyList(t *testing.T) {
	tfs := tfFiles(t)
	mustContain(t, "notes_enabled", norm(block(t, tfs["variables.tf"], `variable "notes_enabled"`)), "type = bool", "default = false")
	inst := block(t, tfs["vm.tf"], `resource "google_compute_instance" "bridge"`)
	mustContain(t, "instance metadata", norm(block(t, inst, "metadata = {")), "context-notes-enabled = tostring(var.notes_enabled)")
	for _, l := range ignoreChangesLists(t, block(t, inst, "lifecycle {")) {
		for _, item := range strings.Split(l, ",") {
			item = strings.TrimSpace(item)
			if strings.Contains(item, "context-notes-enabled") || item == "metadata" {
				t.Errorf("context-notes-enabled must not be in ignore_changes (found %q)", item)
			}
		}
	}
	for _, f := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, f, read(t, f), "context-notes-enabled", "notes_enabled", "NOTES_ENABLED")
	}
	mustContain(t, "worker notes gate", read(t, "internal/worker/notesgate.go"),
		`NotesMetadataKey = "context-notes-enabled"`, "computeMetadata/v1/instance/attributes/")
	mustContain(t, "cmd worker", read(t, "cmd/context/worker.go"), "cfg.NotesEnabled = worker.NotesGate{}.Enabled(ctx)", "if cfg.NotesEnabled {")
	mustNotContain(t, "cmd worker", read(t, "cmd/context/worker.go"), "notes.NotesEnabled(")
	if !modifiedKeyDenyList(t, bridgeNoticeClause(t))["context-notes-enabled"] {
		t.Error("bridge_vm_notice_clause deny-list missing context-notes-enabled")
	}
}

// Template deploy.yml leaves all optional VM/notes/IMAP gates at their safe
// Terraform defaults (no hardcoded live feature overrides or vars.* bypasses).
func TestDeployKeepsSafeVMGateDefaults(t *testing.T) {
	wf := read(t, "github-workflows/deploy.yml")
	mustNotContain(t, "deploy.yml", wf,
		`TF_VAR_worker_enabled:`,
		`TF_VAR_dav_enabled:`,
		`TF_VAR_processor_rate_per_minute:`,
		`TF_VAR_notes_enabled:`,
		`TF_VAR_notes_vertex_enabled:`,
		`TF_VAR_manage_notes_vertex_budget:`,
		`TF_VAR_notes_vertex_billing_service:`,
		`TF_VAR_reconcile_enabled:`,
		`TF_VAR_notes_embedder:`,
		`TF_VAR_imap_mailboxes:`,
		"vars.WORKER_ENABLED", "vars.DAV_ENABLED", "vars.PROCESSOR_RATE",
		"vars.NOTES_ENABLED", "vars.NOTES_VERTEX", "vars.MANAGE_NOTES_VERTEX",
		"vars.RECONCILE", "vars.NOTES_EMBEDDER", "vars.IMAP_MAILBOXES")
}
