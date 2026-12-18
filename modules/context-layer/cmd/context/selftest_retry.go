package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The notice self-test retries (migration 042, ADR-0016 follow-up; migration 043 allows exactly
// one further retry of an SMTP-accepted first retry, round 75; migration 045 one more of an
// SMTP-accepted second retry, round 80, after 8f98l was silently dropped). The migrate job runs
// as context_migrator, which alone (with context_owner) may execute the allow-one-retry
// function (Store.NoticeSelftestAllowOneRetry), so no owner credential is needed at runtime.
// It never begins, finishes or sends a self-test.
//
// The call is made only when NOTICE_SELFTEST_ALLOW_RETRY is exactly "true". Both variables
// are unset on the migrate job in Terraform; a normal migrate never calls it. Reviewed
// sequence:
//  1. Apply the Direct VPC Cloud NAT (separate targeted plan).
//  2. Merge, build the image, pin migrate to it, run migrate once (applies 042; flag unset).
//  3. Reviewed targeted plan that sets NOTICE_SELFTEST_ALLOW_RETRY=true and
//     NOTICE_SELFTEST_ALLOW_RETRY_VERIFIED_BY on the migrate job only; apply; execute
//     migrate once; then a cleanup plan that unsets both (each reopen happens once: a further
//     call is already_retried until the next retry has been consumed and accepted, and
//     retry_count = 3 is always already_retried).
//  4. Run context-ops-notice-selftest once.
const (
	envSelftestRetry           = "NOTICE_SELFTEST_ALLOW_RETRY"
	envSelftestRetryVerifiedBy = "NOTICE_SELFTEST_ALLOW_RETRY_VERIFIED_BY"
	selftestRetryActor         = "context_migrator"
)

var errSelftestRetryVerifiedBy = errors.New("migrate: " + envSelftestRetryVerifiedBy +
	" must be 3 to 200 characters with no line break when " + envSelftestRetry + "=true")

// selftestRetryRequest reads the two variables. enabled is true only for the exact literal
// "true"; then verifiedBy must be valid, or the migrate job fails before it changes anything.
func selftestRetryRequest(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envSelftestRetry) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envSelftestRetryVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errSelftestRetryVerifiedBy
	}
	return true, v, nil
}

type selftestRetryAllower interface {
	NoticeSelftestAllowOneRetry(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runSelftestRetry calls the function when requested. An ineligible row (ok=false) is a
// logged no-op, not a failure; only a SQL or driver error fails the job. The log carries
// ok and the reason code only.
func runSelftestRetry(ctx context.Context, getenv func(string) string, a selftestRetryAllower) error {
	enabled, verifiedBy, err := selftestRetryRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := a.NoticeSelftestAllowOneRetry(ctx, selftestRetryActor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("notice_selftest_retry", "ok", ok, "reason", reason)
	return nil
}
