package testutil

import (
	"context"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/migrations"
	"github.com/jackc/pgx/v5"
)

// Store opens Postgres, migrates, and truncates. Tests that call it take an
// exclusive file lock so packages can share one database.
func Store(t *testing.T) *store.Store {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	lock, err := os.OpenFile("/tmp/context-layer-pg.lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("flock: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		_ = lock.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(ctx, url)
	if err != nil {
		t.Fatalf("postgres: %v (start it with docker compose up postgres -d)", err)
	}
	t.Cleanup(st.Close)
	if err := migrations.Up(ctx, st.Pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := st.Pool.Exec(ctx, `
		TRUNCATE raw_items, checkpoints, source_health, documents, identities, people,
		         tasks, task_events, change_log, sync_requests, tombstones, ingest_quarantine,
		         note_files, note_chunks, notes_checkpoint, notes_pending, notes_audit, llm_spend,
		         reconcile_runs, reconcile_proposals, reconcile_pair_decisions,
		         person_merges, person_merge_items, identity_audit, wa_threads, backfill_runs RESTART IDENTITY CASCADE
	`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	resetOutbox(t, st)
	return st
}

// OpenRole opens a pool as one of the limited roles, using the local compose
// password (the same as the role name). The caller must already hold a
// testutil.Store so migrations have run and the lock is held.
func OpenRole(t *testing.T, role string, maxConns int32) *store.Store {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, role)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.OpenMax(ctx, u.String(), maxConns)
	if err != nil {
		t.Fatalf("open %s: %v", role, err)
	}
	t.Cleanup(st.Close)
	return st
}

// resetOutbox empties the MS-01 outbox and audit tables and puts the kill
// switch back to its default (disabled). The tables are append-only and carry
// TRUNCATE guards, so the reset runs as the test superuser with triggers
// bypassed (session_replication_role = replica) inside one transaction.
func resetOutbox(t *testing.T, st *store.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("outbox reset begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`,
		`TRUNCATE outbox.items, outbox.selfchat_evidence, outbox.owner_self, outbox.approvals, outbox.approval_requests,
		   outbox.passkey_credentials, outbox.enrolment_tokens, outbox.send_notices, outbox.notice_selftest`,
		`UPDATE outbox.approval_method_gates SET enabled = false, verified_by = NULL, changed_by = 'migration'`,
		`TRUNCATE send_audit.events`,
		`DELETE FROM send_audit.tip_anchor`,
		`INSERT INTO send_audit.tip_anchor (tip_id, tip_hash, row_count) VALUES (0, repeat('0', 64), 0)`,
		`UPDATE send_audit.chain_base SET base_id = 0, base_hash = repeat('0', 64)`,
		`UPDATE outbox.control SET enabled = false, reason = 'default_disabled', changed_by = 'migration',
		   consecutive_errors = 0, tripped_code = NULL`,
		`DELETE FROM outbox.approver_names WHERE name <> 'owner-approver'`,
		`UPDATE outbox.policy_gates SET open = false, reason = 'default_closed', changed_by = 'migration'`,
		// Migration 046: back to the seeded state (two allowlist rows, three unbound slots, no
		// class A open record) and the self-chat grants stay revoked. The window itself is
		// seeded ENFORCED by 046 and ended by 058 (BUI-28); the outbox tests that predate it use fake
		// recipients, so the reset turns it off and the 046 tests turn it on with
		// EnforceTestWindow.
		// Migrations 052, 053, 054 and 055 may have replaced slots 2 and 3 under a function
		// approval row: restore slot 3's seeded email_reply shape and point all slots back at the
		// seeded approval before function approval rows are deleted below.
		`UPDATE outbox.test_window_slots SET kind = 'email_reply', email_mode = 'reply', thread_of = 2,
		   body = NULL WHERE slot = 3`,
		`UPDATE outbox.test_window_slots SET draft_id = NULL, content_sha256 = NULL, bound_at = NULL, consumed_at = NULL,
		   approval_id = (SELECT min(id) FROM outbox.test_window_approvals WHERE purpose = 'slots' AND origin = 'migration')`,
		`DELETE FROM outbox.test_allowlist WHERE approval_id IN (SELECT id FROM outbox.test_window_approvals WHERE origin = 'function')`,
		`DELETE FROM outbox.test_window_approvals WHERE origin = 'function'`,
		// Re-seed the two t422u allowlist rows if a test deleted them (046 seed).
		`INSERT INTO outbox.test_allowlist (kind, value, approval_id)
		   SELECT 'whatsapp_lid', '10000000000000@lid', min(id) FROM outbox.test_window_approvals
		    WHERE purpose = 'allowlist' AND origin = 'migration'
		   ON CONFLICT DO NOTHING`,
		`INSERT INTO outbox.test_allowlist (kind, value, approval_id)
		   SELECT 'email', 'owner-alerts@example.com', max(id) FROM outbox.test_window_approvals
		    WHERE purpose = 'allowlist' AND origin = 'migration'
		   ON CONFLICT DO NOTHING`,
		`TRUNCATE outbox.class_a_gate_opens`,
		// Migration 047: no channel enable record (the control rows are reset above).
		`TRUNCATE outbox.channel_enable_opens`,
		// Migration 048: no t422u pre-approve record (items/approvals are truncated above;
		// slots are unbound above).
		`TRUNCATE outbox.t422u_slot_preapprove_runs`,
		`TRUNCATE outbox.t422u_slot_rearm_runs`,
		// Migration 052: no email retry record and no retired slot rows.
		`TRUNCATE outbox.t422u_email_retry_runs, outbox.test_window_slot_retired`,
		// Migration 053: no second email retry record.
		`TRUNCATE outbox.t422u_email_retry2_runs`,
		// Migration 054: no email test 3 record.
		`TRUNCATE outbox.t422u_email_test3_runs`,
		// Migration 055: no MS-08c single-use test record.
		`TRUNCATE outbox.ms08c_test_runs`,
		// Migration 056: no cloud live-test record.
		`TRUNCATE outbox.ms08c_cloud_test_runs`,
		// Migration 058 (BUI-28): no window-end record. The window stays off, as 058 left it.
		`TRUNCATE outbox.test_window_ends`,
		`UPDATE outbox.test_window SET enforced = false`,
		selfChatRevoke,
		// Migration 058 (BUI-28 M3): no login role may run outbox_approve_token; a test that
		// called GrantTokenApprovalForTest cannot leave the grant behind.
		tokenApproveRevoke,
		// Migration 059 (BUI-28 M4): the notice policy back to its seed (not required) and
		// the seed record only. Tests about the required case call RequireNoticeForTest.
		`UPDATE outbox.notice_policy SET required = false`,
		`DELETE FROM outbox.notice_policy_changes WHERE id > (SELECT min(id) FROM outbox.notice_policy_changes)`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("outbox reset: %v (%s)", err, q)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("outbox reset commit: %v", err)
	}
}

const selfChatFns = `outbox.outbox_approve_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz),
  outbox.outbox_reject_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)`

// selfChatRevoke is migration 046's revoke, repeated on every reset so a test that called
// GrantSelfChatForTest cannot leave the grant behind.
const selfChatRevoke = `REVOKE EXECUTE ON FUNCTION ` + selfChatFns + ` FROM context_dispatcher, PUBLIC`

// EnforceTestWindow puts the migration 046 test window back to its seeded, enforced state for
// the rest of the test (the reset turns it off; see resetOutbox).
func EnforceTestWindow(t *testing.T, st *store.Store) {
	t.Helper()
	replicaExec(t, st, `UPDATE outbox.test_window SET enforced = true`)
}

// GrantSelfChatForTest gives context_dispatcher back EXECUTE on the self-chat approve and reject
// functions for one test, so the (pre-046) SQL evidence checks stay covered. Migration 046
// revokes it in every real database and nothing in production grants it back; the next reset
// revokes it again.
func GrantSelfChatForTest(t *testing.T, st *store.Store) {
	t.Helper()
	replicaExec(t, st, `GRANT EXECUTE ON FUNCTION `+selfChatFns+` TO context_dispatcher`)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = st.Pool.Exec(ctx, selfChatRevoke)
	})
}

