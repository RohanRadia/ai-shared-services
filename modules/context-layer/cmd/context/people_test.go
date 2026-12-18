package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/worker"
	"github.com/google/uuid"
)

// Review 50-r1 S1: people-backfill runs as context_processor only, so --apply
// can never run as the migrator or the postgres superuser.
func TestPeopleBackfillRefusesOtherRoles(t *testing.T) {
	testutil.Store(t) // migrated database
	for _, user := range []string{"postgres", "context_retention", "context_mcp"} {
		t.Setenv("DATABASE_URL_PROCESSOR", roleURL(t, user))
		t.Setenv("DATABASE_URL_PROCESSOR_FILE", "")
		t.Setenv("DATABASE_URL_PROCESSOR_SECRET", "")
		if err := cmdPeopleBackfill(context.Background(), []string{"--apply"}); err == nil {
			t.Fatalf("people-backfill --apply ran with a %s URL", user)
		}
	}
	// No fallback to the general DATABASE_URL (which may be a superuser).
	t.Setenv("DATABASE_URL_PROCESSOR", "")
	t.Setenv("DATABASE_URL", roleURL(t, "context_processor"))
	t.Setenv("WORKER_SECRETS", "")
	if err := cmdPeopleBackfill(context.Background(), nil); err == nil {
		t.Fatal("people-backfill fell back to DATABASE_URL")
	}
	// The processor role works (dry run).
	t.Setenv("DATABASE_URL_PROCESSOR", roleURL(t, "context_processor"))
	if err := cmdPeopleBackfill(context.Background(), nil); err != nil {
		t.Fatalf("people-backfill as processor: %v", err)
	}
}

// Review 50-r1 S2: confirm and un-merge need a named approver and the flag,
// and fail before they touch the database.
func TestPeopleOwnerCommandsNeedApproval(t *testing.T) {
	t.Setenv("DATABASE_URL_OWNER", "")
	t.Setenv("DATABASE_URL_OWNER_FILE", "")
	ctx := context.Background()
	cases := map[string][]string{
		"confirm: nothing":    {"--identity-id=00000000-0000-0000-0000-000000000001"},
		"confirm: no yes":     {"--identity-id=00000000-0000-0000-0000-000000000001", "--approver=Test"},
		"confirm: no name":    {"--identity-id=00000000-0000-0000-0000-000000000001", "--i-have-owner-yes"},
		"unmerge: nothing":    {"--merge-id=00000000-0000-0000-0000-000000000001"},
		"unmerge: no yes":     {"--origin=backfill", "--approver=Test"},
		"unmerge: no name":    {"--origin=backfill", "--i-have-owner-yes"},
		"unmerge: blank name": {"--origin=backfill", "--approver= ", "--i-have-owner-yes"},
	}
	for name, args := range cases {
		var err error
		if strings.HasPrefix(name, "confirm") {
			err = cmdPeopleConfirm(ctx, args)
		} else {
			err = cmdPeopleUnmerge(ctx, args)
		}
		if err == nil || (!strings.Contains(err.Error(), "--approver") && !strings.Contains(err.Error(), "--i-have-owner-yes")) {
			t.Errorf("%s: want an approval error, got %v", name, err)
		}
	}
}

