package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The class A open for the Round 84 / t422u test window (migration 046). The migrate job runs as
// context_migrator, which alone (with context_owner) may execute
// outbox_class_a_gate_open_allowlist (Store.ClassAGateOpenAllowlist), so no owner credential
// (database-url-owner) is needed at runtime. The function opens the existing class_a gate only
// while the test-window allowlist is enforced and not empty: class A for allowlisted recipients
// only, not a general widening. It never sends, enables a channel, opens the R gate, or touches
// caps, the hold, the post-send notice or the kill switch. An already open gate is ok
// (already_open) and changes nothing, so a repeated run never fails the job.
//
// The call is made only when CLASS_A_ALLOWLIST_OPEN is exactly "true". Both variables are unset
// on the migrate job in committed Terraform (var.class_a_allowlist_open defaults false); a normal
// migrate never calls it. Reviewed sequence: merge, build, run migrate once with the flag unset
// (applies 046); a reviewed targeted plan sets CLASS_A_ALLOWLIST_OPEN=true and
// CLASS_A_ALLOWLIST_OPEN_VERIFIED_BY (the t422u fixture is "Engineering Lead chat t422u, 1 Dec 2026 10:21
// Europe/London"; the hook takes whatever the plan passes, the function does not pin it) on the
// migrate job only; execute migrate once; then a cleanup plan unsets both.
const (
	envClassAAllowlistOpen           = "CLASS_A_ALLOWLIST_OPEN"
	envClassAAllowlistOpenVerifiedBy = "CLASS_A_ALLOWLIST_OPEN_VERIFIED_BY"
	classAAllowlistActor             = "context_migrator"
)

var errClassAAllowlistVerifiedBy = errors.New("migrate: " + envClassAAllowlistOpenVerifiedBy +
	" must be 3 to 200 characters with no line break when " + envClassAAllowlistOpen + "=true")

// classAAllowlistRequest reads the two variables. enabled is true only for the exact literal
// "true"; then verifiedBy must be valid, or the migrate job fails before it changes anything.
func classAAllowlistRequest(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envClassAAllowlistOpen) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envClassAAllowlistOpenVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errClassAAllowlistVerifiedBy
	}
	return true, v, nil
}

type classAAllowlistOpener interface {
	ClassAGateOpenAllowlist(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runClassAAllowlistOpen calls the function when requested. ok=false (window not enforced,
// allowlist empty) is a logged no-op, not a failure; only a SQL or driver error fails the job.
// The log carries ok and the reason code only, never verified_by.
func runClassAAllowlistOpen(ctx context.Context, getenv func(string) string, o classAAllowlistOpener) error {
	enabled, verifiedBy, err := classAAllowlistRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.ClassAGateOpenAllowlist(ctx, classAAllowlistActor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("class_a_allowlist_open", "ok", ok, "reason", reason)
	return nil
}
