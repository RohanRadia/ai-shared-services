package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Option C brief 04 / ADR-0006 (revised). These guard the sync_now design:
// a Postgres request table, MCP that only inserts and polls, no new transport.

func goFiles(t *testing.T, dir string, includeTests bool) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root(t), dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no go files in %s", dir)
	}
	out := map[string]string{}
	for _, f := range files {
		if !includeTests && strings.HasSuffix(f, "_test.go") {
			continue
		}
		rel, _ := filepath.Rel(root(t), f)
		out[rel] = read(t, rel)
	}
	return out
}

func TestSyncNowNoPubSub(t *testing.T) {
	for name, src := range tfFiles(t) {
		if name == "billing.tf" || name == "notes_vertex_budget.tf" {
			continue // billing-cap and the step-10 notes Vertex budget notify Pub/Sub; unrelated to sync_now
		}
		mustNotContain(t, name, strings.ToLower(src), "google_pubsub", "pubsub.googleapis.com", "roles/pubsub")
	}
}

func TestSyncNowNoHTTPServerOnVM(t *testing.T) {
	for _, dir := range []string{"internal/worker", "internal/bridge"} {
		for name, src := range goFiles(t, dir, false) {
			if strings.Contains(name, "health.go") {
				continue // loopback-only health, guarded elsewhere
			}
			mustNotContain(t, name, src, "http.ListenAndServe", "http.Server{", "net.Listen(")
		}
	}
	worker := read(t, "cmd/context/worker.go")
	mustNotContain(t, "cmd/context/worker.go", worker, "ListenAndServe", "net.Listen(", `"/sync`)
	mustNotContain(t, "infra/vm/startup.sh.tftpl", read(t, "infra/vm/startup.sh.tftpl"), "sync_now")
	for name, src := range tfFiles(t) {
		mustNotContain(t, name, src, "sync_now", "sync-now")
	}
}

func TestMCPNeverListens(t *testing.T) {
	for name, src := range goFiles(t, "internal/mcp", false) {
		mustNotContain(t, name, strings.ToUpper(src), "LISTEN ", "PG_NOTIFY", "WAITFORNOTIFICATION", ".LISTEN(")
		mustNotContain(t, name, src, "--reset-checkpoint", "reset_checkpoint", "DeleteCheckpoint")
	}
}

func TestSyncRequestsMigration(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root(t), "migrations", "*_sync_requests.sql"))
	if len(files) != 1 {
		t.Fatalf("want exactly one sync_requests migration, got %v", files)
	}
	base := filepath.Base(files[0])
	n, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
	if err != nil || n < 5 {
		t.Fatalf("migration %s must be numbered 005 or later (003 and 004 belong to PR #4)", base)
	}
	if n != 10 {
		t.Fatalf("migration %s: brief 04 owns 010", base)
	}
	b, _ := os.ReadFile(files[0])
	sql := string(b)
	m := regexp.MustCompile(`source\s+text NOT NULL CHECK \(source IN \(([^)]*)\)\)`).FindStringSubmatch(sql)
	if m == nil {
		t.Fatal("source CHECK not found")
	}
	if strings.Contains(strings.ToLower(m[1]), "whatsapp") {
		t.Fatalf("whatsapp must not be a v1 sync source: %s", m[1])
	}
	for _, want := range []string{"icloud_mail", "icloud_calendar", "icloud_contacts"} {
		if !strings.Contains(m[1], want) {
			t.Fatalf("source CHECK lacks %s", want)
		}
	}
	norm := norm(sql)
	for _, want := range []string{
		"GRANT INSERT (source, requester) ON sync_requests TO context_mcp",
		"GRANT SELECT ON sync_requests TO context_mcp",
		"pg_notify('sync_request', '')",
		"RAISE EXCEPTION 'rate_limited'",
		"CREATE UNIQUE INDEX sync_requests_one_open",
	} {
		if !strings.Contains(norm, want) {
			t.Errorf("migration lacks %q", want)
		}
	}
	if regexp.MustCompile(`(?i)GRANT[^;]*\b(UPDATE|DELETE|ALL)\b[^;]*ON sync_requests TO context_mcp`).MatchString(sql) {
		t.Error("context_mcp must not get UPDATE, DELETE or ALL on sync_requests")
	}
}

func TestSyncNowTaskSharesIdleDelta(t *testing.T) {
	w := read(t, "cmd/context/worker.go")
	mustContain(t, "cmd/context/worker.go", w, `Name: "sync-now"`, "serial.Share(mailSource", "serial.SharedDelta(mailSource)", "worker.RoleWriter")
	mustNotContain(t, "cmd/context/worker.go", w, "RoleMigrator", "RoleRetention")
}
