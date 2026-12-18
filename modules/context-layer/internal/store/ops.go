package store

import (
	"context"
	"fmt"
)

// NoticeSelftestBegin claims the one notice self-test attempt (ADR-0016, migration 041;
// context_ops only). ok is false when an earlier run already claimed it, whatever its
// outcome; the caller must then send nothing. state is the stored state.
func (s *Store) NoticeSelftestBegin(ctx context.Context, actor string) (ok bool, state string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, state FROM outbox.outbox_notice_selftest_begin($1)`, actor).Scan(&ok, &state); err != nil {
		return false, "", fmt.Errorf("notice selftest begin: %w", mapOutboxErr(err))
	}
	return ok, state, nil
}

// NoticeSelftestFinish records the outcome of the one attempt: result is unconfirmed (SMTP
// 250, migration 043), sent (pre-043 only), failed or unknown, code a short allow-listed reason. It moves only a 'sending' row.
func (s *Store) NoticeSelftestFinish(ctx context.Context, actor, result, code string) (bool, error) {
	var moved bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_notice_selftest_finish($1, $2, $3)`, actor, result, code).Scan(&moved); err != nil {
		return false, fmt.Errorf("notice selftest finish: %w", mapOutboxErr(err))
	}
	return moved, nil
}

// NoticeSelftestAllowOneRetry reopens a failed self-test once (migration 042), an accepted
// first retry exactly once more (migration 043) and an accepted second retry once more again
// (migration 045, retry_count 3 is final); context_migrator and context_owner only. ok is false with a reason (no_row, not_failed, already_retried,
// code_not_retryable) when the row is not eligible; nothing changes then. It sends nothing.
func (s *Store) NoticeSelftestAllowOneRetry(ctx context.Context, actor, verifiedBy string) (ok bool, reason string, err error) {
	if err := s.Pool.QueryRow(ctx, `SELECT ok, reason FROM outbox.outbox_notice_selftest_allow_one_retry($1, $2)`, actor, verifiedBy).Scan(&ok, &reason); err != nil {
		return false, "", fmt.Errorf("notice selftest allow retry: %w", mapOutboxErr(err))
	}
	return ok, reason, nil
}

// RGateStatus is the full R gate row as outbox_r_gate_get returns it.
type RGateStatus struct {
	Enabled    bool
	VerifiedBy string
	ChangedBy  string
	ChangedAt  string
}

// RGateStatusGet reads the R gate row (context_owner, context_retention, context_r_gate).
func (s *Store) RGateStatusGet(ctx context.Context) (RGateStatus, error) {
	var g RGateStatus
	var vb, by *string
	var at *string
	if err := s.Pool.QueryRow(ctx, `SELECT enabled, verified_by, changed_by, to_char(changed_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM outbox.outbox_r_gate_get()`).Scan(&g.Enabled, &vb, &by, &at); err != nil {
		return RGateStatus{}, fmt.Errorf("r gate: %w", mapOutboxErr(err))
	}
	g.VerifiedBy, g.ChangedBy, g.ChangedAt = deref(vb), deref(by), deref(at)
	return g, nil
}
