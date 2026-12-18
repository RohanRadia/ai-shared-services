package outboxfit

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

const rehashSQL = `DO $$
DECLARE r record; ph text; pid bigint;
BEGIN
  SELECT base_id, base_hash INTO pid, ph FROM send_audit.chain_base;
  FOR r IN SELECT * FROM send_audit.events ORDER BY id LOOP
    UPDATE send_audit.events e SET prev_hash = ph,
      row_hash = send_audit.row_digest(e.id, ph, e.at, e.draft_id, e.actor, e.actor_class, e.event, e.from_state, e.to_state, e.channel, e.risk_class, e.content_sha256, e.detail)
    WHERE e.id = r.id RETURNING e.row_hash INTO ph;
  END LOOP;
END $$`

// resetChain empties items and audit in the middle of a test (the file lock is
// held by setup, so a second setup would deadlock).
func (e *env) resetChain(t *testing.T) {
	t.Helper()
	e.replica(t, `TRUNCATE outbox.items, outbox.selfchat_evidence, outbox.approvals, outbox.approval_requests, outbox.passkey_credentials, outbox.send_notices`, `TRUNCATE send_audit.events`, `UPDATE send_audit.chain_base SET base_id = 0, base_hash = repeat('0', 64)`,
		`UPDATE send_audit.tip_anchor SET tip_id = 0, tip_hash = repeat('0', 64), row_count = 0`)
}

// seedChain writes a few real transitions: created, approved, claimed, sent.
func (e *env) seedChain(t *testing.T) {
	t.Helper()
	e.enable(t, "email")
	e.sendOne(t, "email", "email_reply")
	d := e.draft(t, "grokbot-drafter", "email", "email_new", "A")
	if _, err := e.mcp.CancelDraft(ctx(t), d.ID, "grokbot-drafter"); err != nil {
		t.Fatal(err)
	}
}

// AC3 / FF-MS-05 / C-07: the verifier detects a modified row, a broken link, a
// deleted middle row and a deleted or replaced tail against the logged tip.
func TestAC3_FFMS05_ChainVerifierDetectsModifiedRowAndDeletedTail(t *testing.T) {
	e := setup(t)
	e.seedChain(t)
	res, err := e.retention.AuditVerify(ctx(t), nil)
	if err != nil || !res.OK || res.Tip.Rows < 6 {
		t.Fatalf("clean chain: %+v %v", res, err)
	}
	tip := res.Tip
	if len(tip.RowHash) != 64 {
		t.Fatalf("tip hash %q", tip.RowHash)
	}
	if res2, _ := e.retention.AuditVerify(ctx(t), &tip); !res2.OK {
		t.Fatalf("clean chain against its own tip: %+v", res2)
	}

	cases := []struct {
		name   string
		tamper string
		expect *store.AuditTip
		reason string
		bad    int64
	}{
		{"modified detail", `UPDATE send_audit.events SET detail = '{"code": "forged"}' WHERE id = 3`, nil, "modified_row", 3},
		{"modified actor", `UPDATE send_audit.events SET actor = 'owner_selfchat' WHERE id = 2`, nil, "modified_row", 2},
		{"broken link", `UPDATE send_audit.events SET prev_hash = repeat('1', 64) WHERE id = 4`, nil, "broken_link", 4},
		{"deleted middle row", `DELETE FROM send_audit.events WHERE id = 3`, nil, "gap", 4},
		{"deleted tail vs logged tip", `DELETE FROM send_audit.events WHERE id = (SELECT max(id) FROM send_audit.events)`, &tip, "tail_truncated", 0},
		{"replaced tail vs logged tip", `DELETE FROM send_audit.events WHERE id = (SELECT max(id) FROM send_audit.events)`, &tip, "tip_mismatch", 0},
	}
	for _, tc := range cases {
		e.resetChain(t)
		e.seedChain(t)
		res, _ := e.retention.AuditVerify(ctx(t), nil)
		if !res.OK {
			t.Fatalf("%s: rebuilt chain not clean: %+v", tc.name, res)
		}
		tip = res.Tip
		bad := tc.bad
		if bad == 0 {
			bad = tip.LastID
		}
		e.replica(t, tc.tamper)
		if tc.reason == "tip_mismatch" {
			// The attacker re-appends a different row so the length matches again.
			e.exec(t, `SELECT send_audit.audit_append(NULL, 'system', 'system', 'kill_switch', NULL, NULL, 'email', NULL, NULL, '{"enabled": false}'::jsonb)`)
		}
		got, err := e.retention.AuditVerify(ctx(t), tc.expect)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.OK || got.Reason != tc.reason || got.BadID == nil || *got.BadID != bad {
			t.Errorf("%s: verify = %+v (bad %v), want reason %s bad %d", tc.name, got, got.BadID, tc.reason, bad)
		}
	}

	// Without the logged tip a deleted tail alone is invisible: that is exactly
	// why the daily tip line goes to a bucket outside the database.
	e.resetChain(t)
	e.seedChain(t)
	res, _ = e.retention.AuditVerify(ctx(t), nil)
	e.replica(t, fmt.Sprintf(`DELETE FROM send_audit.events WHERE id = %d`, res.Tip.LastID))
	if r, _ := e.retention.AuditVerify(ctx(t), nil); !r.OK {
		t.Fatalf("expected a tail-only deletion to pass without a logged tip, got %+v", r)
	}
	if r, _ := e.retention.AuditVerify(ctx(t), &res.Tip); r.OK || r.Reason != "tail_truncated" {
		t.Fatalf("tail deletion not caught against the tip: %+v", r)
	}
}

