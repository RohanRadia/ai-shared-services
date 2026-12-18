package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/example-org/ai-context-layer/internal/tidyup"
)

// Flags default false: only the exact value "true" enables apply.
func TestTidyApplyDefaultsOff(t *testing.T) {
	for _, v := range []string{"", "TRUE", "True", "1", "yes", "on", " true", "true "} {
		if tidyApplyEnabled(func(string) string { return v }) {
			t.Errorf("%q enabled apply", v)
		}
	}
	if !tidyApplyEnabled(func(k string) string { return map[string]string{tidyup.EnvApplyEnabled: "true"}[k] }) {
		t.Error("true did not enable")
	}
}

// With the flag unset the command writes only a "disabled" notice and needs
// no credential, clone or network.
func TestTidyUpDisabledTouchesNothing(t *testing.T) {
	t.Setenv(tidyup.EnvApplyEnabled, "")
	t.Setenv(tidyTokenEnv, "")
	notices := filepath.Join(t.TempDir(), "n.jsonl")
	if err := cmdTidyUp(context.Background(), []string{"run", "--notices", notices}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(notices)
	if err != nil || !strings.Contains(string(b), `"reason":"disabled"`) {
		t.Fatalf("notice %q %v", b, err)
	}
}

func TestReadSecretFileRequires0600(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tok")
	if err := os.WriteFile(p, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readSecretFile(p); err == nil {
		t.Error("0644 token file accepted")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := readSecretFile(p); err != nil || v != "secret" {
		t.Fatalf("%q %v", v, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readSecretFile(link); err == nil {
		t.Error("symlink accepted")
	}
	if _, err := readSecretFile(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing file accepted")
	}
}

// The RW token reaches git only through GIT_CONFIG_* env, scoped to
// github.com, never argv or a URL.
func TestGitAuthEnvScopedAndNotInArgs(t *testing.T) {
	env := gitAuthEnv("tok123")
	if len(env) != 3 || env[1] != "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader" || strings.Contains(strings.Join(env, " "), "tok123") {
		t.Fatalf("env %v", env)
	}
	src, err := os.ReadFile("tidyup.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, bad := range []string{"x-access-token:\"+token+\"@", "push\", \"--force", "push\", \"-f", "\"-c\", \"http.extraheader"} {
		if strings.Contains(s, bad) {
			t.Errorf("tidyup.go contains %q", bad)
		}
	}
}

// L-2 (SA-RPT-20261124-21): every rule is checked on the opened descriptor
// and each refusal says why. Owner mismatch, symlink (even to a good 0600
// file), group/other mode bits, a directory and a FIFO are all refused.
func TestReadSecretFileFstatChecks(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "tok")
	if err := os.WriteFile(good, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := readSecretFileAs(good, os.Getuid()); err != nil || v != "secret" {
		t.Fatalf("good file: %q %v", v, err)
	}
	expect := func(name string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", name, err, want)
		}
	}
	_, err := readSecretFileAs(good, os.Getuid()+1)
	expect("owner mismatch", err, "owned by this user")

	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	_, err = readSecretFileAs(link, os.Getuid())
	expect("symlink", err, "symlink")

	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o602, 0o610, 0o601, 0o644} {
		p := filepath.Join(dir, "m"+mode.String())
		if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		_, err := readSecretFileAs(p, os.Getuid())
		expect("mode "+mode.String(), err, "mode 0600")
	}

	sub := filepath.Join(dir, "d")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = readSecretFileAs(sub, os.Getuid())
	expect("directory", err, "regular file")

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := readSecretFileAs(fifo, os.Getuid())
	expect("fifo", err, "regular file")
	if v != "" {
		t.Errorf("fifo returned %q", v)
	}
}

// L-2: no path-based stat or read after the check (no TOCTOU window).
func TestReadSecretFileSingleDescriptor(t *testing.T) {
	src, err := os.ReadFile("tidyup.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	i := strings.Index(s, "func readSecretFileAs(")
	j := strings.Index(s[i:], "\n}\n")
	body := s[i : i+j]
	for _, bad := range []string{"os.Lstat(", "os.Stat(", "os.ReadFile(", "os.Open("} {
		if strings.Contains(body, bad) {
			t.Errorf("readSecretFileAs uses %s", bad)
		}
	}
	if !strings.Contains(body, "O_NOFOLLOW") || !strings.Contains(body, "f.Stat()") {
		t.Error("readSecretFileAs must open with O_NOFOLLOW and fstat the descriptor")
	}
}
