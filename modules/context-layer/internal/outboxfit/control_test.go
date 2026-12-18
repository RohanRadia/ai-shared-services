package outboxfit

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/migrations"
)

// AC4 / FF-MS-08: the kill switch is born disabled for both channels.
func TestAC4_ControlDefaultsDisabled(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	for _, ch := range []string{"whatsapp", "email"} {
		c, err := e.mcp.ControlGet(ctx(t), ch)
		if err != nil || c.Enabled || c.Reason != "default_disabled" {
			t.Fatalf("%s: %+v %v", ch, c, err)
		}
	}
	var def string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT column_default FROM information_schema.columns WHERE table_schema = 'outbox' AND table_name = 'control' AND column_name = 'enabled'`).Scan(&def); err != nil || def != "false" {
		t.Fatalf("enabled default = %q, %v", def, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.control`); n != 2 {
		t.Fatalf("control rows = %d", n)
	}
	// Inert by default: a draft can exist but cannot be approved or claimed.
	d := e.draft(t, "grokbot-drafter", "whatsapp", "message", "A")
	r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver")
	if err != nil || r.OK || r.Code != "channel_disabled" {
		t.Fatalf("approve while disabled: %+v %v", r, err)
	}
	r, err = e.dispatcher.ApproveSelfChat(ctx(t), d.ID, d.ContentSHA256, e.evidence(t, d, "YES"))
	if err != nil || r.OK || r.Code != "channel_disabled" {
		t.Fatalf("selfchat approve while disabled: %+v %v", r, err)
	}
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0AAAA00000002", time.Minute)
	if err != nil || c.Code != "channel_disabled" || c.ID != "" {
		t.Fatalf("claim while disabled: %+v %v", c, err)
	}
	if e.state(t, d.ID) != "draft" {
		t.Fatal("state moved")
	}
}

// AC4: enable exists only as an owner-run function (context_owner). No
// other role can run it, and no MCP tool references it.
func TestAC4_OnlyTheOwnerRoleCanEnable(t *testing.T) {
	e := setup(t)
	for name, st := range map[string]*store.Store{"mcp": e.mcp, "dispatcher": e.dispatcher, "writer": e.writer, "processor": e.processor, "notes": e.notes, "migrator": e.migrator, "retention": e.retention} {
		if _, err := st.ControlEnable(ctx(t), "email", "owner_cli", "planned_enable"); err == nil {
			t.Errorf("%s enabled a channel", name)
		}
		if _, err := st.Pool.Exec(ctx(t), `UPDATE outbox.control SET enabled = true`); err == nil {
			t.Errorf("%s updated outbox.control", name)
		}
	}
	if ok, _ := e.mcp.ControlEnabled(ctx(t), "email"); ok {
		t.Fatal("enabled")
	}
	changed, err := e.owner.ControlEnable(ctx(t), "email", "owner_cli", "planned_enable")
	if err != nil || !changed {
		t.Fatalf("owner enable: %v %v", changed, err)
	}
	// Free text is not accepted as a reason or an actor.
	for _, bad := range []string{"has spaces", "a@b.invalid", "", strings.Repeat("a", 41), "Upper"} {
		if _, err := e.owner.ControlEnable(ctx(t), "whatsapp", "owner_cli", bad); err == nil {
			t.Errorf("reason %q accepted", bad)
		}
	}
	if _, err := e.owner.ControlEnable(ctx(t), "sms", "owner_cli", "planned_enable"); err == nil {
		t.Error("unknown channel accepted")
	}
}

// AC4: disable is allowed to the owner and the audit class, and is a no-op when
// already off. The flag and its trip code persist across a restart.
func TestAC4_DisableAndTripsPersistAcrossRestart(t *testing.T) {
	e := setup(t)
	e.enable(t, "whatsapp")
	if changed, err := e.mcp.ControlDisable(ctx(t), "whatsapp", "owner-audit", "owner_disabled"); err != nil || !changed {
		t.Fatalf("mcp disable: %v %v", changed, err)
	}
	if changed, _ := e.retention.ControlDisable(ctx(t), "whatsapp", "owner_cli", "owner_disabled"); changed {
		t.Fatal("second disable reported a change")
	}
	for _, code := range []string{store.TripTemporaryBan, store.TripLoggedOut, store.TripConsecutiveErrors, store.TripAuthFailed, store.TripTLSFailure, store.TripChainVerifyFail} {
		e.enable(t, "whatsapp")
		changed, err := e.dispatcher.ControlTrip(ctx(t), "whatsapp", code)
		if err != nil || !changed {
			t.Fatalf("trip %s: %v %v", code, changed, err)
		}
		// "Restart": a brand-new pool and a re-run of the migrations.
		fresh := testutil.OpenRole(t, "context_dispatcher", 2)
		if err := migrations.Up(ctx(t), e.admin.Pool); err != nil {
			t.Fatal(err)
		}
		c, err := fresh.ControlGet(ctx(t), "whatsapp")
		if err != nil || c.Enabled || c.TrippedCode != code || c.Reason != code {
			t.Fatalf("after restart (%s): %+v %v", code, c, err)
		}
		if on, _ := fresh.ControlEnabled(ctx(t), "whatsapp"); on {
			t.Fatalf("%s: still enabled after restart", code)
		}
		if again, _ := e.dispatcher.ControlTrip(ctx(t), "whatsapp", code); again {
			t.Fatalf("%s: a second trip reported a change", code)
		}
	}
	if _, err := e.dispatcher.ControlTrip(ctx(t), "whatsapp", "something_else"); code(err) != "invalid_trip_code" {
		t.Fatalf("unknown trip code: %v", err)
	}
	// An enabled channel stays enabled across a restart too.
	e.enable(t, "email")
	if err := migrations.Up(ctx(t), e.admin.Pool); err != nil {
		t.Fatal(err)
	}
	if c, err := testutil.OpenRole(t, "context_mcp", 2).ControlGet(ctx(t), "email"); err != nil || !c.Enabled {
		t.Fatal("enabled flag lost across a migration run")
	}
	// Each state change is in the audit trail as a kill_switch event with codes only.
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch'`); n < 12 {
		t.Fatalf("kill_switch events = %d", n)
	}
}

