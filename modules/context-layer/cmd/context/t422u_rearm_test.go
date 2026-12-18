package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Round 91 / t422u: the migrate hook for migration 049. classAFixture (the t422u verified_by)
// is shared; the hook passes whatever verified_by the plan sets.

type fakeT422uRearmer struct {
	calls     int
	actor, vb string
	ok        bool
	reason    string
	err       error
}

func (f *fakeT422uRearmer) T422uSlotRearm(_ context.Context, actor, vb string) (bool, string, error) {
	f.calls++
	f.actor, f.vb = actor, vb
	return f.ok, f.reason, f.err
}

func TestT422uRearmHookIsOffUnlessExactlyTrue(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "True", "1", "yes", " true", "true "} {
		f := &fakeT422uRearmer{}
		if err := runT422uSlotRearm(context.Background(), classAEnv(map[string]string{
			envT422uSlotRearm: v, envT422uSlotRearmVerifiedBy: classAFixture}), f); err != nil || f.calls != 0 {
			t.Errorf("flag %q: calls %d err %v", v, f.calls, err)
		}
	}
	// The other migrate hooks do not turn this one on, nor the reverse.
	f := &fakeT422uRearmer{}
	if err := runT422uSlotRearm(context.Background(), classAEnv(map[string]string{
		envT422uSlotPreapprove: "true", envT422uSlotPreapproveVerifiedBy: classAFixture,
		envChannelEnableAllowlist: "true", envChannelEnableAllowlistVerifiedBy: classAFixture}), f); err != nil || f.calls != 0 {
		t.Errorf("other flags reached the rearm hook: calls %d err %v", f.calls, err)
	}
	p := &fakeT422uPreapprover{}
	if err := runT422uSlotPreapprove(context.Background(), classAEnv(map[string]string{
		envT422uSlotRearm: "true", envT422uSlotRearmVerifiedBy: classAFixture}), p); err != nil || p.calls != 0 {
		t.Errorf("rearm flag reached the preapprove hook: calls %d err %v", p.calls, err)
	}
	c := &fakeChannelEnabler{}
	if err := runChannelEnableAllowlist(context.Background(), classAEnv(map[string]string{
		envT422uSlotRearm: "true", envT422uSlotRearmVerifiedBy: classAFixture}), c); err != nil || c.calls != 0 {
		t.Errorf("rearm flag reached the channel enable: calls %d err %v", c.calls, err)
	}
}

func TestT422uRearmHookNeedsVerifiedBy(t *testing.T) {
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		f := &fakeT422uRearmer{}
		env := classAEnv(map[string]string{envT422uSlotRearm: "true", envT422uSlotRearmVerifiedBy: vb})
		if _, _, err := t422uSlotRearmRequest(env); !errors.Is(err, errT422uSlotRearmVerifiedBy) {
			t.Errorf("request with verified_by %q: %v", vb, err)
		}
		err := runT422uSlotRearm(context.Background(), env, f)
		if !errors.Is(err, errT422uSlotRearmVerifiedBy) || f.calls != 0 {
			t.Errorf("verified_by %q: calls %d err %v", vb, f.calls, err)
		}
	}
}

func TestT422uRearmHookCallsOnceAsTheMigrator(t *testing.T) {
	logs := captureSlog(t)
	for _, c := range []struct {
		ok     bool
		reason string
	}{{true, "rearmed"}, {true, "already_done"}, {false, "window_not_enforced"}, {false, "allowlist_empty"}, {false, "slots_missing"}} {
		f := &fakeT422uRearmer{ok: c.ok, reason: c.reason}
		if err := runT422uSlotRearm(context.Background(), classAEnv(map[string]string{
			envT422uSlotRearm: "true", envT422uSlotRearmVerifiedBy: "  " + classAFixture + " "}), f); err != nil {
			t.Fatalf("%s: %v", c.reason, err)
		}
		if f.calls != 1 || f.actor != "context_migrator" || f.vb != classAFixture {
			t.Fatalf("%s: %+v", c.reason, f)
		}
	}
	for _, msg := range []string{"not_permitted", "slot_claimed", "cancel_failed", "chain_verify_failure", "anchor_missing"} {
		f := &fakeT422uRearmer{err: errors.New(msg)}
		if err := runT422uSlotRearm(context.Background(), classAEnv(map[string]string{
			envT422uSlotRearm: "true", envT422uSlotRearmVerifiedBy: classAFixture}), f); err == nil {
			t.Fatalf("%s did not fail the job", msg)
		}
	}
	if out := logs.String(); strings.Contains(out, "t422u, 1 Dec") || strings.Contains(out, "Engineering Lead chat") ||
		!strings.Contains(out, "already_done") || !strings.Contains(out, "t422u_slot_rearm") {
		t.Fatalf("log: %s", out)
	}
}
