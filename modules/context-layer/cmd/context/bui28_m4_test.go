package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-28 M4 (migration 059): housekeeping's approval.notice.stale ignores a retired notice and
// reports nothing while the policy is not required; with the policy required a queued notice
// older than 15 minutes still fails the job, exactly as before.
func TestBUI28M4_NoticeStaleIgnoresRetiredAndNotRequired(t *testing.T) {
	adm := testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	exec := func(qs ...string) {
		t.Helper()
		tx, err := adm.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		for _, q := range append([]string{`SET LOCAL session_replication_role = replica`}, qs...) {
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Fatalf("%v (%s)", err, q)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// One draft with an old queued notice (the live 2 Dec shape), written around the guards.
	exec(`INSERT INTO outbox.items (id, channel, kind, created_by, idempotency_key, risk_class, target, payload, content_sha256, expires_at, state)
	      VALUES ('00000000-0000-4000-8000-0000000000b4', 'email', 'email_new', 'grokbot-drafter', 'bui28-m4-hk', 'A', '{}', '{}', repeat('a', 64), now() + interval '1 day', 'draft')`,
		`INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix, queued_at)
	      VALUES ('00000000-0000-4000-8000-0000000000b4', 'email', 'aaaaaaaa', now() - interval '9 days')`)

	stale := func() bool {
		t.Helper()
		logs := testutil.CaptureLogs(t)
		_ = approvalOrphanCheck(ctx, ret)
		return logs.Has(t, noticeStaleMsg)
	}
	if stale() {
		t.Fatal("approval.notice.stale while the notice is not required")
	}
	testutil.RequireNoticeForTest(t, adm)
	if !stale() {
		t.Fatal("no approval.notice.stale for a stale queued notice while required")
	}
	exec(`UPDATE outbox.send_notices SET state = 'retired', retired_code = 'bui28_notice_disabled', retired_at = now()`)
	if stale() {
		t.Fatal("approval.notice.stale for a retired notice")
	}
}

// The start-up note: a mismatch between APPROVAL_NOTICE_ENABLED and the database policy is
// logged (both directions), an unreadable policy is logged, and nothing else happens.
func TestBUI28M4_NoticePolicyNoteLogsMismatchOnly(t *testing.T) {
	for _, c := range []struct {
		name     string
		env, db  bool
		err      error
		msg      string
		contains string
	}{
		{"agree off", false, false, nil, noticePolicyMsg, "db_required=false"},
		{"agree on", true, true, nil, noticePolicyMsg, "db_required=true"},
		{"env on db off", true, false, nil, noticePolicyMismatchMsg, "the mailer has nothing to send"},
		{"env off db on", false, true, nil, noticePolicyMismatchMsg, "notice_unsent"},
		{"unreadable", false, false, errors.New("boom"), noticePolicyUnreadableMsg, "env_enabled=false"},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := captureSlog(t)
			noticePolicyNote(context.Background(), c.env, func(context.Context) (bool, error) { return c.db, c.err })
			out := logs.String()
			if !strings.Contains(out, "msg="+c.msg) || !strings.Contains(out, c.contains) || strings.Contains(out, "boom") {
				t.Fatalf("log: %s", out)
			}
			if strings.Count(out, "\n") != 1 {
				t.Fatalf("want one line: %s", out)
			}
		})
	}
}