// AC4: three consecutive send errors trip the channel; a confirmed send resets
// the count.
func TestAC4_ThreeConsecutiveErrorsTripAndSuccessResets(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	fail := func(codeStr string) {
		d := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
		e.approve(t, d)
		seq++
		c, err := e.dispatcher.OutboxClaim(ctx(t), "email", fmt.Sprintf("<m-%06d@example.invalid>", seq), time.Minute)
		if err != nil || c.Code != "ok" {
			t.Fatalf("claim: %+v %v", c, err)
		}
		if err := e.dispatcher.MarkFailed(ctx(t), c.ID, codeStr); err != nil {
			t.Fatal(err)
		}
	}
	fail("smtp_4xx")
	fail("smtp_4xx")
	if c, _ := e.mcp.ControlGet(ctx(t), "email"); !c.Enabled || c.ConsecutiveErrors != 2 {
		t.Fatalf("after two errors: %+v", c)
	}
	e.sendOne(t, "email", "email_reply") // success resets
	if c, _ := e.mcp.ControlGet(ctx(t), "email"); !c.Enabled || c.ConsecutiveErrors != 0 {
		t.Fatalf("success did not reset: %+v", c)
	}
	fail("smtp_4xx")
	fail("smtp_4xx")
	if c, _ := e.mcp.ControlGet(ctx(t), "email"); !c.Enabled {
		t.Fatal("tripped after two errors")
	}
	// Five claims are now in the hour; age them so the 5/hour cap does not mask the trip.
	e.exec(t, `UPDATE outbox.items SET claimed_at = now() - interval '3 hours'`)
	fail("smtp_4xx")
	c, _ := e.mcp.ControlGet(ctx(t), "email")
	if c.Enabled || c.TrippedCode != store.TripConsecutiveErrors {
		t.Fatalf("not tripped after three: %+v", c)
	}
	// The other channel is untouched.
	if c, _ := e.mcp.ControlGet(ctx(t), "whatsapp"); c.TrippedCode != "" {
		t.Fatalf("whatsapp tripped: %+v", c)
	}
}

// Fake provider for the kill-between-claim-and-send test: it counts calls, and
// the (future) dispatcher may call it only after the re-check passes.
type fakeProvider struct{ calls int }

func (f *fakeProvider) send() { f.calls++ }

// C-09 / FF-MS-03 shape: enabled is re-checked in the claim and immediately
// before the provider call; a kill between them yields zero provider calls.
func TestAC4_KillBetweenClaimAndSendMakesNoProviderCall(t *testing.T) {
	e := setup(t)
	e.enable(t, "whatsapp")
	d := e.draft(t, "grokbot-drafter", "whatsapp", "message", "A")
	e.approve(t, d)
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0AAAA00000003", time.Minute)
	if err != nil || c.Code != "ok" {
		t.Fatal(c.Code, err)
	}
	if _, err := e.mcp.ControlDisable(ctx(t), "whatsapp", "owner-audit", "owner_disabled"); err != nil {
		t.Fatal(err)
	}
	var p fakeProvider
	if on, _ := e.dispatcher.ControlEnabled(ctx(t), "whatsapp"); on {
		p.send()
	}
	if p.calls != 0 {
		t.Fatalf("provider called %d times after a kill", p.calls)
	}
	// The claimed row is not left to retry: the reaper turns it into unknown.
	e.exec(t, `UPDATE outbox.items SET lease_until = now() - interval '1 second' WHERE id = $1::uuid`, c.ID)
	if n, err := e.dispatcher.ReapStale(ctx(t)); err != nil || n != 1 {
		t.Fatalf("reap: %d %v", n, err)
	}
	if e.state(t, c.ID) != "unknown" {
		t.Fatal("not unknown")
	}
	// A disabled channel claims nothing even with another approved row waiting.
	if got, _ := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0AAAA00000004", time.Minute); got.Code != "channel_disabled" {
		t.Fatalf("claim after kill: %+v", got)
	}
}
