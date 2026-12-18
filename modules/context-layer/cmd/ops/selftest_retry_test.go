package main

import (
	"context"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
)

// Round 72 (migration 042): one privileged retry of the notice self-test after a definite
// pre-DATA network failure. These drive the real SQL as the real roles.

const tRetryVerifiedBy = "Engineering Lead chat t220u, 30 Nov 2026 20:36 Europe/London"

func (e *env) storeAs(user string) *store.Store {
	e.t.Helper()
	st, err := store.OpenReady(context.Background(), roleURL(e.t, user, user), 1, 0)
	if err != nil {
		e.t.Fatalf("open %s: %v", user, err)
	}
	e.t.Cleanup(st.Close)
	return st
}

// attempt records one first attempt as context_ops (begin, then finish with result/code).
func (e *env) attempt(result, code string) {
	e.t.Helper()
	ops := e.storeAs("context_ops")
	ok, _, err := ops.NoticeSelftestBegin(context.Background(), SelftestActor)
	if err != nil || !ok {
		e.t.Fatalf("begin: ok=%v err=%v", ok, err)
	}
	if result == "" {
		return
	}
	if moved, err := ops.NoticeSelftestFinish(context.Background(), SelftestActor, result, code); err != nil || !moved {
		e.t.Fatalf("finish: moved=%v err=%v", moved, err)
	}
}

func (e *env) allow(user string) (bool, string) {
	e.t.Helper()
	ok, reason, err := e.storeAs(user).NoticeSelftestAllowOneRetry(context.Background(), "context_migrator", tRetryVerifiedBy)
	if err != nil {
		e.t.Fatalf("allow as %s: %v", user, err)
	}
	return ok, reason
}

func (e *env) selftestRow() string {
	e.t.Helper()
	var s string
	if err := e.admin.Pool.QueryRow(context.Background(), `
		SELECT state || '/' || retry_count || '/' || COALESCE(result_code, '-') || '/' || COALESCE(retry_actor, '-') || '/' ||
		       COALESCE(retry_from_code, '-') || '/' || (retry_verified_by IS NOT NULL)::text || '/' || (retry_allowed_at IS NOT NULL)::text
		FROM outbox.notice_selftest`).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

// failed + smtp_timeout + retry_count 0: the allow succeeds once, begin starts once, and after
// that the self-test is already_attempted for good.
func TestNoticeSelftestRetryAllowedOnce(t *testing.T) {
	e := newEnv(t)
	before := e.untouched()
	e.attempt("failed", "smtp_timeout")

	// Without the allow, a second run still sends nothing.
	if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
		t.Fatalf("no allow: err=%v out=%q", err, e.out.String())
	}
	if ok, reason := e.allow("context_migrator"); !ok || reason != "retry_allowed" {
		t.Fatalf("allow: ok=%v reason=%s", ok, reason)
	}
	if got := e.selftestRow(); got != "retry_pending/1/smtp_timeout/context_migrator/smtp_timeout/true/true" {
		t.Fatalf("row after allow = %s", got)
	}
	if ok, reason := e.allow("context_migrator"); ok || reason != "already_retried" {
		t.Fatalf("second allow: ok=%v reason=%s", ok, reason)
	}
	if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), `"delivery":"unconfirmed"`) {
		t.Fatalf("retry run: err=%v out=%q", err, e.out.String())
	}
	if n := e.smtp.Data(); n != 1 {
		t.Fatalf("SMTP messages = %d, want 1", n)
	}
	for i := 0; i < 2; i++ {
		if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
			t.Fatalf("after retry: err=%v out=%q", err, e.out.String())
		}
	}
	if n := e.smtp.Data(); n != 1 {
		t.Fatalf("SMTP messages = %d, want 1", n)
	}
	if got := e.selftestRow(); got != "unconfirmed/1/smtp_accepted/context_migrator/smtp_timeout/true/true" {
		t.Fatalf("final row = %s", got)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_retry_allowed'
	                 AND actor = 'context_migrator' AND detail = '{"from_code": "smtp_timeout"}'`); n != 1 {
		t.Fatalf("retry_allowed events = %d", n)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_claimed'`); n != 2 {
		t.Fatalf("claimed events = %d, want 2", n)
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_claimed' AND detail = '{"retry": true}'`); n != 1 {
		t.Fatalf("retry claimed events = %d, want 1", n)
	}
	var detail string
	_ = e.admin.Pool.QueryRow(context.Background(), `SELECT string_agg(detail::text, ' ') FROM send_audit.events WHERE event LIKE 'notice_selftest%'`).Scan(&detail)
	if strings.Contains(detail, "@") || strings.Contains(detail, "t220u") {
		t.Fatalf("audit detail carries an address or the verified_by text: %s", detail)
	}
	if after := e.untouched(); after != before {
		t.Fatalf("outbox state changed: %s -> %s", before, after)
	}
}

