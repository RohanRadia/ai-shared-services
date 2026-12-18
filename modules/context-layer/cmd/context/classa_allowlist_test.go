package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The t422u fixture; the hook passes whatever verified_by the plan sets.
const classAFixture = "Engineering Lead chat t422u, 1 Dec 2026 10:21 Europe/London"

type fakeOpener struct {
	calls     int
	actor, vb string
	ok        bool
	reason    string
	err       error
}

func (f *fakeOpener) ClassAGateOpenAllowlist(_ context.Context, actor, vb string) (bool, string, error) {
	f.calls++
	f.actor, f.vb = actor, vb
	return f.ok, f.reason, f.err
}

func classAEnv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestClassAAllowlistHookIsOffUnlessExactlyTrue(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "True", "1", "yes", " true", "true "} {
		f := &fakeOpener{}
		if err := runClassAAllowlistOpen(context.Background(), classAEnv(map[string]string{
			envClassAAllowlistOpen: v, envClassAAllowlistOpenVerifiedBy: classAFixture}), f); err != nil || f.calls != 0 {
			t.Errorf("flag %q: calls %d err %v", v, f.calls, err)
		}
	}
}

func TestClassAAllowlistHookNeedsVerifiedBy(t *testing.T) {
	for _, vb := range []string{"", "  ", "ab", "a\nb", "a\rb", strings.Repeat("x", 201)} {
		f := &fakeOpener{}
		err := runClassAAllowlistOpen(context.Background(), classAEnv(map[string]string{
			envClassAAllowlistOpen: "true", envClassAAllowlistOpenVerifiedBy: vb}), f)
		if !errors.Is(err, errClassAAllowlistVerifiedBy) || f.calls != 0 {
			t.Errorf("verified_by %q: calls %d err %v", vb, f.calls, err)
		}
	}
}

func TestClassAAllowlistHookCallsOnceAsTheMigrator(t *testing.T) {
	logs := captureSlog(t)
	for _, c := range []struct {
		ok     bool
		reason string
	}{{true, "opened"}, {true, "already_open"}, {false, "window_not_enforced"}} {
		f := &fakeOpener{ok: c.ok, reason: c.reason}
		if err := runClassAAllowlistOpen(context.Background(), classAEnv(map[string]string{
			envClassAAllowlistOpen: "true", envClassAAllowlistOpenVerifiedBy: classAFixture}), f); err != nil {
			t.Fatalf("%s: %v", c.reason, err)
		}
		if f.calls != 1 || f.actor != "context_migrator" || f.vb != classAFixture {
			t.Fatalf("%s: %+v", c.reason, f)
		}
	}
	f := &fakeOpener{err: errors.New("not_permitted")}
	if err := runClassAAllowlistOpen(context.Background(), classAEnv(map[string]string{
		envClassAAllowlistOpen: "true", envClassAAllowlistOpenVerifiedBy: classAFixture}), f); err == nil {
		t.Fatal("a SQL error did not fail the job")
	}
	if out := logs.String(); strings.Contains(out, "t422u") || !strings.Contains(out, "already_open") {
		t.Fatalf("log: %s", out)
	}
}
