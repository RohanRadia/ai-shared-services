package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/noticeto"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

const (
	tVerifiedBy = "Engineering Lead chat t220u, 30 Nov 2026 20:36 Europe/London"
	tActor      = "builder_r64_t220u"
	// tOwner is the fake From / SMTP login (mailfake authenticates it); tTo is the allowlisted
	// notice recipient (Round 80), which must not equal From any more.
	tOwner  = "owner-notice@example.invalid"
	tTo     = noticeto.Address
	tICloud = "owner@example.com"
	tHost   = "smtp.example.invalid"
	tPass   = "fake-notice-password"
	tEHLO   = "[203.0.113.10]"
)

func roleURL(t *testing.T, user, pass string) string {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		base = "postgres://context:context@127.0.0.1:5432/context?sslmode=disable"
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, pass)
	return u.String()
}

type env struct {
	t     *testing.T
	admin *store.Store
	vars  map[string]string
	out   bytes.Buffer
	smtp  *mailfake.SMTPServer
	scfg  smtpsend.Config
	// as overrides the database user per role (default context_r_gate / context_ops).
	as map[Role]string
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, admin: testutil.Store(t), as: map[Role]string{}, vars: map[string]string{
		"OPS_R_GATE_VERIFIED_BY": tVerifiedBy, "OPS_R_GATE_ACTOR": tActor,
		"APPROVAL_NOTICE_TO": tTo, "APPROVAL_NOTICE_FROM": tOwner, "APPROVAL_NOTICE_SMTP_USERNAME": tOwner,
		"APPROVAL_NOTICE_SMTP_PASSWORD": tPass, "SMTP_EHLO": tEHLO,
	}}
	ca, err := mailfake.NewCA(tHost)
	if err != nil {
		t.Fatal(err)
	}
	e.smtp, err = mailfake.StartSMTP(mailfake.SMTPOptions{CA: ca, Username: tOwner, Password: tPass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.smtp.Close)
	e.scfg = smtpsend.Config{Host: tHost, Addr: e.smtp.Addr(), RootCAs: ca.Pool, Timeout: 5 * time.Second}
	return e
}

func (e *env) deps() Deps {
	return Deps{
		Getenv: func(k string) string { return e.vars[k] },
		Open: func(ctx context.Context, role Role) (*store.Store, error) {
			user := map[Role]string{RoleRGate: "context_r_gate", RoleOps: "context_ops"}[role]
			if u, ok := e.as[role]; ok {
				user = u
			}
			return store.OpenReady(ctx, roleURL(e.t, user, user), 1, 0)
		},
		Send: smtpsend.Send, SMTP: e.scfg, Out: &e.out, Now: time.Now,
	}
}

func (e *env) run(args ...string) error {
	e.out.Reset()
	return Run(context.Background(), args, e.deps())
}

