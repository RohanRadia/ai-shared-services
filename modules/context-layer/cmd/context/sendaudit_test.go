package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

type fakeTips struct{ tip *store.AuditTip }

func (f fakeTips) Record(context.Context) (store.AuditTip, error) {
	if f.tip == nil {
		return store.AuditTip{}, nil
	}
	return *f.tip, nil
}

func (f fakeTips) Last(context.Context) (*store.AuditTip, error) { return f.tip, nil }

func seedAudit(t *testing.T, admin *store.Store, mcp *store.Store) {
	t.Helper()
	ctx := context.Background()
	for _, k := range []string{"a", "b", "c"} {
		d, err := mcp.CreateDraft(ctx, "grokbot-drafter", k, "email", "email_new", "A",
			json.RawMessage(`{"to":"MARKER-ADDR@example.invalid"}`), json.RawMessage(`{"text":"MARKER-BODY"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mcp.CancelDraft(ctx, d.ID, "grokbot-drafter"); err != nil {
			t.Fatal(err)
		}
	}
}

// AC8: the daily housekeeping step logs one send.audit.tip line (id, row hash,
// row count) and nothing from any draft. The anchor is seeded by migration 025,
// so even the first run is anchored.
func TestSendAuditHousekeepingLogsTipLine(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ret := testutil.OpenRole(t, "context_retention", 2)
	seedAudit(t, admin, mcp)
	logs := captureSlog(t)
	if err := sendAuditHousekeeping(context.Background(), ret, dbTipSource{ret}); err != nil {
		t.Fatalf("housekeeping: %v", err)
	}
	out := logs.String()
	if strings.Count(out, "send.audit.tip") != 1 || !strings.Contains(out, "last_id=6") || !strings.Contains(out, "rows=6") || !strings.Contains(out, "row_hash=") || !strings.Contains(out, "anchored=true") {
		t.Fatalf("tip line missing or malformed:\n%s", out)
	}
	for _, bad := range []string{"MARKER", "example.invalid", "@", "anchored=false"} {
		if strings.Contains(out, bad) {
			t.Fatalf("log contains %q:\n%s", bad, out)
		}
	}
	// The recorded tip anchors the next run.
	logs.Reset()
	if err := sendAuditHousekeeping(context.Background(), ret, dbTipSource{ret}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if !strings.Contains(logs.String(), "anchored=true") {
		t.Fatalf("anchored flag:\n%s", logs.String())
	}
}

// SA-RPT-27 R51-F3: a missing anchor row is a failure that trips every channel,
// logs send.audit.chain_broken and writes no tip line. It never "re-anchors".
func TestSendAuditMissingAnchorFailsAndTrips(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ret := testutil.OpenRole(t, "context_retention", 2)
	owner := testutil.OpenRole(t, "context_owner", 2)
	ctx := context.Background()
	for _, ch := range []string{"whatsapp", "email"} {
		if _, err := owner.ControlEnable(ctx, ch, "owner_example", "planned_enable"); err != nil {
			t.Fatal(err)
		}
	}
	seedAudit(t, admin, mcp)
	tx, _ := admin.Pool.Begin(ctx)
	_, _ = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	if _, err := tx.Exec(ctx, `DELETE FROM send_audit.tip_anchor`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	err := sendAuditHousekeeping(ctx, ret, dbTipSource{ret})
	if err == nil || !strings.Contains(err.Error(), "anchor_missing") {
		t.Fatalf("want anchor_missing, got %v", err)
	}
	if !strings.Contains(logs.String(), "send.audit.chain_broken") || strings.Contains(logs.String(), "send.audit.tip") {
		t.Fatalf("logs:\n%s", logs.String())
	}
	for _, ch := range []string{"whatsapp", "email"} {
		c, _ := ret.ControlGet(ctx, ch)
		if c.Enabled || c.TrippedCode != store.TripChainVerifyFail {
			t.Fatalf("%s not tripped: %+v", ch, c)
		}
	}
	// A source that has no anchor at all (nil) is treated the same way.
	logs.Reset()
	if err := sendAuditHousekeeping(ctx, ret, fakeTips{nil}); err == nil || !strings.Contains(err.Error(), "anchor_missing") {
		t.Fatalf("nil anchor accepted: %v", err)
	}
}

// Architect 51-r1 S2: the job verifies before it scrubs or purges, so a broken chain
// never gets its bodies scrubbed or its base moved.
func TestSendAuditHousekeepingVerifiesBeforePurge(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	seedAudit(t, admin, mcp)
	// A terminal draft older than 30 days (its body would be scrubbed) and a tampered row.
	tx, _ := admin.Pool.Begin(ctx)
	_, _ = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	_, _ = tx.Exec(ctx, `UPDATE outbox.items SET terminal_at = now() - interval '40 days'`)
	_, _ = tx.Exec(ctx, `UPDATE send_audit.events SET detail = '{"code": "forged"}' WHERE id = 2`)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	err := sendAuditHousekeeping(ctx, ret, dbTipSource{ret})
	if err == nil || !strings.Contains(err.Error(), "modified_row") {
		t.Fatalf("want modified_row, got %v", err)
	}
	var scrubbed int
	_ = admin.Pool.QueryRow(ctx, `SELECT count(*) FROM outbox.items WHERE bodies_purged_at IS NOT NULL`).Scan(&scrubbed)
	if scrubbed != 0 || strings.Contains(logs.String(), "send audit housekeeping") {
		t.Fatalf("housekeeping scrubbed (%d) after a failed verify:\n%s", scrubbed, logs.String())
	}
}

// Architect 51-r1 S2: an earlier retention error does not skip the chain check.
func TestRetentionJobStillVerifiesWhenAnEarlierStepFails(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ret := testutil.OpenRole(t, "context_retention", 2)
	seedAudit(t, admin, mcp)
	logs := captureSlog(t)
	err := retentionJob(context.Background(), ret, map[string]int{"no-such-source": 30}, time.Now().UTC(), dbTipSource{ret})
	if err == nil {
		t.Fatal("expected the retention step to fail")
	}
	if !strings.Contains(logs.String(), "send.audit.tip") {
		t.Fatalf("the send-audit step was skipped after an earlier error:\n%s", logs.String())
	}
}

// AC3 / C-09: a deleted tail against the logged tip fails the job, logs
// send.audit.chain_broken (codes only) and trips every channel.
func TestSendAuditHousekeepingTripsOnDeletedTail(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ret := testutil.OpenRole(t, "context_retention", 2)
	owner := testutil.OpenRole(t, "context_owner", 2)
	ctx := context.Background()
	for _, ch := range []string{"whatsapp", "email"} {
		if _, err := owner.ControlEnable(ctx, ch, "owner_example", "planned_enable"); err != nil {
			t.Fatal(err)
		}
	}
	seedAudit(t, admin, mcp)
	res, _ := ret.AuditVerify(ctx, nil)
	tip := res.Tip
	tx, _ := admin.Pool.Begin(ctx)
	_, _ = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	if _, err := tx.Exec(ctx, `DELETE FROM send_audit.events WHERE id = (SELECT max(id) FROM send_audit.events)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	err := sendAuditHousekeeping(ctx, ret, fakeTips{&tip})
	if err == nil || !strings.Contains(err.Error(), "tail_truncated") {
		t.Fatalf("expected a tail_truncated failure, got %v", err)
	}
	if !strings.Contains(logs.String(), "send.audit.chain_broken") || strings.Contains(logs.String(), "send.audit.tip") {
		t.Fatalf("logs:\n%s", logs.String())
	}
	for _, ch := range []string{"whatsapp", "email"} {
		c, _ := ret.ControlGet(ctx, ch)
		if c.Enabled || c.TrippedCode != store.TripChainVerifyFail {
			t.Fatalf("%s not tripped: %+v", ch, c)
		}
	}
}

// The owner command validates its inputs before it touches the database.
func TestOutboxControlCommandRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	for _, args := range [][]string{
		nil, {"enable"}, {"enable", "--channel=sms", "--reason=x"}, {"enable", "--channel=email"},
		{"enable", "--channel=email", "--reason=Bad Reason"}, {"frobnicate", "--channel=email"},
	} {
		if err := cmdOutboxControl(ctx, args); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
}

func deleteTail(t *testing.T, admin *store.Store) {
	t.Helper()
	ctx := context.Background()
	tx, _ := admin.Pool.Begin(ctx)
	_, _ = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	if _, err := tx.Exec(ctx, `DELETE FROM send_audit.events WHERE id = (SELECT max(id) FROM send_audit.events)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// AC8 / FF-MS-05: the production source (dbTipSource) reads the previously
// recorded tip back, so a tail deleted between two daily runs is detected with
// no network and no fake.
func TestSendAuditTipReadBackDetectsDeletedTail(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	seedAudit(t, admin, mcp)
	src := dbTipSource{ret}

	logs := captureSlog(t)
	if err := sendAuditHousekeeping(ctx, ret, src); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if !strings.Contains(logs.String(), "anchored=true") || strings.Contains(logs.String(), "anchored=false") {
		t.Fatalf("first run should be anchored on the seeded genesis tip:\n%s", logs.String())
	}
	tip, err := ret.AuditTipGet(ctx)
	if err != nil || tip == nil || tip.LastID != 6 || tip.Rows != 6 {
		t.Fatalf("recorded tip = %+v, %v", tip, err)
	}

	// Second run, nothing changed, new rows appended: anchored and OK, tip moves.
	d, _ := mcp.CreateDraft(ctx, "grokbot-drafter", "late", "email", "email_new", "A",
		json.RawMessage(`{"to":"x@example.invalid"}`), json.RawMessage(`{"text":"y"}`), nil)
	_, _ = mcp.CancelDraft(ctx, d.ID, "grokbot-drafter")
	logs.Reset()
	if err := sendAuditHousekeeping(ctx, ret, src); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if !strings.Contains(logs.String(), "anchored=true") {
		t.Fatalf("second run should be anchored:\n%s", logs.String())
	}
	if tip, _ = ret.AuditTipGet(ctx); tip.LastID != 8 {
		t.Fatalf("tip did not advance: %+v", tip)
	}

	// Someone deletes the tail. The next run fails against the recorded tip and
	// does not walk the anchor back.
	deleteTail(t, admin)
	logs.Reset()
	err = sendAuditHousekeeping(ctx, ret, src)
	if err == nil || !strings.Contains(err.Error(), "tail_truncated") {
		t.Fatalf("want tail_truncated, got %v", err)
	}
	if !strings.Contains(logs.String(), "send.audit.chain_broken") || strings.Contains(logs.String(), "send.audit.tip") {
		t.Fatalf("logs:\n%s", logs.String())
	}
	if tip, _ = ret.AuditTipGet(ctx); tip.LastID != 8 {
		t.Fatalf("anchor changed after a failed verify: %+v", tip)
	}
}

// The anchor is argument-less, only moves forward through its function, and
// no login role can touch the table.
func TestSendAuditTipAnchorIsClosedToLoginRoles(t *testing.T) {
	testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	if _, err := ret.Pool.Exec(ctx, `SELECT outbox.outbox_tip_record(5, repeat('a', 64), 5)`); err == nil {
		t.Fatal("a caller-supplied tip was accepted")
	}
	for _, role := range []string{"context_retention", "context_mcp", "context_writer", "context_owner"} {
		st := testutil.OpenRole(t, role, 2)
		for _, q := range []string{`UPDATE send_audit.tip_anchor SET tip_id = 0`, `DELETE FROM send_audit.tip_anchor`, `TRUNCATE send_audit.tip_anchor`} {
			if _, err := st.Pool.Exec(ctx, q); err == nil {
				t.Errorf("%s ran %q", role, q)
			}
		}
	}
	for _, role := range []string{"context_mcp", "context_writer", "context_processor", "context_notes", "context_owner", "context_dispatcher"} {
		st := testutil.OpenRole(t, role, 2)
		if _, err := st.AuditTipGet(ctx); err == nil {
			t.Errorf("%s read the tip", role)
		}
		if _, err := st.AuditTipRecord(ctx); err == nil {
			t.Errorf("%s recorded a tip", role)
		}
	}
}
