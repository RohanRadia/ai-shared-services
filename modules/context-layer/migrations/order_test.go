package migrations

import "testing"

// The runner keys on the file name. PR #4 ships a different
// 004_purge_grants.sql, so ours must not use that name: if PR #4's file were
// applied first, ours would be skipped silently.
func TestMigrationFilesAreOrderedAndDoNotCollideWithPR4(t *testing.T) {
	names, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	idx := map[string]int{}
	for i, n := range names {
		idx[n] = i
	}
	for _, n := range []string{"003_task_provenance.sql", "005_source_health_degraded.sql", "007_purge_role_hardening.sql"} {
		if _, ok := idx[n]; !ok {
			t.Fatalf("%s is not embedded: %v", n, names)
		}
	}
	if idx["007_purge_role_hardening.sql"] < idx["005_source_health_degraded.sql"] {
		t.Fatalf("007 must run after 005: %v", names)
	}
	if _, ok := idx["004_purge_grants.sql"]; ok {
		t.Fatal("004_purge_grants.sql is PR #4's name; our purge hardening is 007_purge_role_hardening.sql")
	}
}