func (e *env) count(q string) int {
	e.t.Helper()
	var n int
	if err := e.admin.Pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// The rows a self-test must never create or change.
func (e *env) untouched() string {
	e.t.Helper()
	var s string
	q := `SELECT (SELECT count(*) FROM outbox.items)::text || '/' || (SELECT count(*) FROM outbox.send_notices)::text || '/' ||
	             (SELECT count(*) FROM outbox.approvals)::text || '/' || (SELECT count(*) FROM outbox.approval_requests)::text || '/' ||
	             (SELECT string_agg(gate || ':' || open::text, ',' ORDER BY gate) FROM outbox.policy_gates) || '/' ||
	             (SELECT string_agg(channel || ':' || enabled::text, ',' ORDER BY channel) FROM outbox.control) || '/' ||
	             (SELECT enabled::text FROM outbox.approval_method_gates WHERE method = 'R')`
	if err := e.admin.Pool.QueryRow(context.Background(), q).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

// ADR-0016: r-gate-set opens the gate as context_r_gate with the env literals, prints only
// the four fields, and audits approval_gate with the actor. Class A and channels unchanged.
func TestRGateSetOpensAndPrintsOnlyTheFourFields(t *testing.T) {
	e := newEnv(t)
	classA := e.count(`SELECT count(*) FROM outbox.policy_gates WHERE open`)
	if err := e.run("r-gate-set"); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(e.out.Bytes(), &got); err != nil {
		t.Fatalf("output %q: %v", e.out.String(), err)
	}
	if len(got) != 4 || got["enabled"] != true || got["verified_by"] != tVerifiedBy || got["changed_by"] != tActor || got["changed_at"] == "" {
		t.Fatalf("output = %v", got)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'approval_gate' AND actor = 'builder_r64_t220u' AND detail = '{"method": "R", "open": true}'`); n != 1 {
		t.Fatalf("approval_gate audit rows = %d", n)
	}
	if n := e.count(`SELECT count(*) FROM outbox.policy_gates WHERE open`); n != classA {
		t.Fatal("the class A gate changed")
	}
	if n := e.count(`SELECT count(*) FROM outbox.control WHERE enabled`); n != 0 {
		t.Fatal("a channel was enabled")
	}
	if err := e.run("r-gate-close"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), `"enabled":false`) {
		t.Fatalf("close output %q", e.out.String())
	}
}

func TestRGateSetRefusals(t *testing.T) {
	e := newEnv(t)
	for name, mutate := range map[string]func(){
		"no verified_by":      func() { delete(e.vars, "OPS_R_GATE_VERIFIED_BY") },
		"short verified_by":   func() { e.vars["OPS_R_GATE_VERIFIED_BY"] = "ok" },
		"newline verified_by": func() { e.vars["OPS_R_GATE_VERIFIED_BY"] = "Engineering Lead chat\nt220u" },
		"no actor":            func() { delete(e.vars, "OPS_R_GATE_ACTOR") },
		"bad actor":           func() { e.vars["OPS_R_GATE_ACTOR"] = "Engineering Lead R64" },
		"owner url in env":    func() { e.vars["DATABASE_URL_OWNER"] = "postgres://x" },
		"wrong role":          func() { e.as[RoleRGate] = "context_ops" },
		"owner role":          func() { e.as[RoleRGate] = "context_owner" },
		"retention role":      func() { e.as[RoleRGate] = "context_retention" },
	} {
		e.vars = map[string]string{"OPS_R_GATE_VERIFIED_BY": tVerifiedBy, "OPS_R_GATE_ACTOR": tActor}
		e.as = map[Role]string{}
		mutate()
		if err := e.run("r-gate-set"); err == nil {
			t.Errorf("%s: opened", name)
		}
		if n := e.count(`SELECT count(*) FROM outbox.approval_method_gates WHERE enabled`); n != 0 {
			t.Fatalf("%s: the R gate is open", name)
		}
	}
	for _, args := range [][]string{{}, {"r-gate-set", "--verified-by=x"}, {"r-gate-set", "extra"}, {"--help"}, {"class-a-open"}} {
		if err := e.run(args...); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
}

// ADR-0016 confirmation 1: open fails unless session_user is context_owner, context_r_gate or
// the exact r-gate IAM user shape that is also a member of context_r_gate; verified_by required.
func TestRGateOpenSessionUserAllowlist(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	mk := func(name string, member bool) {
		t.Helper()
		_, _ = e.admin.Pool.Exec(ctx, `DROP ROLE IF EXISTS "`+name+`"`)
		if _, err := e.admin.Pool.Exec(ctx, `CREATE ROLE "`+name+`" LOGIN PASSWORD 'iamtest'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.admin.Pool.Exec(ctx, `GRANT CONNECT ON DATABASE "`+currentDB(t, e)+`" TO "`+name+`"`); err != nil {
			t.Fatal(err)
		}
		if member {
			if _, err := e.admin.Pool.Exec(ctx, `GRANT context_r_gate TO "`+name+`"`); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			_, _ = e.admin.Pool.Exec(context.Background(), `REVOKE ALL ON DATABASE "`+currentDB(t, e)+`" FROM "`+name+`"`)
			_, _ = e.admin.Pool.Exec(context.Background(), `DROP ROLE IF EXISTS "`+name+`"`)
		})
	}
	open := func(user, pass, vb string) error {
		st, err := store.OpenReady(ctx, roleURL(t, user, pass), 1, 0)
		if err != nil {
			t.Fatalf("connect %s: %v", user, err)
		}
		defer st.Close()
		_, err = st.RGateSet(ctx, true, vb, tActor)
		if err == nil {
			_, _ = st.RGateSet(ctx, false, "", tActor)
		}
		return err
	}
	iam := "context-ops-r-gate@test-project-1.iam"
	mk(iam, true)
	mk("context-ops-r-gate@test-project-2.iam", false)
	mk("someone-else@test-project-1.iam", true)
	for _, c := range []struct {
		user, pass, vb string
		ok             bool
	}{
		{"context_r_gate", "context_r_gate", tVerifiedBy, true},
		{"context_owner", "context_owner", tVerifiedBy, true},
		{iam, "iamtest", tVerifiedBy, true},
		{"context_r_gate", "context_r_gate", "", false},
		{"context_r_gate", "context_r_gate", "x\ny", false},
		{"context-ops-r-gate@test-project-2.iam", "iamtest", tVerifiedBy, false}, // right shape, not a member
		{"someone-else@test-project-1.iam", "iamtest", tVerifiedBy, false},       // a member, wrong name
		{"context_retention", "context_retention", tVerifiedBy, false},
		{"context_approval", "context_approval", tVerifiedBy, false},
		{"context_mcp", "context_mcp", tVerifiedBy, false},
		{"context_ops", "context_ops", tVerifiedBy, false},
		{"context_writer", "context_writer", tVerifiedBy, false},
		{"context_dispatcher", "context_dispatcher", tVerifiedBy, false},
	} {
		err := open(c.user, c.pass, c.vb)
		if (err == nil) != c.ok {
			t.Errorf("%s verified_by=%q: err=%v, want ok=%v", c.user, c.vb, err, c.ok)
		}
	}
	// context_r_gate can do nothing else: no class A gate, no channel enable, no table read.
	st, err := store.OpenReady(ctx, roleURL(t, "context_r_gate", "context_r_gate"), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, q := range []string{
		`SELECT count(*) FROM outbox.approval_method_gates`, `SELECT count(*) FROM schema_migrations`,
		`SELECT count(*) FROM documents`, `SELECT * FROM outbox.outbox_notice_selftest_begin('x')`,
		`SELECT outbox.outbox_class_a_gate_set(true, 'x', 'y')`,
	} {
		if _, err := st.Pool.Exec(ctx, q); err == nil {
			t.Errorf("context_r_gate ran %s", q)
		}
	}
}

func currentDB(t *testing.T, e *env) string {
	var db string
	if err := e.admin.Pool.QueryRow(context.Background(), `SELECT current_database()`).Scan(&db); err != nil {
		t.Fatal(err)
	}
	return db
}

// ADR-0016 confirmation: one SMTP send to APPROVAL_NOTICE_TO only, a retry sends nothing, no
// outbox row changes, and the audit has notice_selftest_unconfirmed with codes only (round 75:
// an SMTP 250 is acceptance for submission, not delivery).
func TestNoticeSelftestSendsAtMostOnce(t *testing.T) {
	e := newEnv(t)
	before := e.untouched()
	if err := e.run("notice-selftest"); err != nil {
		t.Fatal(err)
	}
	if out := e.out.String(); !strings.Contains(out, `"delivery":"unconfirmed"`) || !strings.Contains(out, `"code":"smtp_accepted"`) ||
		strings.Contains(out, `"sent":true`) || strings.Contains(out, "delivered") {
		t.Fatalf("output %q", out)
	}
	for i := 0; i < 2; i++ {
		if err := e.run("notice-selftest"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(e.out.String(), "already_attempted") {
			t.Fatalf("retry output %q", e.out.String())
		}
	}
	if n := e.smtp.Data(); n != 1 {
		t.Fatalf("SMTP messages = %d, want 1", n)
	}
	env := e.smtp.Envelopes()
	// MAIL FROM stays the bare From (the login); RCPT TO is the allowlisted To only.
	if len(env) != 1 || env[0].From != tOwner || len(env[0].To) != 1 || env[0].To[0] != tTo {
		t.Fatalf("envelope = %+v", env)
	}
	msg := string(e.smtp.Messages()[0])
	for _, want := range []string{"From: Context Owner <" + tOwner + ">\r\n", "To: " + tTo + "\r\n",
		"Subject: Context layer approval notice self-test\r\n", "\r\n\r\nThis is a one-time self-test"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q", want)
		}
	}
	if strings.Contains(msg, "TEST") || strings.Contains(msg, "X-Context") {
		t.Error("message still carries a TEST marker or the X-Context-Test header")
	}
	if strings.Contains(strings.ToLower(msg), "bcc") || strings.Contains(msg, "Cc:") {
		t.Error("message has a copy header")
	}
	if after := e.untouched(); after != before {
		t.Fatalf("outbox state changed: %s -> %s", before, after)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_claimed'`); n != 1 {
		t.Fatalf("claimed events = %d", n)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_unconfirmed' AND actor = 'ops_notice_selftest'
	                 AND draft_id IS NULL AND channel IS NULL AND detail = '{"code": "smtp_accepted", "result": "unconfirmed"}'`); n != 1 {
		t.Fatalf("unconfirmed events = %d", n)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_sent'`); n != 0 {
		t.Fatalf("sent events = %d, want 0", n)
	}
	if n := e.count(`SELECT count(*) FROM outbox.notice_selftest WHERE state = 'unconfirmed' AND result_code = 'smtp_accepted'`); n != 1 {
		t.Fatal("row is not unconfirmed / smtp_accepted")
	}
	var detail string
	_ = e.admin.Pool.QueryRow(context.Background(), `SELECT string_agg(detail::text || actor, ' ') FROM send_audit.events WHERE event LIKE 'notice_selftest%'`).Scan(&detail)
	if strings.Contains(detail, "@") || strings.Contains(detail, "TEST") {
		t.Fatalf("audit carries an address or text: %s", detail)
	}
}

// A definite SMTP refusal is recorded as failed and still never retried.
func TestNoticeSelftestFailureIsNotRetried(t *testing.T) {
	e := newEnv(t)
	e.vars["APPROVAL_NOTICE_SMTP_PASSWORD"] = "wrong"
	if err := e.run("notice-selftest"); err == nil {
		t.Fatal("a rejected login must fail the job")
	}
	e.vars["APPROVAL_NOTICE_SMTP_PASSWORD"] = tPass
	if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), `"state":"failed"`) {
		t.Fatalf("retry: err=%v out=%q", err, e.out.String())
	}
	if e.smtp.Data() != 0 || e.smtp.AuthTries() != 1 {
		t.Fatalf("data=%d auth tries=%d", e.smtp.Data(), e.smtp.AuthTries())
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_failed' AND detail = '{"code": "auth_failed", "result": "failed"}'`); n != 1 {
		t.Fatalf("failed events = %d", n)
	}
}

