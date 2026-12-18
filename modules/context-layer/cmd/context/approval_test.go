package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/agentbox"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/wadispatch"
	"github.com/example-org/ai-context-layer/migrations"
)

const approvalOrigin = "https://approvals.example.invalid"

func cleanProbe() agentbox.Probe {
	return agentbox.Probe{
		Environ: func() []string { return []string{"PATH=/usr/bin"} },
		User:    func() string { return "owner" },
		Home:    func() string { return "/Users/owner" },
		Exists:  func(string) bool { return false },
	}
}

func approvalDeps(t *testing.T, tty bool, input string, probe agentbox.Probe) (approvePasskeyDeps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var term, out bytes.Buffer
	opened := 0
	return approvePasskeyDeps{
		Open: func(context.Context) (*store.Store, error) {
			opened++
			return testutil.OpenRole(t, "context_owner", 2), nil
		},
		Console: enableConsole{In: strings.NewReader(input), Out: &term, IsTTY: func() bool { return tty }, Code: func() (string, error) { return "K7M2QX", nil }},
		Probe:   probe,
		Cfg:     config.Config{ApprovalRPID: "approvals.example.invalid", ApprovalOrigin: approvalOrigin},
		Out:     &out,
	}, &term, &out
}

var enrolFlags = []string{"enrol", "--approver=Context Owner", "--i-have-owner-yes"}

