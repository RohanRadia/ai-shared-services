package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// useConsole swaps the enable console for a fake terminal (or a pipe).
func useConsole(t *testing.T, tty bool, input string) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	old := newEnableConsole
	newEnableConsole = func() enableConsole {
		return enableConsole{
			In: strings.NewReader(input), Out: &out,
			IsTTY: func() bool { return tty },
			Code:  func() (string, error) { return "K7M2QX", nil },
		}
	}
	t.Cleanup(func() { newEnableConsole = old })
	return &out
}

func ownerEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL_OWNER", roleURL(t, "context_owner"))
	t.Setenv("DATABASE_URL_OWNER_FILE", "")
	t.Setenv("DATABASE_URL_OWNER_SECRET", "")
	t.Setenv("WORKER_SECRETS", "")
}

func enableArgs(extra ...string) []string {
	return append([]string{"enable", "--channel=whatsapp", "--reason=planned_enable", "--approver=Context Owner", "--i-have-owner-yes"}, extra...)
}

func channelOn(t *testing.T, ch string) bool {
	t.Helper()
	st := testutil.OpenRole(t, "context_mcp", 2)
	c, err := st.ControlGet(context.Background(), ch)
	if err != nil {
		t.Fatal(err)
	}
	return c.Enabled
}

func tipPrefix(t *testing.T) string {
	t.Helper()
	st := testutil.OpenRole(t, "context_retention", 2)
	res, err := st.AuditVerify(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Tip.RowHash[:8]
}

// SA-RPT-27 R51-F4: the flags alone are not enough. With every flag present and
// stdin not a terminal, enable is refused before it opens the database.
func TestOutboxControlEnableRefusesWithoutATerminal(t *testing.T) {
	testutil.Store(t)
	ownerEnv(t)
	// Even if a script pipes the exact challenge line, there is no TTY.
	useConsole(t, false, "enable whatsapp K7M2QX deadbeef\n")
	err := cmdOutboxControl(context.Background(), enableArgs())
	if err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("enable without a TTY: %v", err)
	}
	if channelOn(t, "whatsapp") {
		t.Fatal("enabled without a terminal")
	}
	// The refusal comes before any database access: no owner DSN is needed to see it.
	t.Setenv("DATABASE_URL_OWNER", "")
	if err := cmdOutboxControl(context.Background(), enableArgs()); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("no-TTY refusal should not depend on the database: %v", err)
	}
}

func TestOutboxControlEnableNeedsTheTypedChallenge(t *testing.T) {
	admin := testutil.Store(t)
	ownerEnv(t)
	ctx := context.Background()
	tip := tipPrefix(t)
	for name, answer := range map[string]string{
		"empty answer":    "\n",
		"just the flags":  "yes\n",
		"wrong code":      "enable whatsapp AAAAAA " + tip + "\n",
		"wrong tip":       "enable whatsapp K7M2QX ffffffff\n",
		"wrong channel":   "enable email K7M2QX " + tip + "\n",
		"no answer (EOF)": "",
	} {
		useConsole(t, true, answer)
		if err := cmdOutboxControl(ctx, enableArgs()); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if channelOn(t, "whatsapp") {
			t.Fatalf("%s: enabled", name)
		}
	}
	// Missing flags are refused before the prompt even with a terminal.
	out := useConsole(t, true, "enable whatsapp K7M2QX "+tip+"\n")
	for _, args := range [][]string{
		{"enable", "--channel=whatsapp", "--reason=planned_enable"},
		{"enable", "--channel=whatsapp", "--reason=planned_enable", "--approver=the owner"},
		{"enable", "--channel=whatsapp", "--reason=planned_enable", "--i-have-owner-yes"},
	} {
		if err := cmdOutboxControl(ctx, args); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
	if out.Len() != 0 {
		t.Fatalf("a prompt was shown before the flags were valid: %q", out.String())
	}
	// The right answer, at a terminal, enables and records the approver.
	out = useConsole(t, true, "enable whatsapp K7M2QX "+tip+"\n")
	stdout := captureStdout(t, func() error { return cmdOutboxControl(ctx, enableArgs()) })
	if !strings.Contains(stdout, `"enabled": true`) {
		t.Fatalf("stdout: %s", stdout)
	}
	if !channelOn(t, "whatsapp") {
		t.Fatal("not enabled")
	}
	prompt := out.String()
	if !strings.Contains(prompt, "K7M2QX") || !strings.Contains(prompt, tip) {
		t.Fatalf("the challenge must show the code and the chain tip:\n%s", prompt)
	}
	var actor, class string
	if err := admin.Pool.QueryRow(ctx, `SELECT actor, actor_class FROM send_audit.events WHERE event = 'kill_switch' ORDER BY id DESC LIMIT 1`).Scan(&actor, &class); err != nil {
		t.Fatal(err)
	}
	if actor != "context_owner" || class != "owner_cli" {
		t.Fatalf("audit actor %q class %q: the approver must be recorded", actor, class)
	}
}

// The challenge code comes from crypto/rand and is not guessable from a flag.
func TestChallengeCodeIsRandom(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		c, err := randomChallengeCode()
		if err != nil || len(c) != 6 || strings.ContainsAny(c, "01OIL") {
			t.Fatalf("code %q %v", c, err)
		}
		seen[c] = true
	}
	if len(seen) < 15 {
		t.Fatalf("codes repeat: %d distinct of 20", len(seen))
	}
}

// Disable and status are the fail-safe direction: no approval flags, no
// terminal, and they work with the retention credential when no owner
// credential is available. Enable never falls back.
func TestOutboxControlDisableNeedsNoFlagsNoTerminalAndFallsBack(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	owner := testutil.OpenRole(t, "context_owner", 2)
	if _, err := owner.ControlEnable(ctx, "email", "owner_example", "planned_enable"); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.ControlEnable(ctx, "whatsapp", "owner_example", "planned_enable"); err != nil {
		t.Fatal(err)
	}
	useConsole(t, false, "")
	// Owner credential present: disable works without any approval flag.
	ownerEnv(t)
	if err := cmdOutboxControl(ctx, []string{"disable", "--channel=email", "--reason=owner_stop"}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if channelOn(t, "email") {
		t.Fatal("email still enabled")
	}
	// No owner credential at all: the retention role (which may disable) is used.
	t.Setenv("DATABASE_URL_OWNER", "")
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_retention"))
	if err := cmdOutboxControl(ctx, []string{"disable", "--channel=whatsapp", "--reason=owner_stop"}); err != nil {
		t.Fatalf("disable via retention fallback: %v", err)
	}
	if channelOn(t, "whatsapp") {
		t.Fatal("whatsapp still enabled")
	}
	var class string
	if err := admin.Pool.QueryRow(ctx, `SELECT actor_class FROM send_audit.events WHERE event = 'kill_switch' ORDER BY id DESC LIMIT 1`).Scan(&class); err != nil || class != "system" {
		t.Fatalf("fallback audit class %q %v", class, err)
	}
	if err := cmdOutboxControl(ctx, []string{"status", "--channel=whatsapp"}); err != nil {
		t.Fatalf("status via fallback: %v", err)
	}
	// Enable has no fallback: with only the retention credential it fails even at a terminal.
	tip := tipPrefix(t)
	useConsole(t, true, "enable whatsapp K7M2QX "+tip+"\n")
	if err := cmdOutboxControl(ctx, enableArgs()); err == nil {
		t.Fatal("enable fell back to the retention role")
	}
	if channelOn(t, "whatsapp") {
		t.Fatal("enabled via fallback")
	}
}
