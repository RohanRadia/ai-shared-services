package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The Round 105 / t422u single-use hook that arms ONE more test email (migration 054), the live
// proof of the Round 104 send-time Sent copy. 053's two emails were sent, so all three
// test-window slots are consumed. The migrate job runs as context_migrator, which alone (with
// context_owner) may execute outbox_t422u_email_test3 (Store.T422uEmailTest3), so no owner
// credential (database-url-owner) is needed at runtime. In one transaction the function checks
// that live shape, archives and replaces the consumed slot 3 row with a fresh unbound email_new
// slot 3, inserts and pre-approves one fresh hash-bound email with 049's text and recipient
// (120-minute approved TTL, 120 s hold), and enables only the email channel with reason
// t422u_email_test3. It never touches slot 1 or slot 2, a post-send notice or the whatsapp
// control row, never inserts a fourth slot, never sends, never waits. already_done changes
// nothing; a second successful run is impossible (retry_exhausted).
//
// notice_queued and cap_reached (ok=false) are logged no-ops: nothing was written.
//
// The call is made only when T422U_EMAIL_TEST3 is exactly "true". Both variables are unset on
// the migrate job in committed Terraform (var.t422u_email_test3 defaults false). Reviewed
// sequence: RUNBOOK "t422u email test 3 (054)".
const (
	envT422uEmailTest3           = "T422U_EMAIL_TEST3"
	envT422uEmailTest3VerifiedBy = "T422U_EMAIL_TEST3_VERIFIED_BY"
	t422uEmailTest3Actor         = "context_migrator"
)

var errT422uEmailTest3VerifiedBy = errors.New("migrate: " + envT422uEmailTest3VerifiedBy +
	" must be 3 to 200 characters with no line break when " + envT422uEmailTest3 + "=true")

// t422uEmailTest3Request reads the two variables. enabled is true only for the exact literal
// "true"; then verifiedBy must be valid, or the migrate job fails before it changes anything.
func t422uEmailTest3Request(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envT422uEmailTest3) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envT422uEmailTest3VerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errT422uEmailTest3VerifiedBy
	}
	return true, v, nil
}

type t422uEmailTester3 interface {
	T422uEmailTest3(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runT422uEmailTest3 calls the function when requested. ok=false (window not enforced,
// allowlist empty, slots missing, notice queued, cap reached) is a logged no-op, not a failure;
// a SQL or driver error (not_permitted, retry_exhausted, retry_not_eligible, anchor_missing,
// chain_verify_failure) fails the job. The log carries ok and the reason code only, never
// verified_by.
func runT422uEmailTest3(ctx context.Context, getenv func(string) string, o t422uEmailTester3) error {
	enabled, verifiedBy, err := t422uEmailTest3Request(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.T422uEmailTest3(ctx, t422uEmailTest3Actor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("t422u_email_test3", "ok", ok, "reason", reason)
	return nil
}
