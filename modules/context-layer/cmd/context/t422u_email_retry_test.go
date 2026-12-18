package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Round 101 / t422u: the migrate hook for migration 052. The hook passes whatever verified_by
// the plan sets; r101Fixture is the reviewed value.

const r101Fixture = "the owner card t279s938, 1 Dec 2026 20:05 Europe/London"

type fakeT422uEmailRetrier struct {
	calls     int
	actor, vb string
	ok        bool
	reason    string
	err       error
}

func (f *fakeT422uEmailRetrier) T422uEmailRetry(_ context.Context, actor, vb string) (bool, string, error) {
	f.calls++
	f.actor, f.vb = actor, vb
	return f.ok, f.reason, f.err
}

func TestT422uEmailRetryHookIsOffUnlessExactlyTrue(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "True", "1", "yes", " true", "true "} {
		f := &fakeT422uEmailRetrier{}
		if err := runT422uEmailRetry(context.Background(), classAEnv(map[string]string{
			envT422uEmailRetry: v, envT422uEmailRetryVerifiedBy: r101Fixture}), f); err != nil || f.calls != 0 {
			t.Errorf("flag %q: calls %d err %v", v, f.calls, err)
		}
	}
	// No other migrate hook turns this one on, nor the reverse.
	f := &fakeT422uEmailRetrier{}
	if err := runT422uEmailRetry(context.Background(), classAEnv(map[string]string{
		envT422uSlotRearm: "true", envT422uSlotRearmVerifiedBy: classAFixture,
		envT422uSlotPreapprove: "true", envT422uSlotPreapproveVerifiedBy: classAFixture,
		envChannelEnableAllowlist: "true", envChannelEnableAllowlistVerifiedBy: classAFixture}), f); err != nil || f.calls != 0 {
		t.Errorf("other flags reached the email retry hook: calls %d err %v", f.calls, err)
	}
	retryOn := classAEnv(map[string]string{envT422uEmailRetry: "true", envT422uEmailRetryVerifiedBy: r101Fixture})
	r := &fakeT422uRearmer{}
	if err := runT422uSlotRearm(context.Background(), retryOn, r); err != nil || r.calls != 0 {
		t.Errorf("email retry flag reached the rearm hook: calls %d err %v", r.calls, err)
	}
	p := &fakeT422uPreapprover{}
	if err := runT422uSlotPreapprove(context.Background(), retryOn, p); err != nil || p.calls != 0 {
		t.Errorf("email retry flag reached the preapprove hook: calls %d err %v", p.calls, err)
	}
	c := &fakeChannelEnabler{}
	if err := runChannelEnableAllowlist(context.Background(), retryOn, c); err != nil || c.calls != 0 {
		t.Errorf("email retry flag reached the channel enable: calls %d err %v", c.calls, err)
	}
}

func TestT422uEmailRetryHookNeedsVerifiedBy(t *testing.T) {
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		f := &fakeT422uEmailRetrier{}
		env := classAEnv(map[string]string{envT422uEmailRetry: "true", envT422uEmailRetryVerifiedBy: vb})
		if _, _, err := t422uEmailRetryRequest(env); !errors.Is(err, errT422uEmailRetryVerifiedBy) {
			t.Errorf("request with verified_by %q: %v", vb, err)
		}
		if err := runT422uEmailRetry(context.Background(), env, f); !errors.Is(err, errT422uEmailRetryVerifiedBy) || f.calls != 0 {
			t.Errorf("verified_by %q: calls %d err %v", vb, f.calls, err)
		}
	}
}

func TestT422uEmailRetryHookCallsOnceAsTheMigrator(t *testing.T) {
	logs := captureSlog(t)
	for _, c := range []struct {
		ok     bool
		reason string
	}{{true, "retried"}, {true, "already_done"}, {false, "window_not_enforced"}, {false, "allowlist_empty"}, {false, "slots_missing"}} {
		f := &fakeT422uEmailRetrier{ok: c.ok, reason: c.reason}
		if err := runT422uEmailRetry(context.Background(), classAEnv(map[string]string{
			envT422uEmailRetry: "true", envT422uEmailRetryVerifiedBy: "  " + r101Fixture + " "}), f); err != nil {
			t.Fatalf("%s: %v", c.reason, err)
		}
		if f.calls != 1 || f.actor != "context_migrator" || f.vb != r101Fixture {
			t.Fatalf("%s: %+v", c.reason, f)
		}
	}
	for _, msg := range []string{"not_permitted", "retry_exhausted", "retry_not_eligible", "chain_verify_failure", "anchor_missing"} {
		f := &fakeT422uEmailRetrier{err: errors.New(msg)}
		if err := runT422uEmailRetry(context.Background(), classAEnv(map[string]string{
			envT422uEmailRetry: "true", envT422uEmailRetryVerifiedBy: r101Fixture}), f); err == nil {
			t.Fatalf("%s did not fail the job", msg)
		}
	}
	out := logs.String()
	if strings.Contains(out, "t279s938") || strings.Contains(out, "the owner card") ||
		!strings.Contains(out, "t422u_email_retry") || !strings.Contains(out, "reason=retried") && !strings.Contains(out, `"reason":"retried"`) {
		t.Fatalf("log: %s", out)
	}
}
