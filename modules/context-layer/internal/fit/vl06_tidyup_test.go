package fit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// VL-06 / MC1: the tidy-up writer is box-only. Nothing the VM or MCP runs
// imports it, it has no delete or force path, and git credentials go
// through the environment only.
func TestTidyUpWriterIsBoxOnlyAndArchiveOnly(t *testing.T) {
	base := root(t)
	err := filepath.Walk(filepath.Join(base, "internal"), func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		if strings.Contains(p, string(filepath.Separator)+"tidyup"+string(filepath.Separator)) {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "internal/tidyup\"") {
			t.Errorf("%s imports internal/tidyup (VM/MCP code must not)", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"cmd/context/worker.go", "cmd/context/worker_notes.go", "cmd/context/worker_reconcile.go"} {
		mustNotContain(t, f, read(t, f), "tidyup", "GITHUB_AI_CONTEXT_RW_TOKEN")
	}
	for _, f := range []string{"internal/tidyup/git.go", "internal/tidyup/apply.go", "internal/tidyup/edit.go", "cmd/context/tidyup.go"} {
		mustNotContain(t, f, read(t, f), "--force", "\"-f\"", "\"rm\"", "os.Remove(", "RemoveAll(filepath.Join(g.Dir", "reset\", \"--hard", "filter-branch", "push\", \"--delete")
	}
	mustContain(t, "apply.go", read(t, "internal/tidyup/apply.go"), `Actor = "grokbot:tidy-up"`, "PerRunCap = 20", "WeeklyCap = 20", "RunWindow = 24 * time.Hour")
	mustContain(t, "cmd tidyup", read(t, "cmd/context/tidyup.go"), `getenv(tidyup.EnvApplyEnabled) == "true"`, "GIT_CONFIG_VALUE_0=")
}