// ADR-0016 confirmation: the recipient is APPROVAL_NOTICE_TO only; argv cannot name one; a
// missing or invalid value fails closed before the database is touched and sends nothing.
func TestNoticeSelftestRecipientCannotBeOverridden(t *testing.T) {
	e := newEnv(t)
	base := map[string]string{
		"APPROVAL_NOTICE_TO": tTo, "APPROVAL_NOTICE_FROM": tOwner, "APPROVAL_NOTICE_SMTP_USERNAME": tOwner,
		"APPROVAL_NOTICE_SMTP_PASSWORD": tPass, "SMTP_EHLO": tEHLO,
	}
	for name, c := range map[string]struct {
		k, v string
	}{
		"missing to":     {"APPROVAL_NOTICE_TO", ""},
		"blank to":       {"APPROVAL_NOTICE_TO", "   "},
		"two addresses":  {"APPROVAL_NOTICE_TO", tTo + ",other@example.invalid"},
		"display name":   {"APPROVAL_NOTICE_TO", "Owner <" + tTo + ">"},
		"angle only":     {"APPROVAL_NOTICE_TO", "<" + tTo + ">"},
		"header inject":  {"APPROVAL_NOTICE_TO", tTo + "\r\nBcc: other@example.invalid"},
		"upper case":     {"APPROVAL_NOTICE_TO", strings.ToUpper(tTo)},
		"padded to":      {"APPROVAL_NOTICE_TO", " " + tTo},
		"plus tag":       {"APPROVAL_NOTICE_TO", "owner-alerts+x@example.com"},
		"icloud to":      {"APPROVAL_NOTICE_TO", tICloud},
		"to is from":     {"APPROVAL_NOTICE_TO", tOwner},
		"other to":       {"APPROVAL_NOTICE_TO", "other@example.invalid"},
		"from list":      {"APPROVAL_NOTICE_FROM", tOwner + ",other@example.invalid"},
		"from display":   {"APPROVAL_NOTICE_FROM", "Owner <" + tOwner + ">"},
		"from upper":     {"APPROVAL_NOTICE_FROM", strings.ToUpper(tOwner)},
		"no from":        {"APPROVAL_NOTICE_FROM", ""},
		"user not from":  {"APPROVAL_NOTICE_SMTP_USERNAME", "other@example.invalid"},
		"no user":        {"APPROVAL_NOTICE_SMTP_USERNAME", ""},
		"no password":    {"APPROVAL_NOTICE_SMTP_PASSWORD", ""},
		"owner url set":  {"DATABASE_URL_OWNER", "postgres://x"},
		"owner file set": {"DATABASE_URL_OWNER_FILE", "/x"},
		"no ehlo":        {"SMTP_EHLO", ""},
		"run.app ehlo":   {"SMTP_EHLO", "context-ops.europe-west2.run.app"},
		"apple ehlo":     {"SMTP_EHLO", "smtp.mail.me.com"},
		"bare ip ehlo":   {"SMTP_EHLO", "203.0.113.10"},
		"ipv6 ehlo":      {"SMTP_EHLO", "[IPv6:2001:db8::1]"},
		"private ehlo":   {"SMTP_EHLO", "[10.8.0.2]"},
		"spaced ehlo":    {"SMTP_EHLO", " " + tEHLO},
	} {
		e.vars = map[string]string{}
		for k, v := range base {
			e.vars[k] = v
		}
		e.vars[c.k] = c.v
		if err := e.run("notice-selftest"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	e.vars = base
	for _, args := range [][]string{
		{"notice-selftest", "other@example.invalid"}, {"notice-selftest", "--to=other@example.invalid"},
		{"notice-selftest", "-to", "other@example.invalid"}, {"--to=other@example.invalid", "notice-selftest"},
	} {
		if err := e.run(args...); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
	e.as[RoleOps] = "context_approval"
	if err := e.run("notice-selftest"); err == nil {
		t.Error("ran as context_approval")
	}
	e.as[RoleOps] = "context_r_gate"
	if err := e.run("notice-selftest"); err == nil {
		t.Error("ran as context_r_gate")
	}
	if e.smtp.Connections() != 0 {
		t.Fatalf("SMTP connections = %d, want 0", e.smtp.Connections())
	}
	if n := e.count(`SELECT count(*) FROM outbox.notice_selftest`); n != 0 {
		t.Fatal("a refused run claimed the attempt")
	}
}

// context_ops can do nothing but the two self-test functions.
func TestOpsRoleIsNarrow(t *testing.T) {
	newEnv(t)
	ctx := context.Background()
	st, err := store.OpenReady(ctx, roleURL(t, "context_ops", "context_ops"), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, q := range []string{
		`SELECT count(*) FROM outbox.notice_selftest`, `SELECT count(*) FROM outbox.send_notices`,
		`SELECT count(*) FROM schema_migrations`, `SELECT outbox.outbox_r_gate_set(true, 'abc', 'x')`,
		`SELECT * FROM outbox.outbox_r_gate_get()`, `SELECT * FROM outbox.outbox_notice_pending(1)`,
		`DELETE FROM outbox.notice_selftest`,
	} {
		if _, err := st.Pool.Exec(ctx, q); err == nil {
			t.Errorf("context_ops ran %s", q)
		}
	}
}

// Round 75 (CS101): the exact rendered message. Display name on From only, no [TEST], no
// X-Context-Test, the fixed CRLF body, and the other headers as before.
func TestRenderSelftestHeadersAndBody(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 14, 21, 0, time.UTC)
	raw, err := renderSelftest(selftestConfig{To: noticeto.Address, From: "owner@example.com"}, now)
	if err != nil {
		t.Fatal(err)
	}
	msg := string(raw)
	head, body, ok := strings.Cut(msg, "\r\n\r\n")
	if !ok {
		t.Fatal("no header/body separator")
	}
	lines := strings.Split(head, "\r\n")
	want := []string{
		"From: Context Owner <owner@example.com>",
		"To: owner-alerts@example.com",
		"Subject: Context layer approval notice self-test",
		"Date: Tue, 01 Dec 2026 00:14:21 +0000",
		"", // Message-ID, checked below
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=us-ascii",
		"Content-Transfer-Encoding: 7bit",
	}
	if len(lines) != len(want) {
		t.Fatalf("headers = %q", lines)
	}
	for i, w := range want {
		if w != "" && lines[i] != w {
			t.Errorf("header %d = %q, want %q", i, lines[i], w)
		}
	}
	if !regexp.MustCompile(`^Message-ID: <selftest-[0-9a-f]{32}@example\.com>$`).MatchString(lines[4]) {
		t.Errorf("Message-ID = %q", lines[4])
	}
	wantBody := "This is a one-time self-test of the Context layer approval notice path.\r\n" +
		"\r\n" +
		"No message was sent as you. No draft, approval or claim exists for this test,\r\n" +
		"and the class A gate was not touched. You do not need to do anything.\r\n" +
		"\r\n" +
		"A real notice arrives only after a card-tap (Option R) send. This test cannot\r\n" +
		"be unsent, and the self-test job will not send another.\r\n"
	if body != wantBody {
		t.Errorf("body = %q", body)
	}
	for i := 0; i < len(msg); i++ {
		if msg[i] > 126 || (msg[i] < 32 && msg[i] != '\r' && msg[i] != '\n') {
			t.Fatalf("non us-ascii byte at %d", i)
		}
	}
	if strings.Contains(strings.ReplaceAll(msg, "\r\n", ""), "\n") || strings.Contains(msg, "http") || strings.Contains(msg, "TEST") {
		t.Error("bare LF, URL or TEST marker in the message")
	}
}

// Round 76 (SA-RPT-83): main sets no EHLO name of its own; the self-test EHLOs as exactly
// SMTP_EHLO, the NAT IPv4 address literal, and nothing else.
func TestSelftestEHLOIsTheSMTPEHLOLiteral(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"SelftestEHLO", "run.app", `EHLO: "`, "localhost"} {
		if strings.Contains(string(src), bad) {
			t.Errorf("main.go contains %q", bad)
		}
	}
	e := newEnv(t)
	if err := e.run("notice-selftest"); err != nil {
		t.Fatal(err)
	}
	// net/smtp sends EHLO again after STARTTLS: every name must be the literal.
	got := e.smtp.EHLONames()
	if len(got) == 0 {
		t.Fatal("no EHLO received")
	}
	for _, n := range got {
		if n != tEHLO {
			t.Fatalf("EHLO names = %q, want only %s", got, tEHLO)
		}
	}
}

// Round 80: To is the allowlisted Gmail address; From and the SMTP login stay the iCloud
// address and only have to equal each other. The iCloud address is refused as To.
func TestLoadSelftestGmailToICloudFrom(t *testing.T) {
	vars := map[string]string{
		"APPROVAL_NOTICE_TO": noticeto.Address, "APPROVAL_NOTICE_FROM": tICloud, "APPROVAL_NOTICE_SMTP_USERNAME": tICloud,
		"APPROVAL_NOTICE_SMTP_PASSWORD": tPass, "SMTP_EHLO": tEHLO,
	}
	get := func(k string) string { return vars[k] }
	c, err := loadSelftest(get)
	if err != nil {
		t.Fatal(err)
	}
	if c.To != "owner-alerts@example.com" || c.From != tICloud || c.Creds.Username != tICloud || c.EHLO != tEHLO {
		t.Fatalf("config = %+v", c)
	}
	raw, err := renderSelftest(c, time.Date(2026, 12, 1, 8, 46, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(raw), "\r\n\r\n")
	if !strings.Contains(head, "\r\nTo: owner-alerts@example.com\r\n") || !strings.HasPrefix(head, "From: Context Owner <"+tICloud+">\r\n") {
		t.Fatalf("headers = %q", head)
	}
	vars["APPROVAL_NOTICE_TO"] = tICloud
	if _, err := loadSelftest(get); err == nil {
		t.Fatal("the iCloud address was accepted as To")
	} else if strings.Contains(err.Error(), "@") {
		t.Fatalf("error quotes an address: %v", err)
	}
}
