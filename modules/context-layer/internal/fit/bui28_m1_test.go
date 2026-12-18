package fit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// BUI28-M1 (SA-RPT-117 section 4): rotate-mcp-token.sh add never prints the
// token; it writes it to --token-file (required, exclusive, mode 0600).

func TestBUI28M1_ScriptNeverPrintsTheToken(t *testing.T) {
	script := read(t, "scripts/rotate-mcp-token.sh")
	// The plaintext is never held in a shell variable, so nothing can echo it.
	if regexp.MustCompile(`(?m)^\s*token=`).MatchString(script) {
		t.Error("script holds the token in a shell variable")
	}
	bad := regexp.MustCompile(`(echo|printf)[^\n]*\$\{?token\}?([^_a-z]|$)`)
	if bad.MatchString(script) {
		t.Errorf("script prints the token variable: %q", bad.FindString(script))
	}
	if !strings.Contains(script, "--token-file") || !strings.Contains(script, "O_EXCL") {
		t.Error("script lacks --token-file or exclusive create")
	}
}

const m1Registry = `{"tokens":[{"name":"primary","hash":"` +
	"0000000000000000000000000000000000000000000000000000000000000000" + `","tools":["search"]}]}`

// runRotate runs the add path against a fake gcloud. It returns stdout,
// stderr, the exit error, and the registry document passed to "versions add"
// (nil if none) plus whether the token file existed when add was called.
func runRotate(t *testing.T, failAdd bool, tokenFile string, extra ...string) (out, errOut string, runErr error, added []byte, fileAtAdd bool) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := `#!/usr/bin/env bash
case "$*" in
  *"versions access"*) printf '%s' "$FAKE_REGISTRY" ;;
  *"versions add"*)
    while [[ $# -gt 0 ]]; do if [[ "$1" == "--data-file" ]]; then cp "$2" "$FAKE_DIR/added.json"; fi; shift; done
    if [[ -n "$TOKEN_FILE_PROBE" && -e "$TOKEN_FILE_PROBE" ]]; then : > "$FAKE_DIR/file-at-add"; fi
    [[ -n "$FAKE_FAIL_ADD" ]] && exit 1
    exit 0 ;;
  *) exit 3 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gcloud"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{filepath.Join(root(t), "scripts/rotate-mcp-token.sh"), "add", "tester", "--template", "grokbot-box"}
	args = append(args, extra...)
	cmd := exec.Command("bash", args...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GCP_PROJECT_ID=p", "FAKE_DIR="+dir,
		"FAKE_REGISTRY="+m1Registry, "TOKEN_FILE_PROBE="+tokenFile)
	if failAdd {
		cmd.Env = append(cmd.Env, "FAKE_FAIL_ADD=1")
	}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	runErr = cmd.Run()
	added, _ = os.ReadFile(filepath.Join(dir, "added.json"))
	_, statErr := os.Stat(filepath.Join(dir, "file-at-add"))
	return so.String(), se.String(), runErr, added, statErr == nil
}

func TestBUI28M1_AddWithoutTokenFileRegistersNothing(t *testing.T) {
	_, errOut, err, added, _ := runRotate(t, false, "")
	if err == nil {
		t.Fatal("add without --token-file succeeded")
	}
	if len(added) != 0 {
		t.Error("registered a token without --token-file")
	}
	if !strings.Contains(errOut, "--token-file") {
		t.Errorf("unclear error: %q", errOut)
	}
}

func TestBUI28M1_AddWritesTokenFileOnly(t *testing.T) {
	tf := filepath.Join(t.TempDir(), "tok")
	out, errOut, err, added, atAdd := runRotate(t, false, tf, "--token-file", tf)
	if err != nil {
		t.Fatalf("add failed: %v\n%s", err, errOut)
	}
	if !atAdd {
		t.Error("token file did not exist before gcloud versions add")
	}
	st, err := os.Stat(tf)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode().Perm())
	}
	tok, _ := os.ReadFile(tf)
	if len(tok) != 43 {
		t.Errorf("token length %d, want 43 (no trailing newline)", len(tok))
	}
	sum := sha256.Sum256(tok)
	h := hex.EncodeToString(sum[:])
	var doc struct {
		Tokens []struct {
			Name, Hash string
		}
	}
	if err := json.Unmarshal(added, &doc); err != nil {
		t.Fatalf("registered doc: %v", err)
	}
	found := false
	for _, e := range doc.Tokens {
		if e.Name == "tester" {
			found = true
			if e.Hash != h {
				t.Error("registered hash does not match the file's sha256")
			}
		}
	}
	if !found {
		t.Error("tester not registered")
	}
	for _, s := range []string{out, errOut} {
		if strings.Contains(s, string(tok)) {
			t.Error("token appeared in output")
		}
	}
	if !strings.Contains(out, "Token written to "+tf+" (sha256 prefix "+h[:8]+").") ||
		!strings.Contains(out, "Added tester, expires ") {
		t.Errorf("unexpected stdout: %q", out)
	}
}

func TestBUI28M1_ExistingTokenFileIsRefused(t *testing.T) {
	tf := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tf, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err, added, _ := runRotate(t, false, tf, "--token-file", tf)
	if err == nil || len(added) != 0 {
		t.Fatal("existing token file was not refused")
	}
	if b, _ := os.ReadFile(tf); string(b) != "keep" {
		t.Error("existing file was modified or removed")
	}
}

func TestBUI28M1_FailedAddLeavesNoTokenFile(t *testing.T) {
	tf := filepath.Join(t.TempDir(), "tok")
	_, _, err, _, _ := runRotate(t, true, tf, "--token-file", tf)
	if err == nil {
		t.Fatal("add succeeded though gcloud failed")
	}
	if _, statErr := os.Stat(tf); !os.IsNotExist(statErr) {
		t.Error("token file left behind after a failed add")
	}
}

// addTokenFile appends --token-file for an "add" call that has none, so older
// tests keep exercising the add path. The file is <dir>/tok-<name>.
func addTokenFile(dir string, args []string) []string {
	if len(args) < 2 || args[0] != "add" {
		return args
	}
	for _, a := range args {
		if a == "--token-file" {
			return args
		}
	}
	return append(append([]string{}, args...), "--token-file", filepath.Join(dir, "tok-"+args[1]))
}
