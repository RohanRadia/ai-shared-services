package fit

import (
	"regexp"
	"strings"
	"testing"
)

// Step 11: database-url-notes gets its version from Terraform, the same way
// as every other database-url-* secret, and the URL has the processor's shape
// (own login, private IP, sslmode=require). It is VM-only, so it must not be
// in cloud_run_db_urls, and no Cloud Run service or job may read it.
func TestNotesDatabaseURLVersionMirrorsProcessor(t *testing.T) {
	all := tfFiles(t)
	sec, sql := all["secrets.tf"], all["sql.tf"]

	v := norm(block(t, sec, `resource "google_secret_manager_secret_version" "database_url_notes"`))
	mustContain(t, "database_url_notes version", v,
		"secret = google_secret_manager_secret.database_url_notes.id",
		"secret_data = local.notes_url")
	if n := strings.Count(sec, `resource "google_secret_manager_secret_version" "database_url_notes"`); n != 1 {
		t.Errorf("database_url_notes versions = %d, want 1", n)
	}

	url := func(name string) string {
		m := regexp.MustCompile(`(?m)^\s*` + name + `\s*=\s*"([^"]+)"`).FindStringSubmatch(sql)
		if m == nil {
			t.Fatalf("local %s not found in sql.tf", name)
		}
		return m[1]
	}
	notes, proc := url("notes_url"), url("processor_url")
	if want := strings.NewReplacer("context_processor", "context_notes", "random_password.processor", "random_password.notes").Replace(proc); notes != want {
		t.Errorf("notes_url = %q, want the processor shape %q", notes, want)
	}
	if !strings.Contains(notes, "${local.sql_private_host}:5432/context?sslmode=require") || strings.Contains(notes, "/cloudsql") {
		t.Errorf("notes_url must dial the private IP with sslmode=require: %q", notes)
	}

	locals := norm(block(t, sql, "cloud_run_db_urls = ["))
	if strings.Contains(locals, "notes_url") {
		t.Error("notes_url must not be in cloud_run_db_urls (VM-only)")
	}
	for _, f := range []string{"run.tf", "housekeeping.tf", "retention.tf"} {
		if strings.Contains(all[f], "database_url_notes") {
			t.Errorf("%s references database_url_notes; only the VM may read it", f)
		}
	}
}
