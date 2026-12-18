package outboxfit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Obviously fake sentinels. They must never reach audit detail or a log.
const (
	bodySentinel   = "MARKER-BODY-7f3a hello there"
	targetSentinel = "nobody@example.invalid"
	phoneSentinel  = "+15550100123"
)

type env struct {
	admin      *store.Store
	dispatcher *store.Store
	mcp        *store.Store
	retention  *store.Store
	owner      *store.Store
	writer     *store.Store
	processor  *store.Store
	notes      *store.Store
	migrator   *store.Store
}

func setup(t *testing.T) *env {
	t.Helper()
	admin := testutil.Store(t)
	e := newEnv(t, admin)
	// The token path approves class A only while the owner's gate is open
	// (migration 029, R53-F1). These tests exercise the outbox, not the gate, so
	// it is open from the start; the gate itself is tested in internal/mcp.
	if _, err := e.owner.ClassAGateSet(ctx(t), true, "owner_cli", "test_open"); err != nil {
		t.Fatalf("open class a gate: %v", err)
	}
	return e
}

func newEnv(t *testing.T, admin *store.Store) *env {
	t.Helper()
	dispatcher := testutil.OpenRole(t, "context_dispatcher", 3)
	// MS-03 AC13: a class A email claim re-asks eligibility. These tests exercise
	// the outbox with fake recipients, so the checker says yes; the real checker
	// is tested in internal/identityjoin (ms03_claim_test.go).
	dispatcher.SetClassAEligibility(allEligible{})
	return &env{
		admin:      admin,
		dispatcher: dispatcher,
		mcp:        testutil.OpenRole(t, "context_mcp", 3),
		retention:  testutil.OpenRole(t, "context_retention", 3),
		owner:      testutil.OpenRole(t, "context_owner", 2),
		writer:     testutil.OpenRole(t, "context_writer", 2),
		processor:  testutil.OpenRole(t, "context_processor", 2),
		notes:      testutil.OpenRole(t, "context_notes", 2),
		migrator:   testutil.OpenRole(t, "context_migrator", 2),
	}
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func (e *env) enable(t *testing.T, channel string) {
	t.Helper()
	if _, err := e.owner.ControlEnable(ctx(t), channel, "owner_cli", "test_enable"); err != nil {
		t.Fatalf("enable %s: %v", channel, err)
	}
}

var seq int

// draft creates a class-A draft for a fake recipient. Each call has a fresh
// idempotency key.
func (e *env) draft(t *testing.T, client, channel, kind, class string) store.OutboxDraft {
	t.Helper()
	seq++
	tg := map[string]any{"to": []string{targetSentinel}, "n": seq}
	if channel == "whatsapp" {
		// MS-04: a claimed WhatsApp class A row names its 1:1 chat, and the claim
		// re-asks eligibility of that exact handle (allEligible here).
		tg["chat_jid"] = fmt.Sprintf("4477009%05d@s.whatsapp.net", seq)
	}
	target, _ := json.Marshal(tg)
	payload, _ := json.Marshal(map[string]any{"text": bodySentinel, "n": seq})
	d, err := e.mcp.CreateDraft(ctx(t), client, fmt.Sprintf("key-%d", seq), channel, kind, class, target, payload, nil)
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	return d
}

func (e *env) approve(t *testing.T, d store.OutboxDraft) {
	t.Helper()
	r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver")
	if err != nil || !r.OK {
		t.Fatalf("approve: %+v %v", r, err)
	}
}

// sendOne drives create -> approve -> claim -> sent for one class-A message
// and returns the claimed row.
func (e *env) sendOne(t *testing.T, channel, kind string) store.OutboxClaimRow {
	t.Helper()
	d := e.draft(t, "grokbot-drafter", channel, kind, "A")
	e.approve(t, d)
	seq++
	c, err := e.dispatcher.OutboxClaim(ctx(t), channel, fmt.Sprintf("wa-id-%08d", seq), 5*time.Minute)
	if err != nil || c.Code != "ok" {
		t.Fatalf("claim: %+v %v", c, err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c.ID, ""); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	return c
}

func (e *env) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := e.admin.Pool.Exec(ctx(t), q, args...); err != nil {
		t.Fatalf("exec: %v\n%s", err, q)
	}
}

// replica runs statements as the test superuser with triggers bypassed, to
// simulate tampering (modified rows, deleted tails) and to backdate rows.
func (e *env) replica(t *testing.T, stmts ...string) {
	t.Helper()
	tx, err := e.admin.Pool.Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx(t), `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ctx(t), s); err != nil {
			t.Fatalf("replica exec: %v\n%s", err, s)
		}
	}
	if err := tx.Commit(ctx(t)); err != nil {
		t.Fatal(err)
	}
}

func (e *env) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.admin.Pool.QueryRow(ctx(t), q, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v\n%s", err, q)
	}
	return n
}

func (e *env) state(t *testing.T, id string) string {
	t.Helper()
	var s string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT state FROM outbox.items WHERE id = $1::uuid`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func code(err error) string {
	var oe *store.OutboxError
	if errors.As(err, &oe) {
		return oe.Code
	}
	return ""
}

// preview inserts the approval_preview row bound to a draft, as the test
// superuser (MS-05 will create these; no function does yet) and returns its
// provider id.
func (e *env) preview(t *testing.T, draftID string) string {
	t.Helper()
	seq++
	pid := fmt.Sprintf("3EB0PREVIEW%08d", seq)
	e.exec(t, `INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, payload,
	             content_sha256, provider_id, preview_for, expires_at)
	           SELECT channel, 'approval_preview', 'dispatcher', $2, 'A', '{}', '{}', repeat('a', 64), $2, id, now() + interval '1 hour'
	           FROM outbox.items WHERE id = $1::uuid`, draftID, pid)
	return pid
}

// evidence builds a complete, valid self-chat evidence set for a draft.
func (e *env) evidence(t *testing.T, d store.OutboxDraft, decision string) store.SelfChatEvidence {
	t.Helper()
	seq++
	return store.SelfChatEvidence{
		Decision: decision, HashPrefix: d.ContentSHA256[:4], FromMe: true, InSelfChat: true,
		SenderDevice: 0, BridgeDevice: 12, QuotedPreviewID: e.preview(t, d.ID),
		EvidenceRawItemID: fmt.Sprintf("00000000-0000-4000-8000-%012d", seq), MessageAt: time.Now().Add(time.Second),
	}
}

// claimSending drives create -> approve -> claim and returns the row in `sending`.
func (e *env) claimSending(t *testing.T, channel, kind string) store.OutboxClaimRow {
	t.Helper()
	d := e.draft(t, "grokbot-drafter", channel, kind, "A")
	e.approve(t, d)
	seq++
	c, err := e.dispatcher.OutboxClaim(ctx(t), channel, fmt.Sprintf("wa-id-%08d", seq), 5*time.Minute)
	if err != nil || c.Code != "ok" {
		t.Fatalf("claim: %+v %v", c, err)
	}
	// Age the claim so the per-hour and per-day send caps do not mask what a test checks.
	e.replica(t, `UPDATE outbox.items SET claimed_at = now() - interval '2 days' WHERE id = '`+c.ID+`'`)
	return c
}

// allEligible is the dispatcher's eligibility checker for tests that are not
// about eligibility.
type allEligible struct{}

func (allEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, "test"
}
