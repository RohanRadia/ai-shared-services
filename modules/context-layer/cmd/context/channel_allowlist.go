package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// The channel enable for the Round 86 / t422u test window (migration 047). The migrate job runs
// as context_migrator, which alone (with context_owner) may execute
// outbox_control_enable_allowlist (Store.ControlEnableAllowlist), so no owner credential
// (database-url-owner) is needed at runtime. The function enables exactly the email and whatsapp
// rows of outbox.control (it takes no channel argument), only while the test-window allowlist is
// enforced and not empty, after the audit chain verifies. It never sends, opens the class A or R
// gate, or touches caps, the hold, the post-send notice or the disable path. Both channels
// already on is ok (already_enabled) and changes nothing, so a repeated run never fails the job.
// The owner CLI (`context outbox-control enable`, outbox_control_enable) is unchanged.
//
// The call is made only when CHANNEL_ENABLE_ALLOWLIST is exactly "true". Both variables are
// unset on the migrate job in committed Terraform (var.channel_enable_allowlist defaults false);
// a normal migrate applies 047 and never enables a channel. Reviewed sequence: merge, build, run
// migrate once with the flag unset (applies 047); a reviewed targeted plan sets
// CHANNEL_ENABLE_ALLOWLIST=true and CHANNEL_ENABLE_ALLOWLIST_VERIFIED_BY (the t422u fixture is
// "Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London"; the hook takes whatever the plan passes,
// the function does not pin it) on the migrate job only; execute migrate once; then a cleanup
// plan unsets both.
const (
	envChannelEnableAllowlist           = "CHANNEL_ENABLE_ALLOWLIST"
	envChannelEnableAllowlistVerifiedBy = "CHANNEL_ENABLE_ALLOWLIST_VERIFIED_BY"
	channelEnableAllowlistActor         = "context_migrator"
)

var errChannelEnableAllowlistVerifiedBy = errors.New("migrate: " + envChannelEnableAllowlistVerifiedBy +
	" must be 3 to 200 characters with no line break when " + envChannelEnableAllowlist + "=true")

// channelEnableAllowlistRequest reads the two variables. enabled is true only for the exact
// literal "true"; then verifiedBy must be valid, or the migrate job fails before it changes
// anything.
func channelEnableAllowlistRequest(getenv func(string) string) (enabled bool, verifiedBy string, err error) {
	if getenv(envChannelEnableAllowlist) != "true" {
		return false, "", nil
	}
	v := strings.TrimSpace(getenv(envChannelEnableAllowlistVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", errChannelEnableAllowlistVerifiedBy
	}
	return true, v, nil
}

type channelEnableAllowlister interface {
	ControlEnableAllowlist(ctx context.Context, actor, verifiedBy string) (bool, string, error)
}

// runChannelEnableAllowlist calls the function when requested. ok=false (window not enforced,
// allowlist empty) is a logged no-op, not a failure; only a SQL or driver error (not_permitted,
// anchor_missing, chain_verify_failure) fails the job. The log carries ok and the reason code
// only, never verified_by.
func runChannelEnableAllowlist(ctx context.Context, getenv func(string) string, o channelEnableAllowlister) error {
	enabled, verifiedBy, err := channelEnableAllowlistRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.ControlEnableAllowlist(ctx, channelEnableAllowlistActor, verifiedBy)
	if err != nil {
		return err
	}
	slog.Info("channel_enable_allowlist", "ok", ok, "reason", reason)
	return nil
}