// The retry fails again: the row is failed with retry_count 1 and begin stays refused.
func TestNoticeSelftestRetryFailsAgainAndStaysClosed(t *testing.T) {
	e := newEnv(t)
	e.attempt("failed", "connection_lost")
	if ok, reason := e.allow("context_migrator"); !ok || reason != "retry_allowed" {
		t.Fatalf("allow: ok=%v reason=%s", ok, reason)
	}
	e.vars["APPROVAL_NOTICE_SMTP_PASSWORD"] = "wrong"
	if err := e.run("notice-selftest"); err == nil {
		t.Fatal("a rejected login must fail the job")
	}
	if got := e.selftestRow(); got != "failed/1/auth_failed/context_migrator/connection_lost/true/true" {
		t.Fatalf("row after failed retry = %s", got)
	}
	e.vars["APPROVAL_NOTICE_SMTP_PASSWORD"] = tPass
	if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
		t.Fatalf("after failed retry: err=%v out=%q", err, e.out.String())
	}
	if ok, reason := e.allow("context_migrator"); ok || reason != "already_retried" {
		t.Fatalf("allow after failed retry: ok=%v reason=%s", ok, reason)
	}
	if e.smtp.Data() != 0 || e.smtp.AuthTries() != 1 {
		t.Fatalf("data=%d auth tries=%d", e.smtp.Data(), e.smtp.AuthTries())
	}
}

// Refusals leave the row exactly as it was.
func TestNoticeSelftestRetryRefusals(t *testing.T) {
	for _, c := range []struct {
		name, result, code, reason string
		begin                      bool
	}{
		{name: "no_row", reason: "no_row"},
		{name: "sending", begin: true, reason: "not_failed"},
		{name: "sent", begin: true, result: "sent", code: "accepted", reason: "not_failed"},
		{name: "unconfirmed", begin: true, result: "unconfirmed", code: "smtp_accepted", reason: "not_failed"},
		{name: "unknown", begin: true, result: "unknown", code: "smtp_timeout", reason: "not_failed"},
		{name: "auth_failed", begin: true, result: "failed", code: "auth_failed", reason: "code_not_retryable"},
		{name: "send_failed", begin: true, result: "failed", code: "send_failed", reason: "code_not_retryable"},
		{name: "tls_failure", begin: true, result: "failed", code: "tls_failure", reason: "code_not_retryable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			if c.begin {
				e.attempt(c.result, c.code)
			}
			var before string
			if c.begin {
				before = e.selftestRow()
			}
			for _, user := range []string{"context_migrator", "context_owner"} {
				if ok, reason := e.allow(user); ok || reason != c.reason {
					t.Fatalf("%s: ok=%v reason=%s, want %s", user, ok, reason, c.reason)
				}
			}
			if c.begin {
				if after := e.selftestRow(); after != before {
					t.Fatalf("row changed: %s -> %s", before, after)
				}
			} else if n := e.count(`SELECT count(*) FROM outbox.notice_selftest`); n != 0 {
				t.Fatalf("allow created %d rows", n)
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_retry_allowed'`); n != 0 {
				t.Fatalf("refusal audited %d retry_allowed events", n)
			}
		})
	}
}

