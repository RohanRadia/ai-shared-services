package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The Round 91 / t422u re-arm of the three hash-bound test-window slots (migration 049).
// The migrate job runs as context_migrator, which alone (with context_owner) may execute
// outbox_t422u_slot_rearm (Store.T422uSlotRearm), so no owner credential
// (database-url-owner) is needed at runtime. In one transaction the function refuses if
// any of slots 1–3 was claimed; otherwise it cancels and unbinds the unclaimed leftovers
// from 048 (same recipients and texts), inserts and pre-approves fresh hash-bound rows
// with a 180-minute approved TTL, and re-enables only the email and whatsapp channels
// with reason t422u_rearm. It never inserts a fourth slot, never sends, never waits,
// never grants the migrator outbox_approve_card_tap / outbox_create_draft /
// outbox_control_enable / outbox_cancel, and never opens a gate or flips a cap.
// already_done (fresh unconsumed approved rows with at least 90 minutes of TTL remaining,
// and both channels already on) changes nothing, so a repeated run never fails the job.
//
// The call is made only when T422U_SLOT_REARM is exactly "true". Both variables are
// unset on the migrate job in committed Terraform (var.t422u_slot_rearm defaults false);
// a normal migrate applies 049 and never re-arms or enables a channel. Reviewed sequence:
// merge the worker-start fix, upload/activate/restart the worker and verify the gates,
// apply the approval pin, then a reviewed targeted plan sets T422U_SLOT_REARM=true and
// T422U_SLOT_REARM_VERIFIED_BY (the t422u fixture is "Engineering Lead chat t422u, 1 Dec 2026 10:21
// Europe/London"; the hook takes whatever the plan passes, the function does not pin it)
// on the migrate job only; execute migrate once; then a cleanup plan unsets both. After
// hold expiry the running worker claims as usual. Channel enable is this hook, not the
// owner CLI.
const (
	envT422uSlotRearm           = "T422U_SLOT_REARM"
	envT422uSlotRearmVerifiedBy = "T422U_SLOT_REARM_VERIFIED_BY"
	t422uSlotRearmActor         = "context_migrator"
)

var errT422uSlotRearmVerifiedBy = errors.New("migrate: " + envT422uSlotRearmVerifiedBy +
	" must be 3 to 200 characters with no line break when " + envT422uSlotRearm + "=true")

// t422uSlotRearmRequest reads the two variables. enabled is true only for the exact
// literal "true"; then verifiedBy must be valid, or the migrate job fails before it
// changes anything.
func t422uSlotRearmRequest(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envT422uSlotRearm) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envT422uSlotRearmVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errT422uSlotRearmVerifiedBy
	}
	return true, v, nil
}

type t422uSlotRearmer interface {
	T422uSlotRearm(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runT422uSlotRearm calls the function when requested. ok=false (window not enforced,
// allowlist empty, slots missing) is a logged no-op, not a failure; only a SQL or driver
// error (not_permitted, slot_claimed, cancel_failed, anchor_missing, chain_verify_failure)
// fails the job. The log carries ok and the reason code only, never verified_by.
func runT422uSlotRearm(ctx context.Context, getenv func(string) string, o t422uSlotRearmer) error {
	enabled, verifiedBy, err := t422uSlotRearmRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.T422uSlotRearm(ctx, t422uSlotRearmActor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("t422u_slot_rearm", "ok", ok, "reason", reason)
	return nil
}
