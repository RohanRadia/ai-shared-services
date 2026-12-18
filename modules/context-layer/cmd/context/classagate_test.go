package main

import (
	"context"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

func gateOpen(t *testing.T) bool {
	t.Helper()
	st := testutil.OpenRole(t, "context_mcp", 2)
	g, err := st.ClassAGateGet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return g.Open
}

func openArgs(extra ...string) []string {
	return append([]string{"class-a-open", "--reason=owner_credential_provisioned", "--approver=Context Owner", "--i-have-owner-yes"}, extra...)
}

// AC11: opening class A is a terminal act with a typed challenge, owner credential only.
func TestClassAGateOpenRefusesWithoutATerminalAndNeedsTheChallenge(t *testing.T) {
	testutil.Store(t)
	ownerEnv(t)
	ctx := context.Background()
	useConsole(t, false, "open class-a K7M2QX deadbeef\n")
	if err := cmdOutboxControl(ctx, openArgs()); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("no TTY: %v", err)
	}
	// Flags are required even at a terminal.
	useConsole(t, true, "")
	if err := cmdOutboxControl(ctx, []string{"class-a-open", "--reason=x_y"}); err == nil || !strings.Contains(err.Error(), "--approver") {
		t.Fatalf("no approver: %v", err)
	}
	if err := cmdOutboxControl(ctx, []string{"class-a-open", "--reason=x_y", "--approver=the owner"}); err == nil || !strings.Contains(err.Error(), "--i-have-owner-yes") {
		t.Fatalf("no yes flag: %v", err)
	}
	tip := tipPrefix(t)
	for name, answer := range map[string]string{
		"empty":       "\n",
		"yes":         "yes\n",
		"wrong code":  "open class-a AAAAAA " + tip + "\n",
		"wrong tip":   "open class-a K7M2QX ffffffff\n",
		"enable line": "enable whatsapp K7M2QX " + tip + "\n",
	} {
		useConsole(t, true, answer)
		if err := cmdOutboxControl(ctx, openArgs()); err == nil {
			t.Errorf("%s: gate opened", name)
		}
		if gateOpen(t) {
			t.Fatalf("%s: gate is open", name)
		}
	}
	out := useConsole(t, true, "open class-a K7M2QX "+tip+"\n")
	if err := cmdOutboxControl(ctx, openArgs()); err != nil {
		t.Fatalf("correct challenge: %v", err)
	}
	if !gateOpen(t) {
		t.Fatal("gate did not open")
	}
	if !strings.Contains(out.String(), "K7M2QX") {
		t.Fatalf("challenge not shown: %s", out.String())
	}
}

func TestClassAGateOpenNeverFallsBackToAnotherRole(t *testing.T) {
	testutil.Store(t)
	ownerEnv(t)
	t.Setenv("DATABASE_URL_OWNER", "")
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_retention"))
	out := useConsole(t, true, "open class-a K7M2QX "+tipPrefix(t)+"\n")
	// R53-F2: the CLI itself refuses, before any challenge, and says why. The
	// database refusing a retention connection is the second layer, not the first.
	err := cmdOutboxControl(context.Background(), openArgs())
	if err == nil {
		t.Fatal("opened with no owner credential")
	}
	if !strings.Contains(err.Error(), "owner credential") {
		t.Fatalf("error does not name the owner credential: %v", err)
	}
	if strings.Contains(err.Error(), "not_permitted") || strings.Contains(out.String(), "Type this line") ||
		strings.Contains(out.String(), "K7M2QX") {
		t.Fatalf("a challenge was printed or the database was reached: %q %v", out.String(), err)
	}
	if gateOpen(t) {
		t.Fatal("gate opened through the retention role")
	}
}

// Closing is the fail-safe direction: no flags, no terminal; it may use the
// retention credential when there is no owner credential.
func TestClassAGateCloseNeedsNoFlagsAndFallsBack(t *testing.T) {
	admin := testutil.Store(t)
	ownerEnv(t)
	ctx := context.Background()
	own := testutil.OpenRole(t, "context_owner", 2)
	if _, err := own.ClassAGateSet(ctx, true, "owner_cli", "test_open"); err != nil {
		t.Fatal(err)
	}
	_ = admin
	useConsole(t, false, "")
	t.Setenv("DATABASE_URL_OWNER", "")
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_retention"))
	if err := cmdOutboxControl(ctx, []string{"class-a-close", "--reason=planned_close"}); err != nil {
		t.Fatalf("close: %v", err)
	}
	if gateOpen(t) {
		t.Fatal("gate still open")
	}
	if err := cmdOutboxControl(ctx, []string{"class-a-close"}); err == nil {
		t.Fatal("close without a reason accepted")
	}
	if err := cmdOutboxControl(ctx, []string{"class-a-bogus"}); err == nil {
		t.Fatal("unknown class-a action accepted")
	}
}