// retry_count already 1 (the row was reopened and is still pending) is already_retried.
func TestNoticeSelftestRetryPendingIsAlreadyRetried(t *testing.T) {
	e := newEnv(t)
	e.attempt("failed", "smtp_timeout")
	if ok, _ := e.allow("context_owner"); !ok {
		t.Fatal("context_owner may allow the retry")
	}
	if ok, reason := e.allow("context_migrator"); ok || reason != "already_retried" {
		t.Fatalf("ok=%v reason=%s", ok, reason)
	}
}

// verified_by is mandatory (3 to 200 characters, no CR/LF); nothing changes on refusal.
func TestNoticeSelftestRetryNeedsVerifiedBy(t *testing.T) {
	e := newEnv(t)
	e.attempt("failed", "smtp_timeout")
	mig := e.storeAs("context_migrator")
	for _, vb := range []string{"", "  ", "ab", strings.Repeat("x", 201), "line\nbreak"} {
		if _, _, err := mig.NoticeSelftestAllowOneRetry(context.Background(), "context_migrator", vb); err == nil {
			t.Errorf("verified_by %q accepted", vb)
		}
	}
	if _, _, err := mig.NoticeSelftestAllowOneRetry(context.Background(), "Bad Actor", tRetryVerifiedBy); err == nil {
		t.Error("an invalid actor was accepted")
	}
	if got := e.selftestRow(); got != "failed/0/smtp_timeout/-/-/false/false" {
		t.Fatalf("row = %s", got)
	}
}

// Only context_migrator and context_owner may execute the allow function; context_ops keeps
// begin and finish only.
func TestNoticeSelftestRetryPrivileges(t *testing.T) {
	e := newEnv(t)
	e.attempt("failed", "smtp_timeout")
	for _, user := range []string{"context_ops", "context_r_gate", "context_approval", "context_mcp", "context_writer", "context_retention"} {
		st := e.storeAs(user)
		if _, _, err := st.NoticeSelftestAllowOneRetry(context.Background(), "context_migrator", tRetryVerifiedBy); err == nil {
			t.Errorf("%s executed the allow function", user)
		}
	}
	var mig, own, ops bool
	if err := e.admin.Pool.QueryRow(context.Background(), `
		SELECT has_function_privilege('context_migrator', 'outbox.outbox_notice_selftest_allow_one_retry(text, text)', 'EXECUTE'),
		       has_function_privilege('context_owner', 'outbox.outbox_notice_selftest_allow_one_retry(text, text)', 'EXECUTE'),
		       has_function_privilege('context_ops', 'outbox.outbox_notice_selftest_allow_one_retry(text, text)', 'EXECUTE')`).Scan(&mig, &own, &ops); err != nil {
		t.Fatal(err)
	}
	if !mig || !own || ops {
		t.Fatalf("EXECUTE migrator=%v owner=%v ops=%v", mig, own, ops)
	}
	if got := e.selftestRow(); got != "failed/0/smtp_timeout/-/-/false/false" {
		t.Fatalf("row = %s", got)
	}
}

