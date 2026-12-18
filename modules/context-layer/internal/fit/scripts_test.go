package fit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// reportCI writes a line the GitHub Actions log will actually show. go test
// without -v swallows the test binary's stdout on success, but a ::notice::
// line written to GITHUB_STEP_SUMMARY (and, when we can, to the runner's
// stdout via the step-summary file) is kept. It is a no-op locally.
func reportCI(line string) {
	fmt.Println(line)
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintln(f, line)
		_ = f.Close()
	}
}

// The scheduler-plan check guards every terraform apply (docs/SETUP.md,
// "Standing apply procedure"). CI runs go test without -v, so both results are
// printed to stdout where the CI log shows them.
func TestSchedulerPlanCheckScript(t *testing.T) {
	r := root(t)
	cmd := exec.Command("bash", filepath.Join(r, "scripts", "check-scheduler-plan_test.sh"))
	cmd.Dir = r
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("check-scheduler-plan_test.sh failed: %v\n%s", err, out.String())
	}
	reportCI("check-scheduler-plan_test.sh: PASS")
}

// Every regular file matching scripts/*.sh must pass shellcheck. A missing
// shellcheck fails when CI=true and skips otherwise.
func TestShellcheckScripts(t *testing.T) {
	r := root(t)
	files, err := filepath.Glob(filepath.Join(r, "scripts", "*.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var scripts []string
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			scripts = append(scripts, f)
		}
	}
	if len(scripts) == 0 {
		t.Fatal("no scripts/*.sh found")
	}
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		if os.Getenv("CI") == "true" {
			t.Fatal("shellcheck is not installed and CI=true; install it before go test")
		}
		t.Skip("shellcheck not installed (CI unset)")
	}
	cmd := exec.Command(sc, scripts...)
	cmd.Dir = r
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shellcheck failed: %v\n%s", err, out)
	}
	reportCI(fmt.Sprintf("shellcheck: checked %d scripts", len(scripts)))
}
