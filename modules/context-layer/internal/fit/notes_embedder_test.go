package fit

import (
	"strings"
	"testing"
)

// Step 11: notes_embedder is an in-place VM metadata key plus the matching
// MCP env. Terraform defaults to hash; Deploy pins vertex. The key is never
// in the startup script or unit (ForceNew would replace the VM) and is on
// the bridge alert deny-list in the same change. Both ends are 768-d, so
// no migration. LedgerEmbedder is the only Vertex path.
func TestNotesEmbedderIsInPlaceMetadataKeyOnTheDenyList(t *testing.T) {
	tfs := tfFiles(t)
	mustContain(t, "notes_embedder", norm(block(t, tfs["variables.tf"], `variable "notes_embedder"`)),
		`type = string`, `default = "hash"`, `contains(["hash", "vertex"], var.notes_embedder)`)
	inst := block(t, tfs["vm.tf"], `resource "google_compute_instance" "bridge"`)
	mustContain(t, "instance metadata", norm(block(t, inst, "metadata = {")),
		"context-notes-embedder = var.notes_embedder")
	for _, l := range ignoreChangesLists(t, block(t, inst, "lifecycle {")) {
		for _, item := range strings.Split(l, ",") {
			item = strings.TrimSpace(item)
			if strings.Contains(item, "context-notes-embedder") || item == "metadata" {
				t.Errorf("context-notes-embedder must not be in ignore_changes (found %q)", item)
			}
		}
	}
	for _, f := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, f, read(t, f), "context-notes-embedder", "notes_embedder", "NOTES_EMBEDDER")
	}
	mustContain(t, "worker embedder gate", read(t, "internal/worker/notesembedder.go"),
		`NotesEmbedderMetadataKey = "context-notes-embedder"`,
		"computeMetadata/v1/instance/attributes/")
	mustContain(t, "cmd worker_notes", read(t, "cmd/context/worker_notes.go"),
		"NotesEmbedderGate{}", "notes.NewEmbedder(getenv")
	if !modifiedKeyDenyList(t, bridgeNoticeClause(t))["context-notes-embedder"] {
		t.Error("bridge_vm_notice_clause deny-list missing context-notes-embedder")
	}

	mcp := tfs["run.tf"]
	mustContain(t, "mcp NOTES_EMBEDDER", mcp,
		`name  = "NOTES_EMBEDDER"`, `value = var.notes_embedder`,
		`name  = "NOTES_VERTEX_PROJECT"`, `value = var.project_id`,
		`name  = "NOTES_VERTEX_LOCATION"`, `value = var.region`)

	// 768-d: the column, the Vertex request, and the hash embedder agree, so
	// no schema migration is required when switching models.
	mustContain(t, "pgvector dim", read(t, "migrations/015_notes_schema.sql"), "embedding    vector(768)")
	mustContain(t, "embed dim", read(t, "internal/embed/embed.go"), "const Dimensions = 768")
	mustContain(t, "vertex dim", read(t, "internal/embed/remote.go"), `"outputDimensionality": Dimensions`)
}

func TestDeployDoesNotHardcodeNotesEmbedder(t *testing.T) {
	wf := read(t, "github-workflows/deploy.yml")
	mustNotContain(t, "deploy.yml", wf, `TF_VAR_notes_embedder:`, "vars.NOTES_EMBEDDER")
}
