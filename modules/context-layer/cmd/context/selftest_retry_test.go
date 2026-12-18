package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeAllower struct {
	calls             int
	actor, verifiedBy string
	ok                bool
	reason            string
	err               error
}

func (f *fakeAllower) NoticeSelftestAllowOneRetry(_ context.Context, actor, verifiedBy string) (bool, string, error) {
	f.calls++
	f.actor, f.verifiedBy = actor, verifiedBy
	return f.ok, f.reason, f.err
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

const okVerifiedBy = "Engineering Lead chat t220u, 30 Nov 2026 20:36 Europe/London"

// Unset (the Terraform default), or anything but the exact literal "true": never called.
func TestSelftestRetryHookOffByDefault(t *testing.T) {
	for _, v := range []string{"", "TRUE", "True", "1", "yes", " true", "true "} {
		f := &fakeAllower{ok: true}
		err := runSelftestRetry(context.Background(), envOf(map[string]string{
			envSelftestRetry: v, envSelftestRetryVerifiedBy: okVerifiedBy}), f)
		if err != nil || f.calls != 0 {
			t.Errorf("flag %q: err=%v calls=%d", v, err, f.calls)
		}
	}
	f := &fakeAllower{ok: true}
	if err := runSelftestRetry(context.Background(), envOf(nil), f); err != nil || f.calls != 0 {
		t.Fatalf("unset: err=%v calls=%d", err, f.calls)
	}
}

func TestSelftestRetryHookCallsWithMigratorActor(t *testing.T) {
	f := &fakeAllower{ok: true, reason: "retry_allowed"}
	err := runSelftestRetry(context.Background(), envOf(map[string]string{
		envSelftestRetry: "true", envSelftestRetryVerifiedBy: "  " + okVerifiedBy + " "}), f)
	if err != nil || f.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, f.calls)
	}
	if f.actor != "context_migrator" || f.verifiedBy != okVerifiedBy {
		t.Fatalf("actor=%q verifiedBy=%q", f.actor, f.verifiedBy)
	}
}

func TestSelftestRetryHookNeedsVerifiedBy(t *testing.T) {
	for _, vb := range []string{"", "   ", "ab", strings.Repeat("x", 201), "line\nbreak", "cr\rhere"} {
		f := &fakeAllower{ok: true}
		err := runSelftestRetry(context.Background(), envOf(map[string]string{
			envSelftestRetry: "true", envSelftestRetryVerifiedBy: vb}), f)
		if !errors.Is(err, errSelftestRetryVerifiedBy) || f.calls != 0 {
			t.Errorf("verified_by %q: err=%v calls=%d", vb, err, f.calls)
		}
		if _, _, err := selftestRetryRequest(envOf(map[string]string{envSelftestRetry: "true", envSelftestRetryVerifiedBy: vb})); err == nil {
			t.Errorf("pre-check accepted verified_by %q", vb)
		}
	}
	// 200 characters is the upper bound and is accepted.
	if on, _, err := selftestRetryRequest(envOf(map[string]string{envSelftestRetry: "true", envSelftestRetryVerifiedBy: strings.Repeat("x", 200)})); err != nil || !on {
		t.Fatalf("200 characters: on=%v err=%v", on, err)
	}
}

// An ineligible row is a logged no-op: the migrate job still succeeds.
func TestSelftestRetryHookNotEligibleIsNotAFailure(t *testing.T) {
	for _, reason := range []string{"no_row", "not_failed", "already_retried", "code_not_retryable"} {
		f := &fakeAllower{ok: false, reason: reason}
		err := runSelftestRetry(context.Background(), envOf(map[string]string{
			envSelftestRetry: "true", envSelftestRetryVerifiedBy: okVerifiedBy}), f)
		if err != nil || f.calls != 1 {
			t.Errorf("%s: err=%v calls=%d", reason, err, f.calls)
		}
	}
}

// A SQL or driver error fails the job.
func TestSelftestRetryHookSQLErrorFails(t *testing.T) {
	boom := errors.New("notice selftest allow retry: connection reset")
	f := &fakeAllower{err: boom}
	err := runSelftestRetry(context.Background(), envOf(map[string]string{
		envSelftestRetry: "true", envSelftestRetryVerifiedBy: okVerifiedBy}), f)
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
}
