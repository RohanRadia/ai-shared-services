package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Round 102 / t422u: the migrate hook for migration 053. The hook passes whatever verified_by
// the plan sets; r102Fixture stands in for the owner's fresh words (the real value is in the plan).

const r102Fixture = "the owner fresh yes for the second email attempt, 2 Dec 2026 Europe/London"

type fakeT422uEmailRetrier2 struct {
	calls     int
	actor, vb string
	ok        bool
	reason    string
	err       error
}

func (f *fakeT422uEmailRetrier2) T422uEmailRetry2(_ context.Context, actor, vb string) (bool, string, error) {
	f.calls++
	f.actor, f.vb = actor, vb
	return f.ok, f.reason, f.err
}

func TestT422uEmailRetry2HookIsOffUnlessExactlyTrue(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "True", "1", "yes", " true", "true "} {
		f := &fakeT422uEmailRetrier2{}
		if err := runT422uEmailRetry2(context.Background(), classAEnv(map[string]string{
			envT422uEmailRetry2: v, envT422uEmailRetry2VerifiedBy: r102Fixture}), f); err != nil || f.calls != 0 {
			t.Errorf("flag %q: calls %d err %v", v, f.calls, err)
		}
	}
	// No other migrate hook turns this one on (052's flag included), nor the reverse.
	f := &fakeT422uEmailRetrier2{}
	if err := runT422uEmailRetry2(context.Background(), classAEnv(map[string]string{
		envT422uEmailRetry: "true", envT422uEmailRetryVerifiedBy: r101Fixture,
		envT422uSlotRearm: "true", envT422uSlotRearmVerifiedBy: classAFixture,
		envT422uSlotPreapprove: "true", envT422uSlotPreapproveVerifiedBy: classAFixture,
		envChannelEnableAllowlist: "true", envChannelEnableAllowlistVerifiedBy: classAFixture}), f); err != nil || f.calls != 0 {
		t.Errorf("other flags reached the second email retry hook: calls %d err %v", f.calls, err)
	}
	on := classAEnv(map[string]string{envT422uEmailRetry2: "true", envT422uEmailRetry2VerifiedBy: r102Fixture})
	r1 := &fakeT422uEmailRetrier{}
	if err := runT422uEmailRetry(context.Background(), on, r1); err != nil || r1.calls != 0 {
		t.Errorf("retry2 flag reached the 052 hook: calls %d err %v", r1.calls, err)
	}
	r := &fakeT422uRearmer{}
	if err := runT422uSlotRearm(context.Background(), on, r); err != nil || r.calls != 0 {
		t.Errorf("retry2 flag reached the rearm hook: calls %d err %v", r.calls, err)
	}
	p := &fakeT422uPreapprover{}
	if err := runT422uSlotPreapprove(context.Background(), on, p); err != nil || p.calls != 0 {
		t.Errorf("retry2 flag reached the preapprove hook: calls %d err %v", p.calls, err)
	}
	c := &fakeChannelEnabler{}
	if err := runChannelEnableAllowlist(context.Background(), on, c); err != nil || c.calls != 0 {
		t.Errorf("retry2 flag reached the channel enable: calls %d err %v", c.calls, err)
	}
}

func TestT422uEmailRetry2HookNeedsVerifiedBy(t *testing.T) {
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		f := &fakeT422uEmailRetrier2{}
		env := classAEnv(map[string]string{envT422uEmailRetry2: "true", envT422uEmailRetry2VerifiedBy: vb})
		if _, _, err := t422uEmailRetry2Request(env); !errors.Is(err, errT422uEmailRetry2VerifiedBy) {
			t.Errorf("request with verified_by %q: %v", vb, err)
		}
		if err := runT422uEmailRetry2(context.Background(), env, f); !errors.Is(err, errT422uEmailRetry2VerifiedBy) || f.calls != 0 {
			t.Errorf("verified_by %q: calls %d err %v", vb, f.calls, err)
		}
	}
}

func TestT422uEmailRetry2HookCallsOnceAsTheMigrator(t *testing.T) {
	logs := captureSlog(t)
	for _, c := range []struct {
		ok     bool
		reason string
	}{{true, "retried2"}, {true, "already_done"}, {false, "window_not_enforced"}, {false, "allowlist_empty"},
		{false, "slots_missing"}, {false, "notice_queued"}} {
		f := &fakeT422uEmailRetrier2{ok: c.ok, reason: c.reason}
		if err := runT422uEmailRetry2(context.Background(), classAEnv(map[string]string{
			envT422uEmailRetry2: "true", envT422uEmailRetry2VerifiedBy: "  " + r102Fixture + " "}), f); err != nil {
			t.Fatalf("%s: %v", c.reason, err)
		}
		if f.calls != 1 || f.actor != "context_migrator" || f.vb != r102Fixture {
			t.Fatalf("%s: %+v", c.reason, f)
		}
	}
	for _, msg := range []string{"not_permitted", "retry_exhausted", "retry_not_eligible", "chain_verify_failure", "anchor_missing"} {
		f := &fakeT422uEmailRetrier2{err: errors.New(msg)}
		if err := runT422uEmailRetry2(context.Background(), classAEnv(map[string]string{
			envT422uEmailRetry2: "true", envT422uEmailRetry2VerifiedBy: r102Fixture}), f); err == nil {
			t.Fatalf("%s did not fail the job", msg)
		}
	}
	out := logs.String()
	if strings.Contains(out, "fresh yes") || strings.Contains(out, "2 Dec 2026") || !strings.Contains(out, "t422u_email_retry2") {
		t.Fatalf("log: %s", out)
	}
	for _, want := range []string{"retried2", "notice_queued"} {
		if !strings.Contains(out, "reason="+want) && !strings.Contains(out, `"reason":"`+want+`"`) {
			t.Fatalf("log lacks reason %s: %s", want, out)
		}
	}
}
