package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Round 86 / t422u: the migrate hook for migration 047. classAFixture (the t422u verified_by) is
// shared with classa_allowlist_test.go; the hook passes whatever verified_by the plan sets.

type fakeChannelEnabler struct {
	calls     int
	actor, vb string
	ok        bool
	reason    string
	err       error
}

func (f *fakeChannelEnabler) ControlEnableAllowlist(_ context.Context, actor, vb string) (bool, string, error) {
	f.calls++
	f.actor, f.vb = actor, vb
	return f.ok, f.reason, f.err
}

func TestChannelEnableHookIsOffUnlessExactlyTrue(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "True", "1", "yes", " true", "true "} {
		f := &fakeChannelEnabler{}
		if err := runChannelEnableAllowlist(context.Background(), classAEnv(map[string]string{
			envChannelEnableAllowlist: v, envChannelEnableAllowlistVerifiedBy: classAFixture}), f); err != nil || f.calls != 0 {
			t.Errorf("flag %q: calls %d err %v", v, f.calls, err)
		}
	}
	// The class A flag does not turn on the channel enable, nor the reverse.
	f := &fakeChannelEnabler{}
	if err := runChannelEnableAllowlist(context.Background(), classAEnv(map[string]string{
		envClassAAllowlistOpen: "true", envClassAAllowlistOpenVerifiedBy: classAFixture}), f); err != nil || f.calls != 0 {
		t.Errorf("class A flag reached the channel enable: calls %d err %v", f.calls, err)
	}
	o := &fakeOpener{}
	if err := runClassAAllowlistOpen(context.Background(), classAEnv(map[string]string{
		envChannelEnableAllowlist: "true", envChannelEnableAllowlistVerifiedBy: classAFixture}), o); err != nil || o.calls != 0 {
		t.Errorf("channel flag reached the class A open: calls %d err %v", o.calls, err)
	}
}

func TestChannelEnableHookNeedsVerifiedBy(t *testing.T) {
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		f := &fakeChannelEnabler{}
		env := classAEnv(map[string]string{envChannelEnableAllowlist: "true", envChannelEnableAllowlistVerifiedBy: vb})
		if _, _, err := channelEnableAllowlistRequest(env); !errors.Is(err, errChannelEnableAllowlistVerifiedBy) {
			t.Errorf("request with verified_by %q: %v", vb, err)
		}
		err := runChannelEnableAllowlist(context.Background(), env, f)
		if !errors.Is(err, errChannelEnableAllowlistVerifiedBy) || f.calls != 0 {
			t.Errorf("verified_by %q: calls %d err %v", vb, f.calls, err)
		}
	}
}

func TestChannelEnableHookCallsOnceAsTheMigrator(t *testing.T) {
	logs := captureSlog(t)
	for _, c := range []struct {
		ok     bool
		reason string
	}{{true, "opened"}, {true, "already_enabled"}, {false, "window_not_enforced"}, {false, "allowlist_empty"}} {
		f := &fakeChannelEnabler{ok: c.ok, reason: c.reason}
		if err := runChannelEnableAllowlist(context.Background(), classAEnv(map[string]string{
			envChannelEnableAllowlist: "true", envChannelEnableAllowlistVerifiedBy: "  " + classAFixture + " "}), f); err != nil {
			t.Fatalf("%s: %v", c.reason, err)
		}
		if f.calls != 1 || f.actor != "context_migrator" || f.vb != classAFixture {
			t.Fatalf("%s: %+v", c.reason, f)
		}
	}
	for _, msg := range []string{"not_permitted", "chain_verify_failure", "anchor_missing"} {
		f := &fakeChannelEnabler{err: errors.New(msg)}
		if err := runChannelEnableAllowlist(context.Background(), classAEnv(map[string]string{
			envChannelEnableAllowlist: "true", envChannelEnableAllowlistVerifiedBy: classAFixture}), f); err == nil {
			t.Fatalf("%s did not fail the job", msg)
		}
	}
	if out := logs.String(); strings.Contains(out, "t422u") || strings.Contains(out, "Engineering Lead chat") ||
		!strings.Contains(out, "already_enabled") || !strings.Contains(out, "channel_enable_allowlist") {
		t.Fatalf("log: %s", out)
	}
}