func captureStdout(t *testing.T, fn func() error) string {
	t.Helper()
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := fn()
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// S5 + S8: bulk un-merge by origin runs behind the same gate, rejects a bad
// origin or --since without --origin, and its output says owner confirmations
// were cleared.
func TestPeopleUnmergeBulkAndOutputNote(t *testing.T) {
	testutil.Store(t)
	t.Setenv("DATABASE_URL_OWNER", roleURL(t, "context_owner"))
	ctx := context.Background()
	out := captureStdout(t, func() error {
		return cmdPeopleUnmerge(ctx, []string{"--origin=backfill", "--since=2026-11-28T00:00:00Z", "--approver=Test", "--i-have-owner-yes"})
	})
	if !strings.Contains(out, `"merges_undone": 0`) || !strings.Contains(out, "confirmations on the moved identities were cleared") {
		t.Fatalf("output: %s", out)
	}
	if err := cmdPeopleUnmerge(ctx, []string{"--origin=bogus", "--approver=Test", "--i-have-owner-yes"}); err == nil {
		t.Fatal("bad origin accepted")
	}
	if err := cmdPeopleUnmerge(ctx, []string{"--since=2026-11-28T00:00:00Z", "--merge-id=00000000-0000-0000-0000-000000000001", "--approver=Test", "--i-have-owner-yes"}); err == nil {
		t.Fatal("--since without --origin accepted")
	}
}

// SA-RPT-26 C5: the owner commands connect as context_owner and nothing else:
// not context_retention (the housekeeping job can read that credential), not
// the superuser, and not through DATABASE_URL.
func TestOwnerCommandsRefuseEveryOtherRole(t *testing.T) {
	testutil.Store(t)
	ctx := context.Background()
	approved := []string{"--approver=Test", "--i-have-owner-yes"}
	cmds := map[string]func() error{
		"confirm": func() error {
			return cmdPeopleConfirm(ctx, append([]string{"--identity-id=00000000-0000-0000-0000-000000000001"}, approved...))
		},
		"unmerge":          func() error { return cmdPeopleUnmerge(ctx, append([]string{"--origin=backfill"}, approved...)) },
		"unmerge --list":   func() error { return cmdPeopleUnmerge(ctx, []string{"--list"}) },
		"list-unconfirmed": func() error { return cmdPeopleListUnconfirmed(ctx, nil) },
		"unconfirm": func() error {
			return cmdPeopleUnconfirm(ctx, append([]string{"--identity-id=00000000-0000-0000-0000-000000000001"}, approved...))
		},
	}
	for name, run := range cmds {
		for _, user := range []string{"postgres", "context", "context_retention", "context_processor", "context_mcp", "context_migrator"} {
			t.Setenv("DATABASE_URL_OWNER", roleURL(t, user))
			if err := run(); err == nil {
				t.Errorf("%s ran with a %s URL", name, user)
			}
		}
		// No fallback: DATABASE_URL_RETENTION and DATABASE_URL do not stand in.
		t.Setenv("DATABASE_URL_OWNER", "")
		t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_retention"))
		t.Setenv("DATABASE_URL", roleURL(t, "context_owner"))
		t.Setenv("WORKER_SECRETS", "")
		if err := run(); err == nil {
			t.Errorf("%s fell back to another URL", name)
		}
		t.Setenv("DATABASE_URL_RETENTION", "")
		t.Setenv("DATABASE_URL", "")
	}
	t.Setenv("DATABASE_URL_OWNER", roleURL(t, "context_owner"))
	if err := cmdPeopleUnmerge(ctx, []string{"--list"}); err != nil {
		t.Fatalf("owner role refused: %v", err)
	}
}

// S1 (F06): --apply needs a dry-run report from the last 24 hours with equal
// counts, or the audited flag with a named approver.
func TestPeopleBackfillApplyNeedsADryRun(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	t.Setenv("DATABASE_URL_PROCESSOR", roleURL(t, "context_processor"))
	if err := cmdPeopleBackfill(ctx, []string{"--apply"}); err == nil || !strings.Contains(err.Error(), "dry run") {
		t.Fatalf("apply without a dry run: %v", err)
	}
	if err := cmdPeopleBackfill(ctx, []string{"--i-reviewed-the-dry-run"}); err == nil {
		t.Fatal("the review flag without --apply was accepted")
	}
	if err := cmdPeopleBackfill(ctx, []string{"--apply", "--i-reviewed-the-dry-run"}); err == nil || !strings.Contains(err.Error(), "--approver") {
		t.Fatalf("the review flag needs a named approver: %v", err)
	}
	if err := cmdPeopleBackfill(ctx, nil); err != nil { // the dry run, stores its counts
		t.Fatal(err)
	}
	if err := cmdPeopleBackfill(ctx, []string{"--apply"}); err != nil {
		t.Fatalf("apply after a matching dry run: %v", err)
	}
	var kinds string
	if err := st.Pool.QueryRow(ctx, `SELECT string_agg(kind, ',' ORDER BY at, kind) FROM backfill_runs`).Scan(&kinds); err != nil || kinds != "dry_run,apply" {
		t.Fatalf("runs recorded %q (%v)", kinds, err)
	}
	// An expired report (older than 24 h) does not authorise.
	if _, err := st.Pool.Exec(ctx, `UPDATE backfill_runs SET at = now() - interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	if err := cmdPeopleBackfill(ctx, []string{"--apply"}); err == nil {
		t.Fatal("an expired dry-run report authorised an apply")
	}
	// The audited override works and is recorded with the approver.
	if err := cmdPeopleBackfill(ctx, []string{"--apply", "--i-reviewed-the-dry-run", "--approver=Test Person"}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM backfill_runs WHERE kind='apply_unreviewed' AND approver='Test Person'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("override not audited: %d %v", n, err)
	}
}

// 50-r2 R2-F2: the owner role has no Secret Manager path.
func TestOwnerRoleRefusesSecretPath(t *testing.T) {
	testutil.Store(t)
	t.Setenv("DATABASE_URL_OWNER", "")
	t.Setenv("DATABASE_URL_OWNER_FILE", "")
	t.Setenv("DATABASE_URL_OWNER_SECRET", "database-url-owner")
	if _, err := worker.ResolveDSN(context.Background(), worker.RoleOwner); err == nil || !strings.Contains(err.Error(), "not supported for the owner role") {
		t.Fatalf("owner _SECRET accepted or unclear error: %v", err)
	}
	t.Setenv("DATABASE_URL_OWNER_SECRET", "")
	t.Setenv("WORKER_SECRETS", "secretmanager")
	if _, err := worker.ResolveDSN(context.Background(), worker.RoleOwner); err == nil {
		t.Fatal("owner role read through WORKER_SECRETS")
	}
	// A file works.
	f := filepath.Join(t.TempDir(), "owner.url")
	if err := os.WriteFile(f, []byte(roleURL(t, "context_owner")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_SECRETS", "")
	t.Setenv("DATABASE_URL_OWNER_FILE", f)
	if _, err := worker.ResolveDSN(context.Background(), worker.RoleOwner); err != nil {
		t.Fatalf("owner _FILE refused: %v", err)
	}
}

// 50-r2 R2-F5: people-unconfirm clears exactly one identity, audits it with a
// code, and class A is false afterwards.
func TestPeopleUnconfirm(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	var a, b uuid.UUID
	for i, v := range []string{"15550100111@s.whatsapp.net", "15550100222@s.whatsapp.net"} {
		var p, id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO people (display_name) VALUES ('X') RETURNING id`).Scan(&p); err != nil {
			t.Fatal(err)
		}
		if err := st.Pool.QueryRow(ctx, `INSERT INTO identities (person_id, kind, value, source) VALUES ($1,'whatsapp_jid',$2,'whatsapp') RETURNING id`, p, v).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			a = id
		} else {
			b = id
		}
		if _, err := st.ConfirmIdentity(ctx, "whatsapp_jid", v); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DATABASE_URL_OWNER", roleURL(t, "context_owner"))
	// Refused without approval, and the row is untouched.
	if err := cmdPeopleUnconfirm(ctx, []string{"--identity-id=" + a.String()}); err == nil {
		t.Fatal("unconfirm without approval")
	}
	if err := cmdPeopleUnconfirm(ctx, []string{"--identity-id=bad", "--approver=Test", "--i-have-owner-yes"}); err == nil {
		t.Fatal("bad uuid accepted")
	}
	out := captureStdout(t, func() error {
		return cmdPeopleUnconfirm(ctx, []string{"--identity-id=" + a.String(), "--approver=Test", "--i-have-owner-yes"})
	})
	if !strings.Contains(out, `"owner_confirmed": false`) {
		t.Fatalf("output %q", out)
	}
	if ok, _ := st.ClassAEligibleIdentity(ctx, "whatsapp_jid", "15550100111@s.whatsapp.net"); ok {
		t.Fatal("still class A eligible after unconfirm")
	}
	if ok, _ := st.ClassAEligibleIdentity(ctx, "whatsapp_jid", "15550100222@s.whatsapp.net"); !ok {
		t.Fatal("unconfirm touched another identity")
	}
	var n int
	var code string
	if err := st.Pool.QueryRow(ctx, `SELECT count(*), max(code) FROM identity_audit WHERE action='unconfirm' AND identity_id=$1`, a).Scan(&n, &code); err != nil || n != 1 || code != "owner_unconfirm" {
		t.Fatalf("audit n=%d code=%q err=%v", n, code, err)
	}
	// A second unconfirm of the same identity finds nothing to do.
	if err := cmdPeopleUnconfirm(ctx, []string{"--identity-id=" + a.String(), "--approver=Test", "--i-have-owner-yes"}); err == nil {
		t.Fatal("unconfirm of an unconfirmed identity succeeded")
	}
	_ = b
}
