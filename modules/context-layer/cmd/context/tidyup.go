package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/example-org/ai-context-layer/internal/reconcile"
	"github.com/example-org/ai-context-layer/internal/tidyup"
)

// `context tidy-up [run|digest]` is the box-side tidy-up writer (VL-06,
// actor grokbot:tidy-up). It is off unless RECONCILE_APPLY_ENABLED=true.
// Credentials: the box env GITHUB_AI_CONTEXT_RW_TOKEN, passed to git only
// through GIT_CONFIG_* environment variables (never argv, a URL or git
// config on disk); the box-reconcile MCP token from a 0600 file; a gcloud
// access token for the read-only backup-bucket check.
const (
	tidyRepoOwner   = "example-org"
	tidyRepoName    = "ai-context"
	tidyRepoURL     = "https://github.com/example-org/ai-context"
	tidyTokenEnv    = "GITHUB_AI_CONTEXT_RW_TOKEN"
	tidyMCPURLEnv   = "CONTEXT_MCP_URL"
	tidyMCPTokenEnv = "TIDY_UP_MCP_TOKEN_FILE"
)

func tidyDefaultPaths() (tokenFile, noticesFile, lockFile string) {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "ai-context", "box-reconcile.token"),
		filepath.Join(home, ".local", "state", "ai-context", "tidy-up-notices.jsonl"),
		filepath.Join(home, ".local", "state", "ai-context", "tidy-up.lock")
}

// tidyApplyEnabled is true only for the exact value "true" (default off).
func tidyApplyEnabled(getenv func(string) string) bool {
	return getenv(tidyup.EnvApplyEnabled) == "true"
}

// readSecretFile reads a token file that must be a regular file, owned by
// this user, with no group or other permissions. The file is opened once with
// O_NOFOLLOW and every check is made on that descriptor (fstat), then the
// token is read from the same descriptor, so nothing can be swapped in
// between check and read (Security Reviewer SA-RPT-20261124-21 L-2).
func readSecretFile(p string) (string, error) {
	return readSecretFileAs(p, os.Getuid())
}

func readSecretFileAs(p string, uid int) (string, error) {
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", fmt.Errorf("token file must not be a symlink")
		}
		return "", fmt.Errorf("token file unavailable")
	}
	f := os.NewFile(uintptr(fd), p)
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("token file unavailable")
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("token file must be a regular file")
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("token file must have mode 0600")
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != uid {
		return "", fmt.Errorf("token file must be owned by this user")
	}
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return "", fmt.Errorf("token file unreadable")
	}
	return strings.TrimSpace(string(b)), nil
}

// gitAuthEnv carries the RW token as an http.extraheader through the
// environment for this process's git children only.
func gitAuthEnv(token string) []string {
	h := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader", "GIT_CONFIG_VALUE_0=" + h}
}

func gcloudToken(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "gcloud", "auth", "print-access-token", "--quiet")
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("gcloud token unavailable")
	}
	return strings.TrimSpace(string(out)), nil
}

func cmdTidyUp(ctx context.Context, args []string) error {
	sub := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("tidy-up", flag.ContinueOnError)
	tokenDefault, noticesDefault, lockDefault := tidyDefaultPaths()
	notices := fs.String("notices", noticesDefault, "observe notices file (JSONL)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	n := &tidyup.Notices{Path: *notices, Stderr: os.Stderr}
	if sub == "run" && !tidyApplyEnabled(os.Getenv) {
		// Default off: record the notice, touch nothing (no clone, no
		// network, no credential read).
		res, _ := (&tidyup.Applier{Notices: n}).Run(ctx)
		fmt.Printf("tidy-up refused: %s\n", res.Refused)
		return nil
	}
	token := os.Getenv(tidyTokenEnv)
	if token == "" {
		return fmt.Errorf("tidy-up: %s is not set", tidyTokenEnv)
	}
	work, err := os.MkdirTemp("", "tidy-up-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	g := &tidyup.Git{Dir: work, Env: gitAuthEnv(token)}
	clone := exec.CommandContext(ctx, "git", "clone", "--quiet", "--no-tags", "--single-branch", "--branch", "main", tidyRepoURL+".git", work)
	clone.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), g.Env...)
	if out, err := clone.CombinedOutput(); err != nil {
		return fmt.Errorf("tidy-up: clone failed: %s", strings.TrimSpace(firstLineOf(string(out))))
	}
	switch sub {
	case "digest":
		return tidyup.Digest(ctx, os.Stdout, g, *notices, tidyRepoURL, time.Now())
	case "run":
	default:
		return fmt.Errorf("tidy-up: unknown subcommand %q (run, digest)", sub)
	}
	a := &tidyup.Applier{Git: g, Remote: "origin", Branch: "main", RepoURL: tidyRepoURL,
		Enabled: true, Notices: n, Account: tidyRepoOwner}
	// One run at a time on this box.
	if err := os.MkdirAll(filepath.Dir(lockDefault), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(lockDefault, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("tidy-up: another run holds the lock")
	}
	cfg, err := reconcile.ConfigFromEnv(nil)
	if err != nil {
		return err
	}
	a.Config = cfg
	a.Preflight = &tidyup.Checks{Owner: tidyRepoOwner, Repo: tidyRepoName,
		GitHubToken: func() string { return token }, GCSToken: gcloudToken}
	tokFile := os.Getenv(tidyMCPTokenEnv)
	if tokFile == "" {
		tokFile = tokenDefault
	}
	mcpTok, err := readSecretFile(tokFile)
	if err != nil {
		return fmt.Errorf("tidy-up: %w", err)
	}
	props, err := tidyup.DialMCP(ctx, os.Getenv(tidyMCPURLEnv), mcpTok)
	if err != nil {
		return err
	}
	defer props.Close()
	a.Proposals = props
	res, err := a.Run(ctx)
	if err != nil {
		return err
	}
	if res.Refused != "" {
		fmt.Printf("tidy-up refused: %s (run %s)\n", res.Refused, res.RunID)
		return nil
	}
	fmt.Printf("tidy-up run %s: archived %d", res.RunID, res.Archived)
	if res.Commit != "" {
		fmt.Printf(" in %s/commit/%s", tidyRepoURL, res.Commit)
	}
	fmt.Println()
	for _, o := range res.Outcomes {
		fmt.Printf("  %s %s %s\n", o.ProposalID, o.Status, o.Reason)
	}
	return nil
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
