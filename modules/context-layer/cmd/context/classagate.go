package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strings"
)

// The class A pre-enable gate (MS-02, AC11). Class A is the lowest-risk send
// class and the only one the owner-approver token may approve, and it trusts
// owner confirmations (identities.owner_confirmed_at). The gate is a database
// row, closed by default: while it is closed the policy engine returns class B
// for everything that would be class A (reason class_a_gate_closed).
//
// the owner opens it only after the owner credential is provisioned by hand
// (docs/RUNBOOK.md "Owner credential"), or after he records a risk acceptance
// in his own words next to D9. Opening is owner-only: DATABASE_URL_OWNER, the
// context_owner role (the database refuses any other session user), a real
// terminal, a typed challenge and --approver / --i-have-owner-yes (attestation,
// not authorisation). Closing is the fail-safe direction: no flags and no
// terminal, and it falls back to the retention role like `outbox-control
// disable`. No MCP tool reaches either.
//
//	context outbox-control class-a-status
//	context outbox-control class-a-open  --reason=CODE --approver=NAME --i-have-owner-yes
//	context outbox-control class-a-close --reason=CODE
func cmdClassAGate(ctx context.Context, action string, args []string) error {
	fs := flag.NewFlagSet("outbox-control "+action, flag.ContinueOnError)
	reason := fs.String("reason", "", "short code (a-z, 0-9, _), required for open and close")
	approver := fs.String("approver", "", "open: who approved it")
	yes := fs.Bool("i-have-owner-yes", false, "open: the owner's explicit yes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if action != "class-a-status" && !reasonFlag.MatchString(*reason) {
		return errors.New("outbox-control: --reason must be a short code like owner_credential_provisioned")
	}
	actor := "owner_cli"
	con := newEnableConsole()
	if action == "class-a-open" {
		who, err := requireApproval("outbox-control class-a-open", *approver, *yes)
		if err != nil {
			return err
		}
		if actor, err = auditActor(who); err != nil {
			return err
		}
		if !con.IsTTY() {
			return errors.New("outbox-control class-a-open: needs an interactive terminal; stdin is not a TTY, nothing changed")
		}
	}
	st, err := openControlStore(ctx, strings.TrimPrefix(action, "class-a-"))
	if err != nil {
		return err
	}
	defer st.Close()
	switch action {
	case "class-a-open":
		res, err := st.AuditVerify(ctx, nil)
		if err != nil {
			return err
		}
		if !res.OK {
			return fmt.Errorf("outbox-control class-a-open: audit chain does not verify (%s)", res.Reason)
		}
		code, err := con.Code()
		if err != nil {
			return err
		}
		tip := res.Tip.RowHash
		if len(tip) > 8 {
			tip = tip[:8]
		}
		want := fmt.Sprintf("open class-a %s %s", code, tip)
		if _, err := fmt.Fprintf(con.Out, "Opening class A (the owner-approved send class).\nOnly do this once the owner credential is provisioned or the risk is accepted in your own words.\nType this line exactly to continue:\n  %s\n> ", want); err != nil {
			return err
		}
		line, rerr := bufio.NewReader(con.In).ReadString('\n')
		if rerr != nil && line == "" {
			return errors.New("outbox-control class-a-open: no answer to the challenge")
		}
		if strings.TrimSpace(line) != want {
			return errors.New("outbox-control class-a-open: challenge did not match; nothing changed")
		}
		changed, err := st.ClassAGateSet(ctx, true, actor, *reason)
		if err != nil {
			return err
		}
		slog.Info("outbox_control", "gate", "class_a", "action", "open", "changed", changed)
	case "class-a-close":
		changed, err := st.ClassAGateSet(ctx, false, actor, *reason)
		if err != nil {
			return err
		}
		slog.Info("outbox_control", "gate", "class_a", "action", "close", "changed", changed)
	}
	g, err := st.ClassAGateGet(ctx)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"gate": "class_a", "open": g.Open, "reason": g.Reason})
}
