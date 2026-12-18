package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The Round 88 / t422u pre-approval of the three hash-bound test-window slots (migration 048).
// The migrate job runs as context_migrator, which alone (with context_owner) may execute
// outbox_t422u_slot_preapprove (Store.T422uSlotPreapprove), so no owner credential
// (database-url-owner) is needed at runtime. The function inserts exactly the three seeded
// drafts (fixed recipients, fixed plain text, matching hash), binds them to slots 1–3, and
// pre-approves them as R-shaped rows (approval_path owner_card, evidence R, auth_method
// t422u_preapprove, approval_channel migrate_hook) so they enter the normal 120 s hold, then
// claim, notice and Sent APPEND. It never sends, never waits, never grants the migrator
// outbox_approve_card_tap / outbox_create_draft / outbox_control_enable, and never opens a
// gate or flips a cap. already_done (all three already bound and approved) changes nothing,
// so a repeated run never fails the job.
//
// Least-privilege threading: slot 2 gets a write-ahead Message-ID at insert so slot 3 can
// bind in the same transaction; claim keeps that id. A two-phase second migrate after
// slot 2 is sent was rejected as more operational surface.
//
// The call is made only when T422U_SLOT_PREAPPROVE is exactly "true". Both variables are
// unset on the migrate job in committed Terraform (var.t422u_slot_preapprove defaults false);
// a normal migrate applies 048 and never pre-approves. Reviewed sequence: merge, build, run
// migrate once with the flag unset (applies 048); a reviewed targeted plan sets
// T422U_SLOT_PREAPPROVE=true and T422U_SLOT_PREAPPROVE_VERIFIED_BY (the t422u fixture is
// "Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London"; the hook takes whatever the plan
// passes, the function does not pin it) on the migrate job only; execute migrate once; then
// a cleanup plan unsets both. After hold expiry the running worker claims as usual.
const (
	envT422uSlotPreapprove           = "T422U_SLOT_PREAPPROVE"
	envT422uSlotPreapproveVerifiedBy = "T422U_SLOT_PREAPPROVE_VERIFIED_BY"
	t422uSlotPreapproveActor         = "context_migrator"
)

var errT422uSlotPreapproveVerifiedBy = errors.New("migrate: " + envT422uSlotPreapproveVerifiedBy +
	" must be 3 to 200 characters with no line break when " + envT422uSlotPreapprove + "=true")

// t422uSlotPreapproveRequest reads the two variables. enabled is true only for the exact
// literal "true"; then verifiedBy must be valid, or the migrate job fails before it changes
// anything.
func t422uSlotPreapproveRequest(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envT422uSlotPreapprove) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envT422uSlotPreapproveVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errT422uSlotPreapproveVerifiedBy
	}
	return true, v, nil
}

type t422uSlotPreapprover interface {
	T422uSlotPreapprove(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runT422uSlotPreapprove calls the function when requested. ok=false (window not enforced,
// allowlist empty, slots missing) is a logged no-op, not a failure; only a SQL or driver
// error (not_permitted, anchor_missing, chain_verify_failure, hash_mismatch) fails the job.
// The log carries ok and the reason code only, never verified_by.
func runT422uSlotPreapprove(ctx context.Context, getenv func(string) string, o t422uSlotPreapprover) error {
	enabled, verifiedBy, err := t422uSlotPreapproveRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.T422uSlotPreapprove(ctx, t422uSlotPreapproveActor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("t422u_slot_preapprove", "ok", ok, "reason", reason)
	return nil
}
