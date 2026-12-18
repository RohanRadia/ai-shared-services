package store

import (
	"context"
	"encoding/json"
	"fmt"
)

// The Round 84 / t422u test window (migration 046). outbox_claim enforces it in SQL; these are the
// dispatchers' own second checks and the migrate hook's class A open. None of them sends anything.

// TestWindowEnforced reports whether the test-window allowlist is enforced (context_dispatcher).
// A missing row is enforced. An error means the caller must refuse.
func (s *Store) TestWindowEnforced(ctx context.Context) (bool, error) {
	var on bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_test_window_enforced()`).Scan(&on); err != nil {
		return true, fmt.Errorf("test window: %w", mapOutboxErr(err))
	}
	return on, nil
}

// TestAllowlistHas reports whether (kind, value) is exactly an allowlist row (context_dispatcher).
// No trimming, case folding or parsing happens anywhere on the way.
func (s *Store) TestAllowlistHas(ctx context.Context, kind, value string) (bool, error) {
	var ok bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_test_allowlist_has($1, $2)`, kind, value).Scan(&ok); err != nil {
		return false, fmt.Errorf("test allowlist: %w", mapOutboxErr(err))
	}
	return ok, nil
}

// ClassAGateOpenAllowlist opens the class A gate for the test window (migration 046;
// context_migrator and context_owner only, session user checked in SQL). ok is true with reason
// opened or already_open (nothing changes then); ok is false with window_not_enforced,
// allowlist_empty or no_row. It sends nothing and enables no channel.
func (s *Store) ClassAGateOpenAllowlist(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_class_a_gate_open_allowlist($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("class a open allowlist: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// ControlEnableAllowlist enables the email and whatsapp channels for the test window (migration
// 047; context_migrator and context_owner only, session user checked in SQL). The function names
// the two channels itself and takes no channel argument. ok is true with reason opened (at least
// one was enabled now) or already_enabled (nothing changes); ok is false with
// window_not_enforced, allowlist_empty or no_row. It sends nothing, opens no gate and changes no
// cap, hold or notice; outbox_control_enable (the owner CLI) is untouched.
func (s *Store) ControlEnableAllowlist(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_control_enable_allowlist($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("control enable allowlist: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// T422uSlotPreapprove inserts and pre-approves the three hash-bound t422u slots (migration
// 048; context_migrator and context_owner only, session user checked in SQL). ok is true with
// reason preapproved (at least one slot was written now) or already_done (nothing changes);
// ok is false with window_not_enforced, allowlist_empty or slots_missing. It sends nothing,
// does not wait for the hold, and does not grant the migrator a generic approve or create.
func (s *Store) T422uSlotPreapprove(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_t422u_slot_preapprove($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("t422u slot preapprove: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// T422uSlotRearm cancels or unbinds the unclaimed t422u leftovers and pre-approves
// fresh hash-bound rows for the same three sends, then re-enables email and whatsapp
// (migration 049; context_migrator and context_owner only, session user checked in SQL).
// ok is true with reason rearmed (rows were written now) or already_done (nothing
// changes); ok is false with window_not_enforced, allowlist_empty or slots_missing.
// slot_claimed (and cancel_failed) fail the call. It sends nothing, does not wait
// for the hold, never creates a fourth slot, and does not grant the migrator a
// generic approve, create, cancel or owner enable.
func (s *Store) T422uSlotRearm(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_t422u_slot_rearm($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("t422u slot rearm: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// T422uEmailRetry retries the two failed t422u test emails, once (migration 052;
// context_migrator and context_owner only, session user checked in SQL). It archives the
// consumed slot 2 and 3 rows, replaces them with fresh ones of the same definition, inserts
// and pre-approves two fresh hash-bound email drafts with the same text and recipient, and
// enables only the email channel. ok is true with reason retried (rows were written now) or
// already_done (nothing changes); ok is false with window_not_enforced, allowlist_empty or
// slots_missing. retry_exhausted, retry_not_eligible, anchor_missing and
// chain_verify_failure fail the call. It never touches slot 1 or the whatsapp control row,
// never creates a fourth slot, sends nothing and does not wait for the hold.
func (s *Store) T422uEmailRetry(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_t422u_email_retry($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("t422u email retry: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// T422uEmailRetry2 retries the two t422u test emails a second time, once (migration 053;
// context_migrator and context_owner only, session user checked in SQL), after the 052 retry
// failed auth_failed before the provider. It archives slot 2 (consumed) and slot 3 (unconsumed,
// no longer claimable), cancels slot 3's old item if it is still approved, replaces both slot
// rows with fresh ones of the same definition, inserts and pre-approves two fresh hash-bound
// email drafts with the same text and recipient, and enables only the email channel. ok is true
// with reason retried2 (rows were written now) or already_done (nothing changes); ok is false
// with window_not_enforced, allowlist_empty, slots_missing or notice_queued (a post-send notice
// is still queued; nothing is written and the call may be repeated after it drains).
// retry_exhausted, retry_not_eligible, anchor_missing and chain_verify_failure fail the call.
// It never touches slot 1, a notice or the whatsapp control row, never creates a fourth slot,
// sends nothing and does not wait for the hold.
func (s *Store) T422uEmailRetry2(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_t422u_email_retry2($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("t422u email retry2: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// T422uEmailTest3 arms ONE more t422u test email, once (migration 054; context_migrator and
// context_owner only, session user checked in SQL), after 053's two emails were sent. It
// archives the consumed slot 3 row, replaces it with a fresh unbound email_new slot 3 (the same
// allowlisted recipient, no thread), inserts and pre-approves one fresh hash-bound email_new
// draft with 049's text, and enables only the email channel. ok is true with reason armed3
// (rows were written now) or already_done (nothing changes); ok is false with
// window_not_enforced, allowlist_empty, slots_missing, notice_queued (a post-send notice is
// still queued) or cap_reached (the R daily cap would refuse the send); nothing is written then.
// retry_exhausted, retry_not_eligible, anchor_missing and chain_verify_failure fail the call.
// It never touches slot 1 or slot 2, a notice or the whatsapp control row, never creates a
// fourth slot, sends nothing and does not wait for the hold.
func (s *Store) T422uEmailTest3(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_t422u_email_test3($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("t422u email test3: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// MS08cTest creates and pre-approves the single Round 106 live test email
// carrying one inline JPEG and one PDF attachment, retiring consumed+sent slot 3
// into test_window_slot_retired and inserting a fresh slot 3 for email_new
// (migration 055; context_migrator and context_owner only). It enables EMAIL
// only and never touches slot 1, slot 2, or WhatsApp.
func (s *Store) MS08cTest(ctx context.Context, actor, verifiedBy string, parts json.RawMessage) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_ms08c_test($1, $2, $3::jsonb)`, actor, verifiedBy, parts).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("ms08c test: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

func (s *Store) MS08cCloudTest(ctx context.Context, actor, verifiedBy string, parts json.RawMessage) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_ms08c_cloud_test($1, $2, $3::jsonb)`, actor, verifiedBy, parts).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("ms08c cloud test: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}
