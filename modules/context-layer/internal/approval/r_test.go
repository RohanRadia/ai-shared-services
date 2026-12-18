package approval_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Option R tests (AC12). R is INERT in every default; these tests open its gates by hand to
// exercise the limits. Nothing is sent: the dispatcher claims a row and marks it, no
// provider exists. The risk-acceptance string is a test fixture, not the owner's.

const fixtureAcceptance = "test fixture, not an owner acceptance"

func (e *env) openR() {
	e.t.Helper()
	e.srv.R = approval.RConfig{Enabled: true, VerifiedBy: fixtureAcceptance}
	e.req.R = e.srv.R
	if _, err := e.owner.RGateSet(bg(), true, fixtureAcceptance, "owner_cli"); err != nil {
		e.t.Fatal(err)
	}
	e.openGate()
	e.enableChannel("email")
	// These R tests cover the post-send notice as built (036-055). Migration 059 (BUI-28 M4)
	// seeds the policy as not required; the not-required claim is covered in
	// internal/outboxfit/bui28_m4_test.go.
	testutil.RequireNoticeForTest(e.t, e.admin)
}

func (e *env) rRequest(body string) (store.OutboxDraft, link, error) {
	e.t.Helper()
	d := e.draftEmail("A", body)
	l, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R")
	if err != nil {
		return d, link{}, err
	}
	u := strings.SplitN(l.URL, "#", 2)
	path := strings.TrimPrefix(u[0], origin)
	return d, link{id: l.RequestID, nonce: u[1], path: path, l: l}, nil
}

func (e *env) tap(l link, nonce string) (int, string) {
	w := e.do("POST", l.path+"/tap", map[string]any{"nonce": nonce})
	return w.Code, errCode(w)
}

// R is selectable only with the flag AND a non-empty r_risk_acceptance_verified_by; with
// either missing every R path refuses, in Go and in the database.
func TestR_RefusesWhileTheAcceptanceIsEmpty(t *testing.T) {
	e := newEnv(t)
	e.enableChannel("email")
	e.openGate()
	d := e.draftEmail("A", complaintBody)
	for _, cfg := range []approval.RConfig{
		{}, {Enabled: true}, {Enabled: true, VerifiedBy: "   "}, {VerifiedBy: "someone"},
	} {
		e.req.R = cfg
		if _, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R"); err == nil || err.(*approval.RefusedError).Code != approval.CodeREnabled {
			t.Errorf("R selectable with %+v: %v", cfg, err)
		}
		e.srv.R = cfg
		for _, c := range []struct{ m, p string }{{"GET", "/r/abc"}, {"POST", "/r/abc/tap"}} {
			if w := e.do(c.m, c.p, map[string]any{"nonce": "x"}); w.Code != 503 || errCode(w) != approval.CodeREnabled {
				t.Errorf("%s %s with %+v: %d", c.m, c.p, cfg, w.Code)
			}
		}
	}
	// The database refuses too: the gate is closed and cannot be opened without verified_by,
	// or by anyone but the owner.
	e.req.R = approval.RConfig{Enabled: true, VerifiedBy: fixtureAcceptance}
	if _, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R"); err == nil || err.(*approval.RefusedError).Code != "r_not_enabled" {
		t.Errorf("closed R gate at create: %v", err)
	}
	for _, vb := range []string{"", " ", "ab"} {
		if _, err := e.owner.RGateSet(bg(), true, vb, "owner_cli"); err == nil {
			t.Errorf("R gate opened with verified_by %q", vb)
		}
	}
	for _, st := range []*store.Store{e.mcp, e.dispatch, e.approval, e.retention} {
		if _, err := st.RGateSet(bg(), true, fixtureAcceptance, "x"); err == nil {
			t.Error("a non-owner role opened the R gate")
		}
	}
	if g, _ := e.owner.RGateGet(bg()); g.Enabled {
		t.Fatal("the R gate is open")
	}
	// Seeded closed by the migration and by the test reset.
	if e.count(`SELECT count(*) FROM outbox.approval_method_gates WHERE enabled`) != 0 {
		t.Fatal("the gate row is enabled")
	}
	// The Go defaults select nothing.
	if (approval.RConfig{}).Selectable() {
		t.Fatal("the zero config selects R")
	}
}