// The chain is append-only even for the superuser unless a trigger is bypassed
// on purpose; nobody can UPDATE, DELETE or TRUNCATE through normal SQL.
func TestAC3_AuditTableRefusesUpdateDeleteTruncate(t *testing.T) {
	e := setup(t)
	e.seedChain(t)
	for _, q := range []string{
		`UPDATE send_audit.events SET actor = 'x'`, `DELETE FROM send_audit.events`, `TRUNCATE send_audit.events`,
		`UPDATE send_audit.chain_base SET base_id = 99`, `DELETE FROM send_audit.chain_base`,
		`SET LOCAL send_audit.purging = 'on'; DELETE FROM send_audit.events`,
	} {
		if _, err := e.admin.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("%q succeeded", q)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events`); n < 6 {
		t.Fatalf("rows disappeared: %d", n)
	}
	for _, role := range []*store.Store{e.mcp, e.dispatcher, e.retention, e.owner, e.writer, e.processor, e.notes, e.migrator} {
		for _, q := range []string{`UPDATE send_audit.events SET actor = 'x'`, `DELETE FROM send_audit.events`, `TRUNCATE send_audit.events`} {
			if _, err := role.Pool.Exec(ctx(t), q); err == nil {
				t.Errorf("a login role ran %q", q)
			}
		}
	}
}

// Concurrent appenders keep one gapless chain whose order is commit order.
func TestAC3_ConcurrentTransitionsKeepOneValidChain(t *testing.T) {
	e := setup(t)
	before := e.count(t, `SELECT count(*) FROM send_audit.events`) // setup opens the class A gate (one row)
	pool := testutil.OpenRole(t, "context_mcp", 8)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 2; j++ {
				target, _ := json.Marshal(map[string]any{"i": i, "j": j})
				d, err := pool.CreateDraft(ctx(t), fmt.Sprintf("client-%d", i), fmt.Sprintf("c-%d-%d", i, j), "email", "email_new", "A", target, json.RawMessage(`{"text":"x"}`), nil)
				if err != nil {
					t.Errorf("create: %v", err)
					return
				}
				if _, err := pool.CancelDraft(ctx(t), d.ID, fmt.Sprintf("client-%d", i)); err != nil {
					t.Errorf("cancel: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
	res, err := e.retention.AuditVerify(ctx(t), nil)
	if err != nil || !res.OK || res.Tip.Rows != int64(before)+16 || res.Tip.LastID != int64(before)+16 {
		t.Fatalf("concurrent chain: %+v %v", res, err)
	}
}

// AC4 / C-09: the chain-verify failure is itself a trip, and enabling a channel
// is refused while the chain does not verify.
func TestAC4_EnableRefusedWhileChainIsBroken(t *testing.T) {
	e := setup(t)
	e.seedChain(t)
	e.replica(t, `UPDATE send_audit.events SET detail = '{"code": "forged"}' WHERE id = 2`)
	if _, err := e.owner.ControlEnable(ctx(t), "whatsapp", "owner_cli", "planned_enable"); code(err) != "chain_verify_failure" {
		t.Fatalf("enable with a broken chain: %v", err)
	}
	c, _ := e.retention.ControlGet(ctx(t), "whatsapp")
	if c.Enabled {
		t.Fatal("enabled despite a broken chain")
	}
}

// Retention: audit rows older than 400 days are purged, the chain still
// verifies from its new base, and nothing younger is touched.
func TestAC8_AuditPurgeKeepsChainVerifiable(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	for i := 0; i < 3; i++ {
		d := e.draft(t, "grokbot-drafter", "email", "email_new", "A")
		_, _ = e.mcp.CancelDraft(ctx(t), d.ID, "grokbot-drafter")
	}
	var total int
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT count(*) FROM send_audit.events`).Scan(&total)
	e.replica(t,
		`UPDATE send_audit.events SET at = now() - interval '401 days' WHERE id <= 3`,
		`UPDATE send_audit.events SET at = now() - interval '399 days' WHERE id = 4`,
		rehashSQL)
	if r, _ := e.retention.AuditVerify(ctx(t), nil); !r.OK {
		t.Fatalf("backdated chain: %+v", r)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `SELECT send_audit.audit_purge(399)`); err == nil || !strings.Contains(err.Error(), "retention_floor") {
		t.Fatalf("purge below 400 days: %v", err)
	}
	n, err := e.retention.AuditPurge(ctx(t))
	if err != nil || n != 3 {
		t.Fatalf("purged %d, %v", n, err)
	}
	r, err := e.retention.AuditVerify(ctx(t), nil)
	if err != nil || !r.OK || r.Tip.Rows != int64(total-3) {
		t.Fatalf("after purge: %+v %v (rows want %d)", r, err, total-3)
	}
	// A tip logged before the purge (older than the new base) does not alarm.
	old := store.AuditTip{LastID: 2, RowHash: strings.Repeat("0", 64)}
	if r, _ := e.retention.AuditVerify(ctx(t), &old); !r.OK {
		t.Fatalf("purged-away tip raised: %+v", r)
	}
	if n, _ := e.retention.AuditPurge(ctx(t)); n != 0 {
		t.Fatalf("second purge removed %d", n)
	}
	// New events chain from the moved base.
	e.draft(t, "grokbot-drafter", "email", "email_new", "A")
	if r, _ := e.retention.AuditVerify(ctx(t), nil); !r.OK {
		t.Fatalf("append after purge: %+v", r)
	}
}