// AC18 (M5): the enrolment command refuses on a machine agents drive, with no terminal, with
// no approver or yes flag, and on a wrong typed challenge, and in every case mints nothing.
func TestApprovePasskeyEnrolRefusals(t *testing.T) {
	adm := testutil.Store(t)
	count := func() int {
		var n int
		if err := adm.Pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox.enrolment_tokens`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	agent := cleanProbe()
	agent.User = func() string { return "box" }
	cases := []struct {
		name  string
		args  []string
		tty   bool
		input string
		probe agentbox.Probe
		want  string
	}{
		{"agent box user", enrolFlags, true, "x\n", agent, "agents drive"},
		{"agent box env", enrolFlags, true, "x\n", func() agentbox.Probe {
			p := cleanProbe()
			p.Environ = func() []string { return []string{"CLAUDECODE=1"} }
			return p
		}(), "agents drive"},
		{"agent box workspace", enrolFlags, true, "x\n", func() agentbox.Probe {
			p := cleanProbe()
			p.Exists = func(s string) bool { return s == "/workspace" }
			return p
		}(), "agents drive"},
		{"no terminal", enrolFlags, false, "enrol K7M2QX x\n", cleanProbe(), "interactive terminal"},
		{"no approver", []string{"enrol", "--i-have-owner-yes"}, true, "", cleanProbe(), "--approver"},
		{"no yes flag", []string{"enrol", "--approver=the owner"}, true, "", cleanProbe(), "--i-have-owner-yes"},
		{"bad count", append(append([]string{}, enrolFlags...), "--count=3"), true, "", cleanProbe(), "--count"},
		{"wrong challenge", enrolFlags, true, "enrol WRONG deadbeef\n", cleanProbe(), "challenge did not match"},
	}
	for _, c := range cases {
		d, _, out := approvalDeps(t, c.tty, c.input, c.probe)
		err := runApprovePasskey(context.Background(), c.args, d)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v (want %q)", c.name, err, c.want)
		}
		if out.Len() != 0 {
			t.Errorf("%s: wrote to stdout: %s", c.name, out.String())
		}
	}
	if n := count(); n != 0 {
		t.Fatalf("%d tokens minted by refused runs", n)
	}
	// Revoke has the same bar.
	agentRevoke := []string{"revoke", "--id=00000000-0000-4000-8000-000000000001", "--reason=lost_device", "--approver=the owner", "--i-have-owner-yes"}
	d, _, _ := approvalDeps(t, true, "", agent)
	if err := runApprovePasskey(context.Background(), agentRevoke, d); err == nil || !strings.Contains(err.Error(), "agents drive") {
		t.Errorf("revoke on the agent box: %v", err)
	}
}

// AC18: a real run prints the URL (token in the fragment) and the code on the terminal only,
// never to stdout, the logs or the database in clear, and the origin is the configured one.
func TestApprovePasskeyEnrolPrintsTheURLAndCodeOnTheTerminalOnly(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	adm := testutil.Store(t)
	// The challenge needs the audit tip; the test reads it the way the command does.
	tip := tipPrefix(t)
	d, term, out := approvalDeps(t, true, "enrol K7M2QX "+tip+"\n", cleanProbe())
	if err := runApprovePasskey(context.Background(), enrolFlags, d); err != nil {
		t.Fatal(err)
	}
	shown := term.String()
	if !strings.Contains(shown, approvalOrigin+"/enrol#") || !strings.Contains(shown, "YOUR PHONE") {
		t.Fatalf("terminal output:\n%s", shown)
	}
	fragment := shown[strings.Index(shown, "/enrol#")+len("/enrol#"):]
	token := strings.Fields(fragment)[0]
	codeLine := shown[strings.Index(shown, "type this code")+0:]
	_ = codeLine
	if !strings.Contains(shown, "code on the phone page:  ") {
		t.Fatalf("no code shown:\n%s", shown)
	}
	code := strings.Fields(shown[strings.Index(shown, "phone page:")+len("phone page:"):])[0]
	if len(code) != 9 || code[4] != '-' {
		t.Fatalf("code %q", code)
	}
	if out.Len() != 0 {
		t.Errorf("stdout carries something: %q", out.String())
	}
	for _, secret := range []string{token, code, strings.ReplaceAll(code, "-", "")} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("a secret reached the logs")
		}
	}
	var stored int
	_ = adm.Pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox.enrolment_tokens WHERE token_hash <> $1`, token).Scan(&stored)
	var needs bool
	var uses int
	if err := adm.Pool.QueryRow(context.Background(), `SELECT needs_assertion, max_uses FROM outbox.enrolment_tokens`).Scan(&needs, &uses); err != nil {
		t.Fatal(err)
	}
	if needs || uses != 2 {
		t.Fatalf("needs_assertion %v max_uses %d", needs, uses)
	}
	var clear int
	_ = adm.Pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox.enrolment_tokens WHERE token_hash = $1 OR code_hash = $1`, token).Scan(&clear)
	if clear != 0 {
		t.Fatal("the token is stored in clear")
	}
}

// AC2 wiring: the self-chat surface is nil unless SELFCHAT_APPROVAL_ENABLED is on; the
// default config has it off, and so has the approval service and R.
func TestSelfChatSurfaceIsOffByDefault(t *testing.T) {
	var db wadispatch.SelfChatDB = &store.Store{}
	if selfChatDB(false, db) != nil {
		t.Fatal("self-chat surface wired while disabled")
	}
	if selfChatDB(true, db) == nil {
		t.Fatal("self-chat surface missing while enabled")
	}
	for _, k := range []string{"SELFCHAT_APPROVAL_ENABLED", "APPROVAL_P_ENABLED", "APPROVAL_R_ENABLED", "APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY", "APPROVAL_ORIGIN", "APPROVAL_RP_ID", "APPROVAL_EXTRA_ORIGINS"} {
		t.Setenv(k, "")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SelfChatApproval || cfg.ApprovalP || cfg.ApprovalREnabled || cfg.ApprovalRVerifiedBy != "" || cfg.ApprovalOrigin != "" {
		t.Fatalf("a default is on: %+v", cfg)
	}
}

// AC7: the daily job fails and logs approval.orphan when an approval row has no matching
// request, and approval.notice.stale for a notice that is stuck; both are fixed messages with counts.
func TestApprovalOrphanCheckFailsAndLogs(t *testing.T) {
	adm := testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	logs := testutil.CaptureLogs(t)
	if err := approvalOrphanCheck(context.Background(), ret); err != nil {
		t.Fatalf("clean database: %v", err)
	}
	// An approval row with no matching request, written around the foreign keys.
	tx, err := adm.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`,
		`INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, evidence_type, auth_method, approval_channel, hold_until)
		 VALUES (gen_random_uuid(), gen_random_uuid(), repeat('a',64), repeat('b',64), repeat('c',64), 'R', 'card_tap', 'grok_app_link', now())`,
	} {
		if _, err := tx.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	err = approvalOrphanCheck(context.Background(), ret)
	if err == nil {
		t.Fatal("an orphan approval passed the check")
	}
	if !logs.Has(t, approvalOrphanMsg) {
		t.Fatalf("no %s line: %s", approvalOrphanMsg, logs.String())
	}
	for _, l := range logs.Lines(t) {
		if l["msg"] == approvalOrphanMsg {
			if l["approval_without_request"].(float64) != 1 {
				t.Errorf("counts %v", l)
			}
			b, _ := json.Marshal(l)
			if strings.Contains(string(b), "@") {
				t.Errorf("identifier in %s", b)
			}
		}
	}
}

