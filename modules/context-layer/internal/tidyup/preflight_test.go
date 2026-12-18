package tidyup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeAPIs struct {
	private   bool
	locked    bool
	retention string
	bundleAge time.Duration
	status    int
}

func (f *fakeAPIs) server(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "bad", 400)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		switch {
		case r.URL.Path == "/repos/example-org/ai-context":
			_ = json.NewEncoder(w).Encode(map[string]any{"private": f.private, "full_name": "example-org/ai-context"})
		case r.URL.Path == "/b/"+BackupBucket:
			_ = json.NewEncoder(w).Encode(map[string]any{"retentionPolicy": map[string]any{"retentionPeriod": f.retention, "isLocked": f.locked}})
		case r.URL.Path == "/b/"+BackupBucket+"/o":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{
				{"name": "ai-context-old.bundle", "timeCreated": time.Now().Add(-20 * 24 * time.Hour).Format(time.RFC3339)},
				{"name": "ai-context-new.bundle", "timeCreated": time.Now().Add(-f.bundleAge).Format(time.RFC3339)},
				{"name": "notes.txt", "timeCreated": time.Now().Format(time.RFC3339)},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func restoreGit(t *testing.T, ticked bool) *Git {
	dir := t.TempDir()
	mark := " "
	if ticked {
		mark = "x"
	}
	if err := os.MkdirAll(filepath.Join(dir, "75-tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, BackupTaskPath), []byte("- ["+mark+"] One restore test to an identical repo is recorded (evidence)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Git{Dir: dir}
}

// SA-004 preflight: each failure refuses; only the full set passes.
func TestPreflightSA004(t *testing.T) {
	good := fakeAPIs{private: true, locked: true, retention: "2592000", bundleAge: 2 * 24 * time.Hour}
	run := func(f fakeAPIs, ticked bool, gcsErr bool) error {
		s := f.server(t)
		c := &Checks{GCSBase: s.URL, GitHubAPI: s.URL, Owner: "example-org", Repo: "ai-context",
			GitHubToken: func() string { return "gh" },
			GCSToken: func(context.Context) (string, error) {
				if gcsErr {
					return "", errBoom
				}
				return "gcs", nil
			}}
		return c.Check(context.Background(), restoreGit(t, ticked))
	}
	if err := run(good, true, false); err != nil {
		t.Fatalf("good preflight refused: %v", err)
	}
	bad := map[string]func() error{
		"restore not recorded": func() error { return run(good, false, false) },
		"public repo":          func() error { f := good; f.private = false; return run(f, true, false) },
		"unlocked":             func() error { f := good; f.locked = false; return run(f, true, false) },
		"29 days":              func() error { f := good; f.retention = "2505600"; return run(f, true, false) },
		"bad retention":        func() error { f := good; f.retention = "soon"; return run(f, true, false) },
		"stale bundle":         func() error { f := good; f.bundleAge = 9 * 24 * time.Hour; return run(f, true, false) },
		"gcs token":            func() error { return run(good, true, true) },
		"api 403":              func() error { f := good; f.status = 403; return run(f, true, false) },
	}
	for name, fn := range bad {
		if fn() == nil {
			t.Errorf("%s: preflight passed", name)
		}
	}
	c := &Checks{Owner: "example-org", Repo: "ai-context", GitHubToken: func() string { return "" }}
	if c.Check(context.Background(), restoreGit(t, true)) == nil {
		t.Error("no GitHub token passed")
	}
}