const tokenApproveFn = `outbox.outbox_approve_token(uuid, text, text)`

// tokenApproveRevoke is migration 058's revoke, repeated on every reset.
const tokenApproveRevoke = `REVOKE EXECUTE ON FUNCTION ` + tokenApproveFn + ` FROM context_mcp, PUBLIC`

// GrantTokenApprovalForTest gives context_mcp back EXECUTE on outbox_approve_token for one test.
// Many outbox, dispatcher and bridge tests use the (pre-058) token path only as a quick way to
// get an approved row; migration 058 (BUI-28 M3) revoked it in every real database and nothing
// in production grants it back. The next reset revokes it again. Never use it in a test whose
// subject is who may approve.
func GrantTokenApprovalForTest(t *testing.T, st *store.Store) {
	t.Helper()
	replicaExec(t, st, `GRANT EXECUTE ON FUNCTION `+tokenApproveFn+` TO context_mcp`)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = st.Pool.Exec(ctx, tokenApproveRevoke)
	})
}

// ApproveTokenForTest runs the (pre-058) token approval as context_mcp for a test that only needs
// an approved row: it grants context_mcp EXECUTE on outbox_approve_token, calls it through mcp,
// and revokes the grant again before it returns, so no other statement in the test sees it.
// Production has no such grant (migration 058, BUI-28 M3).
func ApproveTokenForTest(t testing.TB, mcp *store.Store, draftID, contentSHA256, actor string) (store.ApprovalResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		url = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("superuser connect: %v", err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, `GRANT EXECUTE ON FUNCTION `+tokenApproveFn+` TO context_mcp`); err != nil {
		t.Fatalf("grant: %v", err)
	}
	defer func() {
		if _, err := conn.Exec(context.Background(), tokenApproveRevoke); err != nil {
			t.Errorf("revoke: %v", err)
		}
	}()
	return mcp.ApproveToken(ctx, draftID, contentSHA256, actor)
}

// RequireNoticeForTest sets the migration 059 notice policy to required for the rest of the
// test: outbox_claim then queues a post-send notice for every R send and gates owner_card
// claims on a queued one, exactly as 055 did. The reset puts it back to not required (059's
// seed, the owner t336u).
func RequireNoticeForTest(t *testing.T, st *store.Store) {
	t.Helper()
	replicaExec(t, st, `UPDATE outbox.notice_policy SET required = true`)
}

// OpenRGateForTest opens the Option R approval gate for a test using the owner role.
// The reset closes it again before the next test.
func OpenRGateForTest(t *testing.T, owner *store.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := owner.Pool.Exec(ctx, `SELECT outbox.outbox_r_gate_set(true, 'test fixture, not an owner acceptance', 'owner_cli')`); err != nil {
		t.Fatalf("open R gate: %v", err)
	}
}

func replicaExec(t *testing.T, st *store.Store, q string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, q); err != nil {
		t.Fatalf("%v (%s)", err, q)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