// Round 75 (migration 043): the live row after round 74 is sent / accepted with retry_count 1.
// It is reopened exactly once more (retry_count 2) and begin consumes it once. Since 045 an
// accepted second retry can be reopened once more (TestNoticeSelftestThirdRetryFromLiveRow);
// without that call nothing is sent again.
func TestNoticeSelftestSecondRetryFromLiveRow(t *testing.T) {
	for _, first := range []struct{ result, code string }{{"sent", "accepted"}, {"unconfirmed", "smtp_accepted"}} {
		t.Run(first.result, func(t *testing.T) {
			e := newEnv(t)
			before := e.untouched()
			e.attempt("failed", "smtp_timeout")
			if ok, _ := e.allow("context_migrator"); !ok {
				t.Fatal("first allow refused")
			}
			e.attempt(first.result, first.code) // the round-74 retry as it was recorded
			if got := e.selftestRow(); got != first.result+"/1/"+first.code+"/context_migrator/smtp_timeout/true/true" {
				t.Fatalf("row after first retry = %s", got)
			}
			// Without the second allow nothing is sent.
			if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
				t.Fatalf("no allow: err=%v out=%q", err, e.out.String())
			}
			if ok, reason := e.allow("context_owner"); !ok || reason != "retry_allowed" {
				t.Fatalf("second allow: ok=%v reason=%s", ok, reason)
			}
			if got := e.selftestRow(); got != "retry_pending/2/"+first.code+"/context_migrator/"+first.code+"/true/true" {
				t.Fatalf("row after second allow = %s", got)
			}
			if ok, reason := e.allow("context_migrator"); ok || reason != "already_retried" {
				t.Fatalf("third allow while pending: ok=%v reason=%s", ok, reason)
			}
			if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), `"delivery":"unconfirmed"`) {
				t.Fatalf("second retry run: err=%v out=%q", err, e.out.String())
			}
			if got := e.selftestRow(); got != "unconfirmed/2/smtp_accepted/context_migrator/"+first.code+"/true/true" {
				t.Fatalf("row after second retry = %s", got)
			}
			for i := 0; i < 2; i++ {
				if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
					t.Fatalf("after second retry: err=%v out=%q", err, e.out.String())
				}
			}
			if n := e.smtp.Data(); n != 1 {
				t.Fatalf("SMTP messages = %d, want 1", n)
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_retry_allowed'`); n != 2 {
				t.Fatalf("retry_allowed events = %d, want 2", n)
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_retry_allowed' AND detail = '{"from_code": "` + first.code + `"}'`); n != 1 {
				t.Fatalf("second retry_allowed event missing")
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_claimed' AND detail = '{"retry": true}'`); n != 2 {
				t.Fatalf("retry claimed events = %d, want 2", n)
			}
			if after := e.untouched(); after != before {
				t.Fatalf("outbox state changed: %s -> %s", before, after)
			}
		})
	}
}

// The second retry fails: the row is failed with retry_count 2 and is never reopened.
func TestNoticeSelftestSecondRetryFailsAndStaysClosed(t *testing.T) {
	e := newEnv(t)
	e.attempt("failed", "connection_lost")
	e.allow("context_migrator")
	e.attempt("sent", "accepted")
	if ok, _ := e.allow("context_migrator"); !ok {
		t.Fatal("second allow refused")
	}
	e.vars["APPROVAL_NOTICE_SMTP_PASSWORD"] = "wrong"
	if err := e.run("notice-selftest"); err == nil {
		t.Fatal("a rejected login must fail the job")
	}
	if got := e.selftestRow(); got != "failed/2/auth_failed/context_migrator/accepted/true/true" {
		t.Fatalf("row = %s", got)
	}
	if ok, reason := e.allow("context_migrator"); ok || reason != "already_retried" {
		t.Fatalf("allow after failed second retry: ok=%v reason=%s", ok, reason)
	}
}

// Ineligible rows for the second path (retry_count 1 but not a finished accepted row) are
// already_retried and change nothing.
func TestNoticeSelftestSecondRetryRefusals(t *testing.T) {
	for _, c := range []struct{ name, result, code string }{
		{"failed_again", "failed", "auth_failed"},
		{"failed_timeout_again", "failed", "smtp_timeout"},
		{"unknown", "unknown", "send_failed"},
		{"sending", "", ""},
		{"sent_other_code", "sent", "send_failed"},
		{"unconfirmed_other_code", "unconfirmed", "accepted_later"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.attempt("failed", "smtp_timeout")
			e.allow("context_migrator")
			e.attempt(c.result, c.code)
			before := e.selftestRow()
			for _, user := range []string{"context_migrator", "context_owner"} {
				if ok, reason := e.allow(user); ok || reason != "already_retried" {
					t.Fatalf("%s: ok=%v reason=%s", user, ok, reason)
				}
			}
			if after := e.selftestRow(); after != before {
				t.Fatalf("row changed: %s -> %s", before, after)
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_retry_allowed'`); n != 1 {
				t.Fatalf("retry_allowed events = %d, want 1", n)
			}
		})
	}
}