// MS-10c: the notice mailer is not nested under P. R alone opens the context_approval pool and
// starts the mailer. Round 88: a selectable R (flag plus verified_by) also serves the R HTTP
// routes with P off; both flags off starts nothing.
func TestApprovalPlanMailerIsIndependentOfP(t *testing.T) {
	for _, c := range []struct {
		name           string
		p, r           bool
		vb             string
		db, p2, r2, ml bool
	}{
		{"both off", false, false, "", false, false, false, false},
		{"P only", true, false, "", true, true, false, false},
		{"R only", false, true, "vb fixture", true, false, true, true},
		{"R flag, no verified_by", false, true, "", true, false, false, true},
		{"both on", true, true, "vb fixture", true, true, true, true},
	} {
		got := planApproval(config.Config{ApprovalP: c.p, ApprovalREnabled: c.r, ApprovalRVerifiedBy: c.vb})
		if got.OpenDB != c.db || got.ServeP != c.p2 || got.ServeR != c.r2 || got.Mailer != c.ml {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
}

// t336u: APPROVAL_NOTICE_ENABLED defaults on, can be turned off without disabling the R card
// gate, and planApproval still starts the mailer goroutine whenever R is on (Tick no-ops).
func TestApprovalNoticeEnabledIsIndependentOfRCard(t *testing.T) {
	for _, k := range []string{"APPROVAL_P_ENABLED", "APPROVAL_R_ENABLED", "APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY", "APPROVAL_NOTICE_ENABLED"} {
		t.Setenv(k, "")
	}
	cfg, err := config.Load()
	if err != nil || !cfg.ApprovalNoticeEnabled || cfg.ApprovalREnabled {
		t.Fatalf("default notice/R: notice=%v r=%v err=%v", cfg.ApprovalNoticeEnabled, cfg.ApprovalREnabled, err)
	}
	t.Setenv("APPROVAL_NOTICE_ENABLED", "false")
	t.Setenv("APPROVAL_R_ENABLED", "true")
	t.Setenv("APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY", "vb fixture")
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ApprovalNoticeEnabled {
		t.Fatal("APPROVAL_NOTICE_ENABLED=false was not honoured")
	}
	if !cfg.ApprovalREnabled || cfg.ApprovalRVerifiedBy != "vb fixture" {
		t.Fatal("turning the notice flag off changed the R card gate")
	}
	got := planApproval(cfg)
	if !got.OpenDB || !got.ServeR || !got.Mailer || got.ServeP {
		t.Fatalf("R card plan with notice off: %+v", got)
	}
	m := newNoticeMailer(cfg, nil)
	if m == nil {
		t.Fatal("mailer")
	}
}

// Round 88: approval-serve attaches the database and the R configuration whenever the store is
// open, not only when P is on. P off and R selectable serves /r/* and /static/* and keeps /a/*
// and /enrol* at 503; P off and R off is 503 everywhere but /healthz; P on and R off keeps /r/*
// at 503 (r_not_enabled).
func TestApprovalServeRHTTPWithPOff(t *testing.T) {
	testutil.Store(t)
	ctx := context.Background()
	st, err := store.OpenReady(ctx, roleURL(t, "context_approval"), store.ApprovalPoolMaxConns, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := config.Config{ApprovalRPID: "approvals.example.invalid", ApprovalOrigin: approvalOrigin}
	get := func(h http.Handler, method, path string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"nonce":"x"}`))
		r.Header.Set("Origin", approvalOrigin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	type want struct{ r, rTap, static, a, enrol int }
	for _, c := range []struct {
		name string
		p, r bool
		vb   string
		want want
	}{
		{"P off, R on", false, true, "vb fixture", want{r: 404, rTap: 404, static: 200, a: 503, enrol: 503}},
		{"P off, R off", false, false, "", want{r: 503, rTap: 503, static: 503, a: 503, enrol: 503}},
		{"P off, R flag no verified_by", false, true, "", want{r: 503, rTap: 503, static: 503, a: 503, enrol: 503}},
		{"P on, R off", true, false, "", want{r: 503, rTap: 503, static: 200, a: 404, enrol: 200}},
	} {
		cfg := base
		cfg.ApprovalP, cfg.ApprovalREnabled, cfg.ApprovalRVerifiedBy = c.p, c.r, c.vb
		plan := planApproval(cfg)
		srv, err := approvalServer(cfg, plan, st)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if srv.DB == nil || srv.R.Enabled != c.r || srv.Enabled != c.p {
			t.Errorf("%s: server not wired: %+v", c.name, srv.R)
		}
		h := srv.Handler()
		if got := get(h, "GET", "/healthz"); got != 200 {
			t.Errorf("%s: /healthz %d", c.name, got)
		}
		got := want{
			r: get(h, "GET", "/r/unknown"), rTap: get(h, "POST", "/r/unknown/tap"),
			static: get(h, "GET", "/static/style.css"), a: get(h, "GET", "/a/unknown"), enrol: get(h, "GET", "/enrol"),
		}
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
	// R on with P off but no valid origin: R HTTP stays unserved (the mailer is separate).
	cfg := config.Config{ApprovalREnabled: true, ApprovalRVerifiedBy: "vb fixture"}
	srv, err := approvalServer(cfg, planApproval(cfg), st)
	if err != nil {
		t.Fatal(err)
	}
	if got := get(srv.Handler(), "GET", "/r/unknown"); got != 503 {
		t.Errorf("R with no origin configured: %d, want 503", got)
	}
}

// R65 must-fix: approval-serve as context_approval must become ready without any privilege on
// schema_migrations. migrations.Ensure (the migrator-aware path) fails 42501 for this role, which
// previously looped as "database not ready" and kept :8080 unbound; store.OpenReady (SELECT 1)
// succeeds. No GRANT on schema_migrations is added.
func TestApprovalServeReadyWithoutSchemaMigrations(t *testing.T) {
	testutil.Store(t)
	ctx := context.Background()
	st, err := store.OpenReady(ctx, roleURL(t, "context_approval"), store.ApprovalPoolMaxConns, 0)
	if err != nil {
		t.Fatalf("OpenReady as context_approval: %v", err)
	}
	defer st.Close()
	var can bool
	if err := st.Pool.QueryRow(ctx, `SELECT has_table_privilege('context_approval', 'schema_migrations', 'SELECT')`).Scan(&can); err != nil {
		t.Fatal(err)
	}
	if can {
		t.Fatal("context_approval must not be granted SELECT on schema_migrations")
	}
	if err := migrations.Ensure(ctx, st.Pool); !migrations.IsPrivilege(err) {
		t.Fatalf("Ensure as context_approval = %v, want 42501 (the path approval-serve must not use)", err)
	}
	// An SQL error (here a failed login, 28P01) is returned at once, never looped on.
	start := time.Now()
	bad := strings.Replace(roleURL(t, "context_approval"), "context_approval:context_approval@", "context_approval:wrong@", 1)
	if _, err := store.OpenReady(ctx, bad, 1, time.Minute); err == nil {
		t.Fatal("a wrong password must fail")
	}
	if time.Since(start) > 20*time.Second {
		t.Fatal("the ready path retried a non-connection error")
	}
	src, _ := os.ReadFile("approval.go")
	if strings.Contains(string(src), "openStoreAt(") || strings.Contains(string(src), "migrations.Ensure") {
		t.Fatal("approval-serve must not use openStoreAt / migrations.Ensure")
	}
}