// AC12: class A only. Class B+ is refused on the R path, at request and in SQL.
func TestR_ClassBIsRefused(t *testing.T) {
	e := newEnv(t)
	e.openR()
	d := e.draftEmail("B", complaintBody)
	if _, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R"); err == nil || err.(*approval.RefusedError).Code != "class_a_only" {
		t.Fatalf("class B on R: %v", err)
	}
	// Around the Go layer: the SQL function refuses.
	r, err := e.mcp.ApprovalRequestCreate(bg(), d.ID, "grokbot-drafter", e.canonHash(d), approval.NonceHash(make([]byte, 32)), strings.Repeat("d", 64), "R", 15*time.Minute)
	if err != nil || r.OK || r.Code != "class_a_only" {
		t.Fatalf("SQL: %+v %v", r, err)
	}
}

// The full R path: card in full, tap, 120-second hold, claim after the hold, notice queued,
// audit evidence R / card_tap.
func TestR_HoldNoticeAndAudit(t *testing.T) {
	e := newEnv(t)
	e.openR()
	body := longComplaint()
	d, l, err := e.rRequest(body)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	// The card carries the same canonical draft in full.
	w := e.do("GET", l.path, nil)
	var card struct {
		OK     bool
		Hash   string
		Fields []approval.Field
	}
	_ = json.Unmarshal(w.Body.Bytes(), &card)
	var got string
	for _, f := range card.Fields {
		if f.Name == "body" {
			got = f.Value
		}
	}
	if w.Code != 200 || got != body || card.Hash != e.canonHash(d) {
		t.Fatalf("card %d: body %d bytes (want %d), hash ok=%v", w.Code, len(got), len(body), card.Hash == e.canonHash(d))
	}
	// A P request's token is not an R card, and an R token is not a P page.
	if w := e.do("GET", "/a/"+strings.TrimPrefix(l.path, "/r/"), nil); w.Code != 404 {
		t.Errorf("R token on the P page: %d", w.Code)
	}
	// Wrong nonce.
	if c, _ := e.tap(l, "AAAA"); c != 403 {
		t.Errorf("tap with a bad nonce: %d", c)
	}
	if c, cd := e.tap(l, l.nonce); c != 200 {
		t.Fatalf("tap: %d %s", c, cd)
	}
	if e.state(d.ID) != "approved" {
		t.Fatalf("state %s", e.state(d.ID))
	}
	var path, by string
	var hold time.Time
	_ = e.admin.Pool.QueryRow(bg(), `SELECT i.approval_path, i.approved_by, a.hold_until FROM outbox.items i JOIN outbox.approvals a ON a.draft_id = i.id WHERE i.id = $1::uuid`, d.ID).Scan(&path, &by, &hold)
	if path != "owner_card" || by != "card_tap" {
		t.Fatalf("path %s by %s", path, by)
	}
	if secs := time.Until(hold).Seconds(); secs < -30 || secs > 5 {
		t.Fatalf("hold is %.0f s, want ~0 (BUI-33 / 067)", secs)
	}
	// A second tap on the same request fails (one-shot).
	if c, _ := e.tap(l, l.nonce); c == 200 {
		t.Error("a second tap succeeded")
	}
	// When a row carries a future hold_until (e.g. migrate_hook), nothing is claimable before it elapses.
	e.replica(`UPDATE outbox.approvals SET hold_until = now() + interval '10 seconds' WHERE draft_id = '` + d.ID + `'::uuid`)
	for i := 0; i < 2; i++ {
		c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-0000005"+string(rune('0'+i))+"@example.invalid", 5*time.Minute)
		if err != nil || c.Code != "none" {
			t.Fatalf("claim during the hold: %+v %v", c, err)
		}
	}
	// No role can shorten the hold: the column is immutable, even for a superuser session.
	if _, err := e.admin.Pool.Exec(bg(), `UPDATE outbox.approvals SET hold_until = now() WHERE draft_id = $1::uuid`, d.ID); err == nil {
		t.Fatal("hold_until was updated")
	}
	for _, st := range []*store.Store{e.mcp, e.dispatch, e.approval, e.retention} {
		if _, err := st.Pool.Exec(bg(), `UPDATE outbox.approvals SET hold_until = now()`); err == nil {
			t.Fatal("a role updated hold_until")
		}
	}
	// The hold elapses (the test moves the clock by editing the row as a superuser with
	// triggers off, which no runtime role can do).
	e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second', approved_at = now() - interval '3 minutes' WHERE draft_id = '` + d.ID + `'::uuid`)
	c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000060@example.invalid", 5*time.Minute)
	if err != nil || c.Code != "ok" || c.ID != d.ID {
		t.Fatalf("claim after the hold: %+v %v", c, err)
	}
	// The notice was queued in the same transaction, without an address or a body.
	ns, err := e.approval.NoticePending(bg(), 10)
	if err != nil || len(ns) != 1 || ns[0].DraftID != d.ID || ns[0].HashPrefix != e.canonHashSQL(d)[:8] {
		t.Fatalf("notices %+v %v", ns, err)
	}
	var cols string
	_ = e.admin.Pool.QueryRow(bg(), `SELECT string_agg(column_name, ',') FROM information_schema.columns WHERE table_schema = 'outbox' AND table_name = 'send_notices'`).Scan(&cols)
	if strings.Contains(cols, "body") || strings.Contains(cols, "address") || strings.Contains(cols, "recipient") {
		t.Errorf("send_notices columns: %s", cols)
	}
	evs := e.auditEvents(d.ID)
	for _, name := range []string{"approval_requested", "approved", "approval_consumed"} {
		m := eventOf(evs, name)
		if m == nil || m["evidence"] != "R" || m["method"] != "card_tap" || m["approval_channel"] != "grok_app_link" || m["jti"] == nil {
			t.Errorf("%s: %v", name, m)
		}
	}
	if eventOf(evs, "approved")["hold"] == nil {
		t.Error("the hold is not in the approved event")
	}
	if c2, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000061@example.invalid", 5*time.Minute); c2.Code != "none" {
		t.Errorf("second claim: %+v", c2)
	}
	if ok, _ := e.approval.NoticeMarkUnconfirmed(bg(), ns[0].ID); !ok {
		t.Error("notice not marked")
	}
	// The retention checks are clean.
	if o, _ := e.retention.ApprovalOrphans(bg()); sum(o) != 0 {
		t.Errorf("orphans %v", o)
	}
}