// 043 keeps the grants: context_ops still cannot execute the allow function, even on a row the
// second path would reopen.
func TestNoticeSelftestSecondRetryPrivileges(t *testing.T) {
	e := newEnv(t)
	e.attempt("failed", "smtp_timeout")
	e.allow("context_migrator")
	e.attempt("sent", "accepted")
	for _, user := range []string{"context_ops", "context_r_gate", "context_approval", "context_mcp", "context_writer", "context_retention", "context_dispatcher"} {
		if _, _, err := e.storeAs(user).NoticeSelftestAllowOneRetry(context.Background(), "context_migrator", tRetryVerifiedBy); err == nil {
			t.Errorf("%s executed the allow function", user)
		}
	}
	if got := e.selftestRow(); got != "sent/1/accepted/context_migrator/smtp_timeout/true/true" {
		t.Fatalf("row = %s", got)
	}
}

// tThirdVerifiedBy is the Round 80 reference (a fixture; the SQL treats it like any other).
const tThirdVerifiedBy = "Engineering Lead chat t242u/t243u/t244u, 1 Dec 2026 08:46 Europe/London"

func (e *env) allowVB(user, vb string) (bool, string) {
	e.t.Helper()
	ok, reason, err := e.storeAs(user).NoticeSelftestAllowOneRetry(context.Background(), "context_migrator", vb)
	if err != nil {
		e.t.Fatalf("allow as %s: %v", user, err)
	}
	return ok, reason
}

// liveRow8f98l builds the live row after 8f98l: first attempt failed (smtp_timeout), first
// retry accepted, second retry accepted, so state result/2/code.
func (e *env) liveRow8f98l(result, code string) {
	e.t.Helper()
	e.attempt("failed", "smtp_timeout")
	if ok, _ := e.allow("context_migrator"); !ok {
		e.t.Fatal("first allow refused")
	}
	e.attempt("sent", "accepted")
	if ok, _ := e.allow("context_migrator"); !ok {
		e.t.Fatal("second allow refused")
	}
	e.attempt(result, code)
	if got := e.selftestRow(); got != result+"/2/"+code+"/context_migrator/accepted/true/true" {
		e.t.Fatalf("live row = %s", got)
	}
}

