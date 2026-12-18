package outboxfit

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/waid"
)

const (
	r95SentToSig = "outbox.outbox_sent_to(text, text, integer)"
	r95WALid     = "10000000000000@lid"
	r95Email     = "owner-alerts@example.com"
)

func read051(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/051_outbox_sent_to_processor.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestR95_SentToGrantsAndShape(t *testing.T) {
	e := setup(t)
	allowed := map[string]bool{"context_approval": true, "context_mcp": true, "context_processor": true}
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, r95SentToSig).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has != allowed[role] {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, r95SentToSig, has, allowed[role])
		}
	}
	var pub bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT EXISTS (SELECT 1 FROM pg_proc p, aclexplode(p.proacl) a
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r95SentToSig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute outbox_sent_to: %v %v", pub, err)
	}
	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(read051(t), "")
	for _, bad := range []string{
		"TO PUBLIC",
		"TO context_dispatcher",
		"TO context_retention",
		"TO context_writer",
		"TO context_migrator",
		"GRANT SELECT",
		"GRANT INSERT",
		"GRANT UPDATE",
		"GRANT DELETE",
		"database-url-owner",
	} {
		if strings.Contains(code, bad) {
			t.Errorf("051 contains %q", bad)
		}
	}
	if !strings.Contains(code, "TO context_processor") {
		t.Error("051 must GRANT EXECUTE to context_processor")
	}
}

func TestR95_PostClaimAC13TestHandlesPassAsProcessor(t *testing.T) {
	e := setup(t)

	// Window off: sent_to is still the 90-day sent-row check. No history,
	// so the test handles are false (051 does not change this path).
	var offWA, offMail bool
	if err := e.processor.Pool.QueryRow(ctx(t), `SELECT outbox.outbox_sent_to('whatsapp', $1, 90)`, r95WALid).Scan(&offWA); err != nil {
		t.Fatalf("processor sent_to (window off) whatsapp: %v", err)
	}
	if err := e.processor.Pool.QueryRow(ctx(t), `SELECT outbox.outbox_sent_to('email', $1, 90)`, r95Email).Scan(&offMail); err != nil {
		t.Fatalf("processor sent_to (window off) email: %v", err)
	}
	if offWA || offMail {
		t.Fatalf("window-off sent_to wa=%v mail=%v, want false,false", offWA, offMail)
	}

	testutil.EnforceTestWindow(t, e.admin)
	e.enable(t, "email")
	e.enable(t, "whatsapp")

	// Processor can call sent_to; with the window on, the allowlisted
	// t422u handles are true even with no 90-day sent row.
	var wa, mail, other bool
	if err := e.processor.Pool.QueryRow(ctx(t), `SELECT outbox.outbox_sent_to('whatsapp', $1, 90)`, r95WALid).Scan(&wa); err != nil {
		t.Fatalf("processor sent_to whatsapp: %v", err)
	}
	if err := e.processor.Pool.QueryRow(ctx(t), `SELECT outbox.outbox_sent_to('email', $1, 90)`, r95Email).Scan(&mail); err != nil {
		t.Fatalf("processor sent_to email: %v", err)
	}
	if err := e.processor.Pool.QueryRow(ctx(t), `SELECT outbox.outbox_sent_to('email', 'nobody@example.invalid', 90)`).Scan(&other); err != nil {
		t.Fatalf("processor sent_to other: %v", err)
	}
	if !wa || !mail || other {
		t.Fatalf("sent_to wa=%v mail=%v other=%v, want true,true,false", wa, mail, other)
	}

	// Post-claim AC13 is ClassAEligibleIdentity on the processor pool.
	if ok, why := e.processor.ClassAEligibleIdentity(ctx(t), waid.KindLID, r95WALid); !ok {
		t.Fatalf("processor AC13 whatsapp_lid: not eligible (%s)", why)
	}
	if ok, why := e.processor.ClassAEligibleIdentity(ctx(t), "email", r95Email); !ok {
		t.Fatalf("processor AC13 email: not eligible (%s)", why)
	}
	if ok, why := e.processor.ClassAEligibleIdentity(ctx(t), "email", "nobody@example.invalid"); ok {
		t.Fatalf("processor AC13 random email was eligible (%s)", why)
	}

	// A real OutboxClaim of the preapproved t422u slots, with the processor
	// as the eligibility checker (as the worker does). Hold is expired in
	// SQL so we do not replay 049. Claims must be ok, not class_a_not_eligible.
	ok, reason, err := e.migrator.T422uSlotPreapprove(ctx(t), "context_migrator", r84Verified)
	if err != nil || !ok || reason != "preapproved" {
		t.Fatalf("preapprove: ok=%v reason=%s err=%v", ok, reason, err)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture, not an owner acceptance", "owner_cli"); err != nil {
		t.Fatalf("open R: %v", err)
	}
	e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second', approved_at = now() - interval '3 minutes'`)
	e.dispatcher.SetClassAEligibility(e.processor)

	claimOK := func(channel, mid string) {
		t.Helper()
		row, err := e.dispatcher.OutboxClaim(ctx(t), channel, mid, 5*time.Minute)
		if err != nil {
			t.Fatalf("claim %s: %v", channel, err)
		}
		if row.Code != "ok" || row.ID == "" {
			t.Fatalf("claim %s %+v, want ok for the allowlisted handle (post-claim AC13)", channel, row)
		}
		var state string
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT state FROM outbox.items WHERE id = $1::uuid`, row.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "sending" {
			t.Fatalf("%s state %s, want sending (claimed, not class_a_not_eligible)", channel, state)
		}
	}
	claimOK("email", "<r95-ac13-email@example.invalid>")
	e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed', sent_at = now() WHERE state = 'queued'`)
	claimOK("whatsapp", "<r95-ac13-wa@example.invalid>")
}
