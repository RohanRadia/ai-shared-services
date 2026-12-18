package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/waid"
)

// BUI-28 r15: the corpus Sent-folder scan (the last ClassAEligibleIdentity
// source) runs once, in its own short transaction, under its own 5 s budget.
// If only that scan times out while the caller's context is alive the answer
// is (false, prior_contact_unknown): no prior contact, never an upgrade.
// Fake example.invalid handles only.

// r15Lock holds an ACCESS EXCLUSIVE lock on table in an admin transaction, so
// any query that reads it blocks (a deliberately slow corpus scan). The
// returned func releases it.
func r15Lock(t *testing.T, admin *store.Store, table string) func() {
	t.Helper()
	ctx := context.Background()
	tx, err := admin.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE "+pgx.Identifier{table}.Sanitize()+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	done := false
	release := func() {
		if !done {
			done = true
			_ = tx.Rollback(ctx)
		}
	}
	t.Cleanup(release)
	return release
}

// r15NoOpenTx asserts the role's pool holds no connection and that no
// session of that role is left idle in a transaction.
func r15NoOpenTx(t *testing.T, admin, st *store.Store, role string) {
	t.Helper()
	// A connection whose query was cancelled is destroyed by the pool
	// asynchronously, so allow it a moment to go.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var n int
		if err := admin.Pool.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE usename = $1 AND datname = current_database() AND state LIKE 'idle in transaction%'`, role).Scan(&n); err != nil {
			t.Fatal(err)
		}
		acq := st.Pool.Stat().AcquiredConns()
		if n == 0 && acq == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the scan: %d connections still acquired, %d %s sessions idle in a transaction", acq, n, role)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBUI28R15_DefaultBudgetIsFiveSeconds(t *testing.T) {
	if got := store.CorpusScanBudgetForTest(); got != 5*time.Second {
		t.Fatalf("default corpus scan budget = %v, want 5s", got)
	}
	restore := store.SetCorpusScanBudget(time.Millisecond)
	if got := store.CorpusScanBudgetForTest(); got != time.Millisecond {
		t.Fatalf("set budget = %v", got)
	}
	restore()
	if got := store.CorpusScanBudgetForTest(); got != 5*time.Second {
		t.Fatalf("restored budget = %v, want 5s", got)
	}
}

func TestBUI28R15_SlowCorpusScanIsPriorContactUnknown(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	ctx := context.Background()
	defer store.SetCorpusScanBudget(300 * time.Millisecond)()

	t.Run("email_scan_blocked_times_out", func(t *testing.T) {
		release := r15Lock(t, admin, "email_locations") // only the corpus email scan reads it
		start := time.Now()
		ok, reason := mcp.ClassAEligibleIdentity(ctx, "email", "new-person@example.invalid")
		took := time.Since(start)
		release()
		if ok || reason != store.ClassAPriorContactUnknown {
			t.Fatalf("got (%v, %q), want (false, %q)", ok, reason, store.ClassAPriorContactUnknown)
		}
		if took > 3*time.Second {
			t.Fatalf("took %v with a 300ms budget", took)
		}
		r15NoOpenTx(t, admin, mcp, "context_mcp")
		// The pool is usable afterwards and the same lookup answers normally.
		if ok, reason := mcp.ClassAEligibleIdentity(ctx, "email", "new-person@example.invalid"); ok || reason != store.ClassAUnknown {
			t.Fatalf("after release: (%v, %q), want (false, %q)", ok, reason, store.ClassAUnknown)
		}
	})

	t.Run("whatsapp_scan_blocked_times_out", func(t *testing.T) {
		release := r15Lock(t, admin, "documents") // the WhatsApp corpus scan reads documents
		ok, reason := mcp.ClassAEligibleIdentity(ctx, waid.KindJID, "15550100501@s.whatsapp.net")
		release()
		if ok || reason != store.ClassAPriorContactUnknown {
			t.Fatalf("got (%v, %q), want (false, %q)", ok, reason, store.ClassAPriorContactUnknown)
		}
		r15NoOpenTx(t, admin, mcp, "context_mcp")
	})

	t.Run("caller_deadline_during_scan_is_lookup_failed", func(t *testing.T) {
		defer store.SetCorpusScanBudget(5 * time.Second)()
		release := r15Lock(t, admin, "email_locations")
		cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		ok, reason := mcp.ClassAEligibleIdentity(cctx, "email", "new-person@example.invalid")
		release()
		if ok || reason != store.ClassALookupFailed {
			t.Fatalf("got (%v, %q), want (false, %q)", ok, reason, store.ClassALookupFailed)
		}
		r15NoOpenTx(t, admin, mcp, "context_mcp")
	})

	t.Run("caller_cancelled_is_lookup_failed", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if ok, reason := mcp.ClassAEligibleIdentity(cctx, "email", "new-person@example.invalid"); ok || reason != store.ClassALookupFailed {
			t.Fatalf("got (%v, %q), want (false, %q)", ok, reason, store.ClassALookupFailed)
		}
	})
}

func TestBUI28R15_TinyBudget(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	owner := testutil.OpenRole(t, "context_owner", 2)
	disp := testutil.OpenRole(t, "context_dispatcher", 2)
	ctx := context.Background()

	const (
		emailConfirmed = "r15-confirmed@example.invalid"
		emailOutbox    = "r15-outbox@example.invalid"
		emailCard      = "r15-card@example.invalid"
		emailCorpus    = "r15-corpus@example.invalid"
		emailNew       = "r15-new@example.invalid"
		waCorpus       = "100000000503@lid"
	)
	var pid uuid.UUID
	if err := admin.Pool.QueryRow(ctx, `INSERT INTO people (display_name) VALUES ('fixture') RETURNING id`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `
		INSERT INTO identities (person_id, kind, value, source, confirmed, owner_confirmed_at)
		VALUES ($1, 'email', $2, 'test', true, now())`, pid, emailConfirmed); err != nil {
		t.Fatal(err)
	}
	// Contact card.
	var raw uuid.UUID
	if err := admin.Pool.QueryRow(ctx, `
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('contacts', 'r15-card', '{}', 'r15-card', now(), 'done') RETURNING id`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	cardMeta, _ := json.Marshal(map[string]any{"emails": []string{emailCard}})
	if _, err := admin.Pool.Exec(ctx, `
		INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, metadata)
		VALUES ($1, 'contacts', 'r15-card', 'contact', 'card', 'card', now(), $2)`, raw, cardMeta); err != nil {
		t.Fatal(err)
	}
	// Sent-folder email (corpus only).
	if err := admin.Pool.QueryRow(ctx, `
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('email', 'mid:r15-sent', '{}', 'r15-sent', now(), 'done') RETURNING id`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	sentMeta, _ := json.Marshal(map[string]any{"mailbox": "Sent Messages", "to": []map[string]string{{"email": emailCorpus}}})
	if _, err := admin.Pool.Exec(ctx, `
		INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, metadata)
		VALUES ($1, 'email', 'mid:r15-sent', 'email', 't', 'b', $2, $3)`, raw, time.Now().Add(-24*time.Hour), sentMeta); err != nil {
		t.Fatal(err)
	}
	addLoc(t, admin, raw, "Sent Messages", sp("sent"), 1, 15001, false)
	// From-me 1:1 WhatsApp message (corpus only).
	if err := admin.Pool.QueryRow(ctx, `
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('whatsapp', $1, '{}', $1, now(), 'done') RETURNING id`, waCorpus+"/m1").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	waMeta, _ := json.Marshal(map[string]any{"chat_jid": waCorpus, "from_me": true, "is_group": false})
	if _, err := admin.Pool.Exec(ctx, `
		INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, metadata)
		VALUES ($1, 'whatsapp', $2, 'message', 'wa', 'hi', $3, $4)`, raw, waCorpus+"/m1", time.Now().Add(-24*time.Hour), waMeta); err != nil {
		t.Fatal(err)
	}
	// A sent outbox row (outbox_sent_to).
	if _, err := owner.ClassAGateSet(ctx, true, "owner_cli", "r15_test"); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.ControlEnable(ctx, "email", "owner_cli", "r15_test"); err != nil {
		t.Fatal(err)
	}
	disp.SetClassAEligibility(r9AllowAllElig{})
	target, _ := json.Marshal(map[string]any{"to": []string{emailOutbox}})
	payload, _ := json.Marshal(map[string]any{"subject": "s", "body": "b"})
	d, err := mcp.CreateDraft(ctx, "grokbot-drafter", "r15-ob", "email", "email_new", "A", target, payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := testutil.ApproveTokenForTest(t, mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("approve outbox fixture: %+v %v", r, err)
	}
	row, err := disp.OutboxClaim(ctx, "email", "<r15-ob@example.invalid>", 5*time.Minute)
	if err != nil || row.Code != "ok" {
		t.Fatalf("claim outbox fixture: %+v %v", row, err)
	}
	if err := disp.MarkSent(ctx, row.ID, "<r15-ob@example.invalid>"); err != nil {
		t.Fatal(err)
	}

	// A normal budget: every source answers as before, the corpus included.
	for _, tc := range []struct {
		kind, value string
		ok          bool
		reason      string
	}{
		{"email", emailConfirmed, true, store.ClassAOwnerConfirmed},
		{"email", emailOutbox, true, store.ClassAOutboundHistory},
		{"email", emailCard, true, store.ClassAEmailInContacts},
		{"email", emailCorpus, true, store.ClassAOutboundHistory},
		{waid.KindLID, waCorpus, true, store.ClassAOutboundHistory},
		{"email", emailNew, false, store.ClassAUnknown},
	} {
		if ok, reason := mcp.ClassAEligibleIdentity(ctx, tc.kind, tc.value); ok != tc.ok || reason != tc.reason {
			t.Fatalf("normal budget %s: (%v, %q), want (%v, %q)", tc.value, ok, reason, tc.ok, tc.reason)
		}
	}

	// A tiny budget: the scan always times out. Earlier positives are unchanged;
	// a corpus-only contact and a new address are prior_contact_unknown.
	restore := store.SetCorpusScanBudget(time.Nanosecond)
	defer restore()
	for _, tc := range []struct {
		kind, value string
		ok          bool
		reason      string
	}{
		{"email", emailConfirmed, true, store.ClassAOwnerConfirmed},
		{"email", emailOutbox, true, store.ClassAOutboundHistory},
		{"email", emailCard, true, store.ClassAEmailInContacts},
		{"email", emailCorpus, false, store.ClassAPriorContactUnknown},
		{waid.KindLID, waCorpus, false, store.ClassAPriorContactUnknown},
		{"email", emailNew, false, store.ClassAPriorContactUnknown},
	} {
		start := time.Now()
		ok, reason := mcp.ClassAEligibleIdentity(ctx, tc.kind, tc.value)
		if ok != tc.ok || reason != tc.reason {
			t.Fatalf("tiny budget %s: (%v, %q), want (%v, %q)", tc.value, ok, reason, tc.ok, tc.reason)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Fatalf("tiny budget %s took %v", tc.value, took)
		}
	}
	r15NoOpenTx(t, admin, mcp, "context_mcp")
	restore()
	if ok, reason := mcp.ClassAEligibleIdentity(ctx, "email", emailCorpus); !ok || reason != store.ClassAOutboundHistory {
		t.Fatalf("after restore: (%v, %q), want (true, %q)", ok, reason, store.ClassAOutboundHistory)
	}
}