// Round 80 (migration 045): the live row after 8f98l is unconfirmed / smtp_accepted (or sent /
// accepted) with retry_count 2. It is reopened exactly once more (retry_count 3), begin
// consumes it once, and after that no call reopens it again, whatever the outcome.
func TestNoticeSelftestThirdRetryFromLiveRow(t *testing.T) {
	for _, second := range []struct{ result, code string }{{"unconfirmed", "smtp_accepted"}, {"sent", "accepted"}} {
		t.Run(second.result, func(t *testing.T) {
			e := newEnv(t)
			before := e.untouched()
			e.liveRow8f98l(second.result, second.code)
			// Without the third allow nothing is sent.
			if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
				t.Fatalf("no allow: err=%v out=%q", err, e.out.String())
			}
			if e.smtp.Data() != 0 {
				t.Fatal("sent without the allow")
			}
			if ok, reason := e.allowVB("context_migrator", tThirdVerifiedBy); !ok || reason != "retry_allowed" {
				t.Fatalf("third allow: ok=%v reason=%s", ok, reason)
			}
			if got := e.selftestRow(); got != "retry_pending/3/"+second.code+"/context_migrator/"+second.code+"/true/true" {
				t.Fatalf("row after third allow = %s", got)
			}
			var vb string
			if err := e.admin.Pool.QueryRow(context.Background(), `SELECT retry_verified_by FROM outbox.notice_selftest`).Scan(&vb); err != nil || vb != tThirdVerifiedBy {
				t.Fatalf("retry_verified_by = %q err=%v", vb, err)
			}
			for _, user := range []string{"context_migrator", "context_owner"} {
				if ok, reason := e.allowVB(user, tThirdVerifiedBy); ok || reason != "already_retried" {
					t.Fatalf("fourth allow while pending as %s: ok=%v reason=%s", user, ok, reason)
				}
			}
			if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), `"delivery":"unconfirmed"`) {
				t.Fatalf("third retry run: err=%v out=%q", err, e.out.String())
			}
			env := e.smtp.Envelopes()
			if len(env) != 1 || len(env[0].To) != 1 || env[0].To[0] != tTo || env[0].From != tOwner {
				t.Fatalf("envelope = %+v", env)
			}
			if got := e.selftestRow(); got != "unconfirmed/3/smtp_accepted/context_migrator/"+second.code+"/true/true" {
				t.Fatalf("row after third retry = %s", got)
			}
			for i := 0; i < 2; i++ {
				if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
					t.Fatalf("after third retry: err=%v out=%q", err, e.out.String())
				}
				for _, user := range []string{"context_migrator", "context_owner"} {
					if ok, reason := e.allowVB(user, tThirdVerifiedBy); ok || reason != "already_retried" {
						t.Fatalf("allow after third retry as %s: ok=%v reason=%s", user, ok, reason)
					}
				}
			}
			if n := e.smtp.Data(); n != 1 {
				t.Fatalf("SMTP messages = %d, want 1", n)
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_retry_allowed'`); n != 3 {
				t.Fatalf("retry_allowed events = %d, want 3", n)
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_claimed' AND detail = '{"retry": true}'`); n != 3 {
				t.Fatalf("retry claimed events = %d, want 3", n)
			}
			var detail string
			_ = e.admin.Pool.QueryRow(context.Background(), `SELECT string_agg(detail::text, ' ') FROM send_audit.events WHERE event LIKE 'notice_selftest%'`).Scan(&detail)
			if strings.Contains(detail, "@") || strings.Contains(detail, "t242u") {
				t.Fatalf("audit detail carries an address or the verified_by text: %s", detail)
			}
			if after := e.untouched(); after != before {
				t.Fatalf("outbox state changed: %s -> %s", before, after)
			}
		})
	}
}

// The third retry fails: the row is failed with retry_count 3 and is never reopened.
func TestNoticeSelftestThirdRetryFailsAndStaysClosed(t *testing.T) {
	e := newEnv(t)
	e.liveRow8f98l("unconfirmed", "smtp_accepted")
	if ok, _ := e.allowVB("context_owner", tThirdVerifiedBy); !ok {
		t.Fatal("third allow refused")
	}
	e.vars["APPROVAL_NOTICE_SMTP_PASSWORD"] = "wrong"
	if err := e.run("notice-selftest"); err == nil {
		t.Fatal("a rejected login must fail the job")
	}
	if got := e.selftestRow(); got != "failed/3/auth_failed/context_migrator/smtp_accepted/true/true" {
		t.Fatalf("row = %s", got)
	}
	if ok, reason := e.allowVB("context_migrator", tThirdVerifiedBy); ok || reason != "already_retried" {
		t.Fatalf("allow after failed third retry: ok=%v reason=%s", ok, reason)
	}
	e.vars["APPROVAL_NOTICE_SMTP_PASSWORD"] = tPass
	if err := e.run("notice-selftest"); err != nil || !strings.Contains(e.out.String(), "already_attempted") {
		t.Fatalf("after failed third retry: err=%v out=%q", err, e.out.String())
	}
	if e.smtp.Data() != 0 {
		t.Fatal("sent after a failed third retry")
	}
}