func sum(m map[string]int64) int64 {
	var n int64
	for _, v := range m {
		n += v
	}
	return n
}

func (e *env) canonHashSQL(d store.OutboxDraft) string { return d.ContentSHA256 }

// A cancel during the hold voids the approval: nothing is sent.
func TestR_CancelDuringTheHoldVoidsIt(t *testing.T) {
	e := newEnv(t)
	e.openR()
	d, l, err := e.rRequest(complaintBody)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := e.tap(l, l.nonce); c != 200 {
		t.Fatal("tap")
	}
	if r, err := e.mcp.CancelDraft(bg(), d.ID, "grokbot-drafter"); err != nil || !r.OK {
		t.Fatalf("cancel: %+v %v", r, err)
	}
	e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + d.ID + `'::uuid`)
	if c, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000070@example.invalid", 5*time.Minute); c.Code != "none" {
		t.Fatalf("claim of a cancelled draft: %+v", c)
	}
	if e.count(`SELECT count(*) FROM outbox.send_notices`) != 0 {
		t.Fatal("a notice for nothing")
	}
}

// At most five R sends per Europe/London calendar day; the sixth request is refused.
func TestR_DailyCap(t *testing.T) {
	e := newEnv(t)
	e.openR()
	for i := 0; i < 5; i++ {
		d, l, err := e.rRequest(complaintBody + strings.Repeat("x", i+1))
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if c, cd := e.tap(l, l.nonce); c != 200 {
			t.Fatalf("tap %d: %d %s", i, c, cd)
		}
		e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + d.ID + `'::uuid`)
		c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-0000008"+string(rune('0'+i))+"@example.invalid", 5*time.Minute)
		if err != nil || c.Code != "ok" {
			t.Fatalf("claim %d: %+v %v", i, c, err)
		}
		if err := e.dispatch.MarkSent(bg(), c.ID, ""); err != nil {
			t.Fatal(err)
		}
		// The mailer's step: a queued notice would block the next R claim (038).
		ns, _ := e.approval.NoticePending(bg(), 10)
		for _, n := range ns {
			if ok, err := e.approval.NoticeMarkUnconfirmed(bg(), n.ID); err != nil || !ok {
				t.Fatalf("mark notice: %v %v", ok, err)
			}
		}
	}
	if _, _, err := e.rRequest("a sixth complaint"); err == nil || err.(*approval.RefusedError).Code != "r_daily_cap" {
		t.Fatalf("sixth request: %v", err)
	}
	// Yesterday's sends do not count: move them out of today (Europe/London).
	e.replica(`UPDATE outbox.approval_requests SET created_at = created_at - interval '3 days', expires_at = expires_at - interval '3 days'`,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '3 days', consumed_at = consumed_at - interval '3 days'`)
	if _, _, err := e.rRequest("a sixth complaint, next day"); err != nil {
		t.Fatalf("next day: %v", err)
	}
}

// AC5/AC12: the kill switch, the R gate and the class A gate are re-checked at the end of
// the hold (claim), and a notice that cannot be queued stops the send.
func TestR_RechecksAtHoldExpiryAndNeedsItsNotice(t *testing.T) {
	e := newEnv(t)
	e.openR()
	tapped := func(body string) (store.OutboxDraft, link) {
		d, l, err := e.rRequest(body)
		if err != nil {
			t.Fatal(err)
		}
		if c, cd := e.tap(l, l.nonce); c != 200 {
			t.Fatalf("tap %d %s", c, cd)
		}
		e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + d.ID + `'::uuid`)
		return d, l
	}
	// Kill switch.
	d, _ := tapped("one")
	if _, err := e.owner.ControlDisable(bg(), "email", "owner_cli", "test_off"); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000091@example.invalid", 5*time.Minute); c.Code != "channel_disabled" || e.state(d.ID) != "approved" {
		t.Fatalf("kill switch: %+v %s", c, e.state(d.ID))
	}
	e.enableChannel("email")
	// R gate closed at claim.
	if _, err := e.owner.RGateSet(bg(), false, "", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000092@example.invalid", 5*time.Minute); c.Code != "r_not_enabled" || e.state(d.ID) != "cancelled" {
		t.Fatalf("R gate at claim: %+v %s", c, e.state(d.ID))
	}
	if _, err := e.owner.RGateSet(bg(), true, fixtureAcceptance, "owner_cli"); err != nil {
		t.Fatal(err)
	}
	// Class A gate closed at claim.
	d2, _ := tapped("two")
	if _, err := e.owner.ClassAGateSet(bg(), false, "owner_cli", "test_close"); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000093@example.invalid", 5*time.Minute); c.Code != "class_a_gate_closed" || e.state(d2.ID) != "cancelled" {
		t.Fatalf("class A gate at claim: %+v", c)
	}
	e.openGate()
	// Eligibility at claim (MS-03 AC13 half, unchanged).
	d3, _ := tapped("three")
	e.dispatch.SetClassAEligibility(noneEligible{})
	if c, _ := e.dispatch.OutboxClaim(bg(), "email", "mid-00000094@example.invalid", 5*time.Minute); c.Code != "class_a_not_eligible" {
		t.Fatalf("eligibility at claim: %+v", c)
	}
	e.dispatch.SetClassAEligibility(allEligible{})
	_ = d3
	// A notice that cannot be queued: the claim fails and nothing is sent.
	d4, _ := tapped("four")
	e.replica(`INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix) VALUES ('` + d4.ID + `'::uuid, 'email', 'abcdef01')`)
	// Since 038 a queued notice blocks the claim before anything is consumed (notice_unsent);
	// a claim that cannot queue its own notice still cannot succeed.
	if c, err := e.dispatch.OutboxClaim(bg(), "email", "mid-00000095@example.invalid", 5*time.Minute); err == nil && c.Code == "ok" {
		t.Fatal("the claim succeeded without queuing its notice")
	}
	if e.state(d4.ID) != "approved" {
		t.Fatalf("state %s", e.state(d4.ID))
	}
	// A notice stuck in the queue raises the stale alert count.
	e.replica(`UPDATE outbox.send_notices SET queued_at = now() - interval '1 hour'`)
	if n, _ := e.retention.NoticeBacklog(bg()); n < 1 {
		t.Fatalf("backlog %d", n)
	}
	// A notice for a row that was refused after the notice was queued says so (item_state).
	ns, _ := e.approval.NoticePending(bg(), 10)
	refused := false
	for _, n := range ns {
		refused = refused || n.ItemState == "failed"
	}
	if !refused {
		t.Errorf("no notice shows a refused row: %+v", ns)
	}
}

// R and P write only through the approval-service role.
func TestR_OnlyTheApprovalServiceCanTap(t *testing.T) {
	e := newEnv(t)
	e.openR()
	d, l, err := e.rRequest(complaintBody)
	if err != nil {
		t.Fatal(err)
	}
	nn, _ := approval.DecodeNonce(l.nonce)
	for name, st := range map[string]*store.Store{"mcp": e.mcp, "dispatcher": e.dispatch, "retention": e.retention, "owner": e.owner} {
		if r, err := st.ApproveCardTap(bg(), l.id, approval.NonceHash(nn), e.canonHash(d)); err == nil && r.OK {
			t.Errorf("%s tapped", name)
		}
	}
	if e.state(d.ID) != "draft" {
		t.Fatal("moved")
	}
	// A P approval is not an R approval and the reverse.
	r, _ := e.approval.ApprovePasskey(bg(), l.id, approval.NonceHash(nn), e.canonHash(d), []byte("x"), 1)
	if r.OK || r.Code != "wrong_method" && r.Code != "credential_unknown" {
		t.Errorf("passkey on an R request: %+v", r)
	}
}
