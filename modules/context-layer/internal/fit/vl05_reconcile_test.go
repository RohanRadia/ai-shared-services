package fit

import (
	"regexp"
	"strings"
	"testing"
)

// VL-05: context-reconcile-enabled is an in-place VM metadata key exactly like
// context-notes-enabled: Terraform owns it (default false, not ignored), it is
// never in the startup template or the unit (ForceNew would replace the VM),
// the worker reads it once at start, and it is on the bridge alert deny-list
// in the same change.
func TestReconcileEnabledIsInPlaceMetadataKeyOnTheDenyList(t *testing.T) {
	tfs := tfFiles(t)
	mustContain(t, "reconcile_enabled", norm(block(t, tfs["variables.tf"], `variable "reconcile_enabled"`)), "type = bool", "default = false")
	inst := block(t, tfs["vm.tf"], `resource "google_compute_instance" "bridge"`)
	mustContain(t, "instance metadata", norm(block(t, inst, "metadata = {")), "context-reconcile-enabled = tostring(var.reconcile_enabled)")
	for _, l := range ignoreChangesLists(t, block(t, inst, "lifecycle {")) {
		for _, item := range strings.Split(l, ",") {
			item = strings.TrimSpace(item)
			if strings.Contains(item, "context-reconcile-enabled") || item == "metadata" {
				t.Errorf("context-reconcile-enabled must not be in ignore_changes (found %q)", item)
			}
		}
	}
	for _, f := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, f, read(t, f), "context-reconcile-enabled", "reconcile_enabled", "RECONCILE_ENABLED")
	}
	mustContain(t, "worker reconcile gate", read(t, "internal/worker/reconcilegate.go"),
		`ReconcileMetadataKey = "context-reconcile-enabled"`, "computeMetadata/v1/instance/attributes/")
	mustContain(t, "cmd reconcile", read(t, "cmd/context/worker_reconcile.go"), "if !(worker.ReconcileGate{}).Enabled(ctx) {")
	// Reconcile is started only from inside notes-sync (so notes must be on).
	mustContain(t, "cmd notes", read(t, "cmd/context/worker_notes.go"), "startReconcile(")
	if !modifiedKeyDenyList(t, bridgeNoticeClause(t))["context-reconcile-enabled"] {
		t.Error("bridge_vm_notice_clause deny-list missing context-reconcile-enabled")
	}
	// Template deploy.yml leaves reconcile_enabled at its safe Terraform default
	// (false) and never wires it from a repo variable.
	wf := read(t, "github-workflows/deploy.yml")
	mustNotContain(t, "deploy.yml", wf, `TF_VAR_reconcile_enabled:`, "vars.RECONCILE")
}

// VL-05 / ADR-0012: the VM has no write path to ai-context. The reconcile
// package talks to GitHub only through the notes client's GET helpers and
// to Vertex only on the europe-west2 regional endpoint.
func TestReconcileVMHasNoWritePath(t *testing.T) {
	client := read(t, "internal/sources/notes/client.go")
	verbs := regexp.MustCompile(`http\.Method(\w+)|NewRequest(?:WithContext)?\([^,]*,\s*"(\w+)"`).FindAllStringSubmatch(client, -1)
	if len(verbs) < 5 {
		t.Fatalf("found only %d HTTP verbs in the notes client; the check is vacuous", len(verbs))
	}
	for _, m := range verbs {
		verb := m[1] + m[2]
		if verb != "Get" && verb != "GET" {
			t.Errorf("notes client uses %s; the VM read path must be GET-only", verb)
		}
	}
	for _, f := range []string{"internal/reconcile/run.go", "internal/reconcile/policy.go", "internal/reconcile/links.go", "cmd/context/worker_reconcile.go"} {
		mustNotContain(t, f, read(t, f), "http.MethodPost", "http.MethodPut", "http.MethodPatch", "http.MethodDelete", "api.github.com", "RW_TOKEN", "git push")
	}
	judge := read(t, "internal/reconcile/judge.go")
	mustContain(t, "judge.go", judge, `JudgeLocation = "europe-west2"`, `JudgeModel    = "gemini-3.5-flash"`)
	mustNotContain(t, "judge.go", judge, "locations/global", "aiplatform.googleapis.com/v1beta", "api.github.com")
	// LLM spend goes only through the ledger: the runner reserves before
	// every judge call.
	run := read(t, "internal/reconcile/run.go")
	mustContain(t, "run.go", run, "r.Ledger.Reserve(", "store.PurposeJudge")
	if strings.Index(run, "r.Ledger.Reserve(") > strings.Index(run, "r.Judge.Judge(") {
		t.Error("judge call precedes the ledger reservation in run.go")
	}
}