// Ineligible rows for the third path (retry_count 2 but not a finished accepted row) are
// already_retried and change nothing.
func TestNoticeSelftestThirdRetryRefusals(t *testing.T) {
	for _, c := range []struct{ name, result, code string }{
		{"failed", "failed", "auth_failed"},
		{"failed_timeout", "failed", "smtp_timeout"},
		{"unknown", "unknown", "send_failed"},
		{"sending", "", ""},
		{"sent_other_code", "sent", "send_failed"},
		{"unconfirmed_other_code", "unconfirmed", "accepted_later"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.attempt("failed", "smtp_timeout")
			e.allow("context_migrator")
			e.attempt("sent", "accepted")
			e.allow("context_migrator")
			e.attempt(c.result, c.code)
			before := e.selftestRow()
			for _, user := range []string{"context_migrator", "context_owner"} {
				if ok, reason := e.allowVB(user, tThirdVerifiedBy); ok || reason != "already_retried" {
					t.Fatalf("%s: ok=%v reason=%s", user, ok, reason)
				}
			}
			if after := e.selftestRow(); after != before {
				t.Fatalf("row changed: %s -> %s", before, after)
			}
			if n := e.count(`SELECT count(*) FROM send_audit.events WHERE event = 'notice_selftest_retry_allowed'`); n != 2 {
				t.Fatalf("retry_allowed events = %d, want 2", n)
			}
		})
	}
}

// 045 keeps the grants: context_ops still cannot execute the allow function, even on the live
// row the third path would reopen, and keeps begin and finish.
func TestNoticeSelftestThirdRetryPrivileges(t *testing.T) {
	e := newEnv(t)
	e.liveRow8f98l("unconfirmed", "smtp_accepted")
	for _, user := range []string{"context_ops", "context_r_gate", "context_approval", "context_mcp", "context_writer", "context_retention", "context_dispatcher"} {
		if _, _, err := e.storeAs(user).NoticeSelftestAllowOneRetry(context.Background(), "context_migrator", tThirdVerifiedBy); err == nil {
			t.Errorf("%s executed the allow function", user)
		}
	}
	var mig, own, ops, opsBegin, opsFinish bool
	if err := e.admin.Pool.QueryRow(context.Background(), `
		SELECT has_function_privilege('context_migrator', 'outbox.outbox_notice_selftest_allow_one_retry(text, text)', 'EXECUTE'),
		       has_function_privilege('context_owner', 'outbox.outbox_notice_selftest_allow_one_retry(text, text)', 'EXECUTE'),
		       has_function_privilege('context_ops', 'outbox.outbox_notice_selftest_allow_one_retry(text, text)', 'EXECUTE'),
		       has_function_privilege('context_ops', 'outbox.outbox_notice_selftest_begin(text)', 'EXECUTE'),
		       has_function_privilege('context_ops', 'outbox.outbox_notice_selftest_finish(text, text, text)', 'EXECUTE')`).Scan(&mig, &own, &ops, &opsBegin, &opsFinish); err != nil {
		t.Fatal(err)
	}
	if !mig || !own || ops || !opsBegin || !opsFinish {
		t.Fatalf("EXECUTE migrator=%v owner=%v ops(allow)=%v ops(begin)=%v ops(finish)=%v", mig, own, ops, opsBegin, opsFinish)
	}
	if got := e.selftestRow(); got != "unconfirmed/2/smtp_accepted/context_migrator/accepted/true/true" {
		t.Fatalf("row = %s", got)
	}
}

// The CHECKs accept retry_count 3 only as a recorded retry, and never 4.
func TestNoticeSelftestRetryCountCheck(t *testing.T) {
	e := newEnv(t)
	e.attempt("failed", "smtp_timeout")
	ctx := context.Background()
	for _, q := range []string{
		`UPDATE outbox.notice_selftest SET retry_count = 4, retry_actor = 'x', retry_verified_by = 'xyz', retry_allowed_at = now(), retry_from_code = 'accepted'`,
		`UPDATE outbox.notice_selftest SET retry_count = 3`,
	} {
		if _, err := e.admin.Pool.Exec(ctx, q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	if got := e.selftestRow(); got != "failed/0/smtp_timeout/-/-/false/false" {
		t.Fatalf("row = %s", got)
	}
}
