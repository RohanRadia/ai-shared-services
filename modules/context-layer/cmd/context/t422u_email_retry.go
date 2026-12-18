package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The Round 101 / t422u one-time retry of the two test emails (migration 052). The migrate
// job runs as context_migrator, which alone (with context_owner) may execute
// outbox_t422u_email_retry (Store.T422uEmailRetry), so no owner credential
// (database-url-owner) is needed at runtime. In one transaction the function checks the live
// shape (slot 1 sent; slots 2 and 3 consumed, failed class_a_not_eligible before SMTP, to the
// allowlisted Gmail address), archives and replaces the two consumed slot rows with fresh ones
// of the same definition, inserts and pre-approves two fresh hash-bound emails with the same
// text and recipient (120-minute approved TTL, 120 s hold), and enables only the email
// channel with reason t422u_email_retry. It never touches slot 1 or the whatsapp control row,
// never inserts a fourth slot, never sends, never waits, and never grants the migrator
// outbox_approve_card_tap / outbox_create_draft / outbox_control_enable / outbox_cancel.
// already_done changes nothing; a second retry after a successful one raises
// retry_exhausted.
//
// The call is made only when T422U_EMAIL_RETRY is exactly "true". Both variables are unset
// on the migrate job in committed Terraform (var.t422u_email_retry defaults false); a normal
// migrate applies 052 and never retries or enables a channel. Reviewed sequence (RUNBOOK
// "t422u email retry (052)"): a targeted plan on the migrate job sets T422U_EMAIL_RETRY=true
// and T422U_EMAIL_RETRY_VERIFIED_BY ("the owner card t279s938, 1 Dec 2026 20:05
// Europe/London"; the function does not pin it); execute migrate once; a cleanup plan unsets
// both; after the hold the running worker claims and sends; verify; disable email.
const (
	envT422uEmailRetry           = "T422U_EMAIL_RETRY"
	envT422uEmailRetryVerifiedBy = "T422U_EMAIL_RETRY_VERIFIED_BY"
	t422uEmailRetryActor         = "context_migrator"
)

var errT422uEmailRetryVerifiedBy = errors.New("migrate: " + envT422uEmailRetryVerifiedBy +
	" must be 3 to 200 characters with no line break when " + envT422uEmailRetry + "=true")

// t422uEmailRetryRequest reads the two variables. enabled is true only for the exact literal
// "true"; then verifiedBy must be valid, or the migrate job fails before it changes anything.
func t422uEmailRetryRequest(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envT422uEmailRetry) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envT422uEmailRetryVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errT422uEmailRetryVerifiedBy
	}
	return true, v, nil
}

type t422uEmailRetrier interface {
	T422uEmailRetry(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runT422uEmailRetry calls the function when requested. ok=false (window not enforced,
// allowlist empty, slots missing) is a logged no-op, not a failure; a SQL or driver error
// (not_permitted, retry_exhausted, retry_not_eligible, anchor_missing, chain_verify_failure)
// fails the job. The log carries ok and the reason code only, never verified_by.
func runT422uEmailRetry(ctx context.Context, getenv func(string) string, o t422uEmailRetrier) error {
	enabled, verifiedBy, err := t422uEmailRetryRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.T422uEmailRetry(ctx, t422uEmailRetryActor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("t422u_email_retry", "ok", ok, "reason", reason)
	return nil
}
