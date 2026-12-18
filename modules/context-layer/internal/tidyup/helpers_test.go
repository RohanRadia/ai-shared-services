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
	"sync"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/reconcile"
)

const agentTrailers = "\n\nAgent: grokbot:primary\nAccount: example-org\n"

// repo is a bare "GitHub" remote plus a seeding clone.
type repo struct {
	t      *testing.T
	bare   string
	seed   string
	blobs  map[string]string // path -> blob sha at last write
	clones []string
}

func gitT(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	root := t.TempDir()
	r := &repo{t: t, bare: filepath.Join(root, "remote.git"), seed: filepath.Join(root, "seed"), blobs: map[string]string{}}
	gitT(t, root, nil, "init", "-q", "--bare", "-b", "main", r.bare)
	gitT(t, root, nil, "clone", "-q", r.bare, r.seed)
	gitT(t, r.seed, nil, "checkout", "-q", "-b", "main")
	r.write("75-tasks/T-2026-11-24-backup-bucket.md", "---\nid: T-2026-11-24-backup-bucket\ntype: task\nstatus: done\nsensitivity: normal\n---\n- [x] One restore test to an identical repo is recorded (evidence)\n")
	r.commit(time.Now().Add(-100*24*time.Hour), "seed"+agentTrailers)
	return r
}

func (r *repo) write(p, content string) {
	full := filepath.Join(r.seed, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.blobs[p] = reconcile.GitBlobSHA([]byte(content))
}

// commit commits everything at a given time and pushes to the bare remote.
func (r *repo) commit(at time.Time, msg string) string {
	env := []string{"GIT_AUTHOR_DATE=" + at.Format(time.RFC3339), "GIT_COMMITTER_DATE=" + at.Format(time.RFC3339),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"}
	gitT(r.t, r.seed, env, "add", "-A")
	gitT(r.t, r.seed, env, "commit", "-q", "--allow-empty", "-m", msg)
	gitT(r.t, r.seed, nil, "push", "-q", "origin", "main")
	return gitT(r.t, r.seed, nil, "rev-parse", "HEAD")
}

// note writes a note with the given front-matter lines and body.
func (r *repo) note(p, id string, fm []string, body string) {
	r.write(p, "---\nid: "+id+"\n"+strings.Join(fm, "\n")+"\n---\n"+body)
}

// eligible is the front matter of an ordinary archivable note.
func eligible(extra ...string) []string {
	return append([]string{"type: knowledge", "status: active", "sensitivity: normal", "updated: " + time.Now().Add(-90*24*time.Hour).Format("2006-01-02")}, extra...)
}

func (r *repo) clone() *Git {
	dir := filepath.Join(r.t.TempDir(), "work")
	gitT(r.t, filepath.Dir(dir), nil, "clone", "-q", "--branch", "main", r.bare, dir)
	return &Git{Dir: dir, Env: []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}}
}

func (r *repo) remoteHead() string { return gitT(r.t, r.bare, nil, "rev-parse", "main") }

func (r *repo) remoteFile(p string) string {
	return gitT(r.t, r.bare, nil, "show", "main:"+p)
}

func (r *repo) prop(id, oldID, oldPath, newID, newPath string) Proposal {
	return Proposal{ID: id, Op: reconcile.OpArchive, OldNoteID: oldID, OldBlob: r.blobs[oldPath], NewNoteID: newID,
		NewBlob: r.blobs[newPath], Relation: reconcile.RelSupersedes, Confidence: 0.95, Status: "proposed",
		Evidence: map[string]any{"old_quote": "x", "reason": "y"}}
}

// pair seeds an eligible old/new pair n and returns its proposal.
func (r *repo) pair(n int, oldExtra ...string) Proposal {
	op := fmt.Sprintf("60-knowledge/old-%02d.md", n)
	np := fmt.Sprintf("60-knowledge/new-%02d.md", n)
	r.note(op, fmt.Sprintf("old-%02d", n), eligible(oldExtra...), fmt.Sprintf("Old body %d.\n\nSecond paragraph stays byte-identical.\n", n))
	r.note(np, fmt.Sprintf("new-%02d", n), eligible(), fmt.Sprintf("New body %d.\n", n))
	return r.prop(fmt.Sprintf("p-%02d", n), fmt.Sprintf("old-%02d", n), op, fmt.Sprintf("new-%02d", n), np)
}

type fakeProps struct {
	mu      sync.Mutex
	list    []Proposal
	listErr error
	records []string
}

func (f *fakeProps) ListProposed(context.Context) ([]Proposal, error) { return f.list, f.listErr }
func (f *fakeProps) Record(_ context.Context, id, status, url string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append(f.records, id+"="+status+" "+url)
	return nil
}

type fakePreflight struct{ err error }

func (f fakePreflight) Check(context.Context, *Git) error { return f.err }

func defaultConfig(t *testing.T) reconcile.Config {
	cfg, err := reconcile.ConfigFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func (r *repo) applier(props []Proposal) (*Applier, *fakeProps, *bytes.Buffer) {
	fp := &fakeProps{list: props}
	var stderr bytes.Buffer
	return &Applier{
		Git: r.clone(), Remote: "origin", Branch: "main", RepoURL: "https://github.com/example-org/ai-context",
		Proposals: fp, Preflight: fakePreflight{}, Config: defaultConfig(r.t), Enabled: true,
		Notices: &Notices{Path: filepath.Join(r.t.TempDir(), "notices.jsonl"), Stderr: &stderr},
		RunID:   "0b3c5d7e-1111-4222-8333-444455556666",
	}, fp, &stderr
}

var errBoom = errors.New("boom")
