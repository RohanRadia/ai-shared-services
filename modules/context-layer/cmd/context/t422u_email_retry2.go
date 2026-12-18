package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The Round 102 / t422u second, single-use retry of the two test emails (migration 053). The
// 052 retry claimed slot 2 and failed it auth_failed before the provider (the mail credential
// secret had no version), which tripped email; slot 3 was never claimed and its approved TTL
// lapsed. The migrate job runs as context_migrator, which alone (with context_owner) may execute
// outbox_t422u_email_retry2 (Store.T422uEmailRetry2), so no owner credential
// (database-url-owner) is needed at runtime. In one transaction the function checks that live
// shape, archives and replaces the slot 2 and 3 rows, inserts and pre-approves two fresh
// hash-bound emails with the same text and recipient (120-minute approved TTL, 120 s hold), and
// enables only the email channel with reason t422u_email_retry2. It never touches slot 1, a
// post-send notice or the whatsapp control row, never inserts a fourth slot, never sends, never
// waits. already_done changes nothing; a second successful run is impossible (retry_exhausted).
//
// notice_queued (ok=false) is a logged no-op: a post-send notice is still queued, nothing was
// written, and the reviewed order drains it and runs migrate once more.
//
// The call is made only when T422U_EMAIL_RETRY2 is exactly "true". Both variables are unset on
// the migrate job in committed Terraform (var.t422u_email_retry2 defaults false). Reviewed
// sequence: RUNBOOK "t422u email re-retry (053)".
const (
	envT422uEmailRetry2           = "T422U_EMAIL_RETRY2"
	envT422uEmailRetry2VerifiedBy = "T422U_EMAIL_RETRY2_VERIFIED_BY"
	t422uEmailRetry2Actor         = "context_migrator"
)

var errT422uEmailRetry2VerifiedBy = errors.New("migrate: " + envT422uEmailRetry2VerifiedBy +
	" must be 3 to 200 characters with no line break when " + envT422uEmailRetry2 + "=true")

// t422uEmailRetry2Request reads the two variables. enabled is true only for the exact literal
// "true"; then verifiedBy must be valid, or the migrate job fails before it changes anything.
func t422uEmailRetry2Request(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envT422uEmailRetry2) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envT422uEmailRetry2VerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errT422uEmailRetry2VerifiedBy
	}
	return true, v, nil
}

type t422uEmailRetrier2 interface {
	T422uEmailRetry2(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runT422uEmailRetry2 calls the function when requested. ok=false (window not enforced,
// allowlist empty, slots missing, notice queued) is a logged no-op, not a failure; a SQL or
// driver error (not_permitted, retry_exhausted, retry_not_eligible, anchor_missing,
// chain_verify_failure) fails the job. The log carries ok and the reason code only, never
// verified_by.
func runT422uEmailRetry2(ctx context.Context, getenv func(string) string, o t422uEmailRetrier2) error {
	enabled, verifiedBy, err := t422uEmailRetry2Request(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.T422uEmailRetry2(ctx, t422uEmailRetry2Actor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("t422u_email_retry2", "ok", ok, "reason", reason)
	return nil
}
