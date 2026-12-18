// Package tidyup is the box-side tidy-up writer (VL-06, ADR-0012): actor
// grokbot:tidy-up applies accepted ARCHIVE proposals to ai-context main as
// one commit per run. It is the only write path for tidy-up. It never
// deletes, never force-pushes, and never takes a path or id from model
// output: both notes are re-resolved at HEAD by note_id and re-checked from
// the file.
package tidyup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Git runs git in one working clone. Env carries any credential (for
// example GIT_CONFIG_COUNT / http.extraheader) so it is never on the
// command line, in a remote URL or in git config on disk.
type Git struct {
	Dir string
	Env []string
}

// Commit is one commit from git log.
type Commit struct {
	SHA     string
	Time    time.Time
	Message string
}

func (g *Git) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.Dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), g.Env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		// stderr is git's own message; credentials never appear in it
		// because they are passed through the environment.
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, firstLine(errb.String()))
	}
	return out.Bytes(), nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// Head returns the HEAD commit SHA.
func (g *Git) Head(ctx context.Context) (string, error) {
	out, err := g.run(ctx, nil, "rev-parse", "HEAD")
	return strings.TrimSpace(string(out)), err
}

// Files lists tracked files at HEAD.
func (g *Git) Files(ctx context.Context) ([]string, error) {
	out, err := g.run(ctx, nil, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range bytes.Split(out, []byte{0}) {
		if len(f) > 0 {
			files = append(files, string(f))
		}
	}
	return files, nil
}

// ReadFile reads a tracked file from the working tree. The path must stay
// inside the clone.
func (g *Git) ReadFile(p string) ([]byte, error) {
	full, err := g.safe(p)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(full)
}

// WriteFile replaces a tracked file in the working tree.
func (g *Git) WriteFile(p string, data []byte) error {
	full, err := g.safe(p)
	if err != nil {
		return err
	}
	st, err := os.Lstat(full)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return errors.New("tidyup: not a regular file")
	}
	return os.WriteFile(full, data, st.Mode().Perm())
}

func (g *Git) safe(p string) (string, error) {
	if p == "" || filepath.IsAbs(p) || strings.Contains(p, "\\") {
		return "", errors.New("tidyup: unsafe path")
	}
	clean := filepath.Clean(p)
	if clean != p || strings.HasPrefix(clean, "..") || strings.HasPrefix(clean, ".git/") || clean == ".git" {
		return "", errors.New("tidyup: unsafe path")
	}
	return filepath.Join(g.Dir, clean), nil
}

const logFormat = "--format=%H%x1f%cI%x1f%B"

func parseLog(out []byte) ([]Commit, error) {
	var cs []Commit
	for _, rec := range bytes.Split(out, []byte{0}) {
		rec = bytes.TrimLeft(rec, "\n")
		if len(rec) == 0 {
			continue
		}
		parts := strings.SplitN(string(rec), "\x1f", 3)
		if len(parts) != 3 {
			return nil, errors.New("tidyup: unreadable git log")
		}
		t, err := time.Parse(time.RFC3339, parts[1])
		if err != nil {
			return nil, fmt.Errorf("tidyup: commit time: %w", err)
		}
		cs = append(cs, Commit{SHA: parts[0], Time: t, Message: parts[2]})
	}
	return cs, nil
}

// PathLog lists every commit at HEAD that touches p (full history, follows
// no renames: a renamed note's earlier history is not trusted, so the
// rename commit itself must carry an agent trailer).
func (g *Git) PathLog(ctx context.Context, p string) ([]Commit, error) {
	if _, err := g.safe(p); err != nil {
		return nil, err
	}
	out, err := g.run(ctx, nil, "log", "-z", logFormat, "HEAD", "--", p)
	if err != nil {
		return nil, err
	}
	return parseLog(out)
}

// Since lists commits on HEAD's first-parent and merged history committed
// after t.
func (g *Git) Since(ctx context.Context, t time.Time) ([]Commit, error) {
	out, err := g.run(ctx, nil, "log", "-z", logFormat, "--since="+t.UTC().Format(time.RFC3339), "HEAD")
	if err != nil {
		return nil, err
	}
	cs, err := parseLog(out)
	if err != nil {
		return nil, err
	}
	// --since stops at the first older commit on a skewed history; keep
	// the filter exact in Go as well.
	var keep []Commit
	for _, c := range cs {
		if c.Time.After(t) {
			keep = append(keep, c)
		}
	}
	return keep, nil
}

// CommitFiles stages exactly these paths and commits them.
func (g *Git) CommitFiles(ctx context.Context, msg string, paths []string, name, email string) (string, error) {
	args := append([]string{"add", "--"}, paths...)
	if _, err := g.run(ctx, nil, args...); err != nil {
		return "", err
	}
	// Nothing else may be staged.
	out, err := g.run(ctx, nil, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return "", err
	}
	staged := map[string]bool{}
	for _, f := range bytes.Split(out, []byte{0}) {
		if len(f) > 0 {
			staged[string(f)] = true
		}
	}
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	for f := range staged {
		if !want[f] {
			return "", fmt.Errorf("tidyup: unexpected staged file")
		}
	}
	if _, err := g.run(ctx, []byte(msg), "-c", "user.name="+name, "-c", "user.email="+email,
		"-c", "commit.gpgsign=false", "commit", "--quiet", "-F", "-"); err != nil {
		return "", err
	}
	return g.Head(ctx)
}

// Push pushes HEAD to the remote branch without force. A non-fast-forward
// rejection is an error; there is no retry.
func (g *Git) Push(ctx context.Context, remote, branch string) error {
	_, err := g.run(ctx, nil, "push", "--quiet", "--porcelain", remote, "HEAD:refs/heads/"+branch)
	return err
}
