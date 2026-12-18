package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"

	"github.com/mattn/go-isatty"

	"github.com/example-org/ai-context-layer/internal/store"
)

// TipSource reads and advances the audit-tip anchor. Comparing the database
// chain with the last recorded tip is what makes a deleted tail row visible
// (C-07, D7).
//
// Production uses dbTipSource: the anchor lives in send_audit.tip_anchor,
// seeded by migration 025 with the genesis tip, read through outbox_tip_get and
// advanced only by outbox_tip_record, which verifies the chain itself and
// records the tip it verified (the caller supplies nothing). Both are
// SECURITY DEFINER functions that only context_retention may call. A missing
// anchor row is never "the first run": it is a failure that trips the channels.
// The off-DB send.audit.tip log line (400-day bucket) stays the second anchor
// against an attacker who can also rewrite the anchor row; it is not read back
// here (docs/RUNBOOK.md has a monthly manual comparison).
type TipSource interface {
	// Last returns the stored anchor, or store.OutboxAnchorMissing (as a
	// *store.OutboxError), or nil, nil for a source with none (treated as missing).
	Last(ctx context.Context) (*store.AuditTip, error)
	// Record verifies and advances the anchor to the verified tip.
	Record(ctx context.Context) (store.AuditTip, error)
}

type dbTipSource struct{ st *store.Store }

func (d dbTipSource) Last(ctx context.Context) (*store.AuditTip, error) { return d.st.AuditTipGet(ctx) }
func (d dbTipSource) Record(ctx context.Context) (store.AuditTip, error) {
	return d.st.AuditTipRecord(ctx)
}

// chainBroken logs send.audit.chain_broken, trips every channel and returns the
// job failure (so job_failed fires). Codes, ids and counts only.
func chainBroken(ctx context.Context, st *store.Store, reason string, badID int64, tip store.AuditTip) error {
	slog.Error("send.audit.chain_broken", "reason", reason, "bad_id", badID, "last_id", tip.LastID, "rows", tip.Rows)
	var firstErr error
	for _, ch := range []string{"whatsapp", "email"} {
		if _, tripErr := st.ControlTrip(ctx, ch, store.TripChainVerifyFail); tripErr != nil && firstErr == nil {
			firstErr = tripErr
		}
	}
	if firstErr != nil {
		return fmt.Errorf("send audit chain broken (%s); trip failed: %w", reason, firstErr)
	}
	return fmt.Errorf("send audit chain broken: %s", reason)
}

func isOutboxCode(err error, code string) bool {
	var oe *store.OutboxError
	return errors.As(err, &oe) && oe.Code == code
}

// sendAuditHousekeeping is the daily send-audit job (runs inside
// housekeeping --mode=retention as context_retention). Order matters: verify
// against the recorded tip, scrub outbox bodies and raw_mime, purge audit rows
// older than 400 days, verify again, then record the new tip and log one
// send.audit.tip line. Verifying before the purge means tampering in the range
// about to be purged is caught instead of laundered into the new chain base
// (Architect 51-r1 S2). A failed verification, or a missing anchor, trips every
// channel (chain_verify_failure), logs send.audit.chain_broken and fails the job
// so job_failed fires. Logs carry ids, counts and the row hash only: never a
// recipient, body or token.
func sendAuditHousekeeping(ctx context.Context, st *store.Store, src TipSource) error {
	prev, err := src.Last(ctx)
	if err != nil && !isOutboxCode(err, store.OutboxAnchorMissing) {
		return fmt.Errorf("send audit: last tip: %w", err)
	}
	if err != nil || prev == nil {
		return chainBroken(ctx, st, store.OutboxAnchorMissing, 0, store.AuditTip{})
	}
	verify := func() (bool, error) {
		res, err := st.AuditVerify(ctx, prev)
		if err != nil {
			return false, err
		}
		if res.OK {
			return true, nil
		}
		var badID int64
		if res.BadID != nil {
			badID = *res.BadID
		}
		return false, chainBroken(ctx, st, res.Reason, badID, res.Tip)
	}
	if ok, err := verify(); !ok {
		return err
	}
	scrubbed, err := st.OutboxPurgeBodies(ctx, 30)
	if err != nil {
		return err
	}
	purged, err := st.AuditPurge(ctx)
	if err != nil {
		if isOutboxCode(err, store.OutboxChainVerifyFailure) {
			return chainBroken(ctx, st, store.OutboxChainVerifyFailure, 0, *prev)
		}
		return err
	}
	if ok, err := verify(); !ok {
		return err
	}
	tip, err := src.Record(ctx)
	if err != nil {
		if isOutboxCode(err, store.OutboxChainVerifyFailure) || isOutboxCode(err, store.OutboxAnchorMissing) {
			return chainBroken(ctx, st, "record_"+errCode(err), 0, *prev)
		}
		return fmt.Errorf("send audit: record tip: %w", err)
	}
	// anchored is always true here: a missing anchor never reaches this line.
	slog.Info("send.audit.tip", "last_id", tip.LastID, "row_hash", tip.RowHash, "rows", tip.Rows, "anchored", true)
	slog.Info("send audit housekeeping", "bodies_scrubbed", scrubbed, "audit_purged", purged)
	return nil
}

func errCode(err error) string {
	var oe *store.OutboxError
	if errors.As(err, &oe) {
		return oe.Code
	}
	return "error"
}

var channelFlag = regexp.MustCompile(`^(whatsapp|email)$`)
var reasonFlag = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

// enableConsole is the seam for the interactive enable challenge. Production
// uses the real terminal on stdin and stderr; tests inject a fake TTY.
type enableConsole struct {
	In    io.Reader
	Out   io.Writer
	IsTTY func() bool
	Code  func() (string, error) // random challenge code
}

var newEnableConsole = func() enableConsole {
	return enableConsole{
		In:    os.Stdin,
		Out:   os.Stderr,
		IsTTY: func() bool { return isatty.IsTerminal(os.Stdin.Fd()) },
		Code:  randomChallengeCode,
	}
}

// Unambiguous alphabet: no 0/O, 1/I/L.
const challengeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

func randomChallengeCode() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("challenge code: %w", err)
	}
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = challengeAlphabet[int(c)%len(challengeAlphabet)]
	}
	return string(out), nil
}

var auditActorRe = regexp.MustCompile(`^[a-z0-9_.:-]{1,64}$`)

// auditActor turns the validated --approver text into the audit actor label
// (lower case, spaces to '_'). It is a label for the record, never a control
// (FF-MS-14): the gates are the owner credential, the terminal and the challenge.
func auditActor(approver string) (string, error) {
	a := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(approver), " ", "_"))
	if !auditActorRe.MatchString(a) {
		return "", errors.New("outbox-control enable: --approver cannot be recorded as an audit actor")
	}
	return a, nil
}

// confirmEnable is the typed challenge (SA-RPT-27 R51-F4): the operator must be
// at a terminal, read the random code and the current audit-chain tip off the
// screen, and type them back with the channel. A script that has only the flags
// cannot pass it. It is friction against an unattended or prompt-injected
// caller, not authorisation: the owner credential is the gate.
func confirmEnable(ctx context.Context, st *store.Store, con enableConsole, channel string) error {
	res, err := st.AuditVerify(ctx, nil)
	if err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("outbox-control enable: audit chain does not verify (%s)", res.Reason)
	}
	code, err := con.Code()
	if err != nil {
		return err
	}
	tip := res.Tip.RowHash
	if len(tip) > 8 {
		tip = tip[:8]
	}
	want := fmt.Sprintf("enable %s %s %s", channel, code, tip)
	if _, err := fmt.Fprintf(con.Out, "Enabling sending on %s.\nAudit chain: %d rows, tip id %d, tip hash %s...\nType this line exactly to continue:\n  %s\n> ",
		channel, res.Tip.Rows, res.Tip.LastID, tip, want); err != nil {
		return err
	}
	line, err := bufio.NewReader(con.In).ReadString('\n')
	if err != nil && line == "" {
		return errors.New("outbox-control enable: no answer to the challenge")
	}
	if strings.TrimSpace(line) != want {
		return errors.New("outbox-control enable: challenge did not match; nothing changed")
	}
	return nil
}

// openControlStore connects as context_owner. Only the fail-safe direction
// (disable, close, status) may fall back to context_retention, which holds
// EXECUTE on outbox_control_disable, the gate close and _get and nothing that
// enables or opens (Architect 51-r1 S5). enable and open never fall back: they are
// owner-only, and fail here, before any challenge is printed, when the owner
// credential is missing (R53-F2).
func openControlStore(ctx context.Context, action string) (*store.Store, error) {
	st, err := openOwnerStore(ctx)
	if err == nil {
		return st, nil
	}
	if action == "enable" || action == "open" {
		return nil, fmt.Errorf("outbox-control %s: needs the owner credential (DATABASE_URL_OWNER, the context_owner login): %w", action, err)
	}
	slog.Warn("outbox_control: owner credential unavailable, using the retention role", "action", action)
	return openRetentionStore(ctx)
}

// cmdOutboxControl is the owner's kill-switch command. enable connects as
// context_owner (DATABASE_URL_OWNER, resolved by worker.ResolveDSN(RoleOwner)
// like people-confirm: no fallback to any other role) and nobody else, needs an
// interactive terminal and a typed challenge, and records the approver name in
// the audit row. It is the only code path that can enable a channel; no MCP tool
// wraps it. A channel starts disabled and stays disabled across restarts until
// this runs. disable and status are the fail-safe direction: no flags, no
// terminal, and they fall back to the retention role (which may also disable)
// when no owner credential is available, so stopping never needs the
// highest-trust secret.
func cmdOutboxControl(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("outbox-control: status, enable or disable")
	}
	action, rest := args[0], args[1:]
	if strings.HasPrefix(action, "class-a-") {
		if action != "class-a-status" && action != "class-a-open" && action != "class-a-close" {
			return errors.New("outbox-control: class-a-status, class-a-open or class-a-close")
		}
		return cmdClassAGate(ctx, action, rest)
	}
	fs := flag.NewFlagSet("outbox-control", flag.ContinueOnError)
	channel := fs.String("channel", "", "whatsapp or email")
	reason := fs.String("reason", "", "short code (a-z, 0-9, _), required for enable and disable")
	approver := fs.String("approver", "", "enable: who approved it")
	yes := fs.Bool("i-have-owner-yes", false, "enable: the owner's explicit yes")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if !channelFlag.MatchString(*channel) {
		return errors.New("outbox-control: --channel must be whatsapp or email")
	}
	if action != "status" && action != "enable" && action != "disable" {
		return errors.New("outbox-control: status, enable or disable")
	}
	if action != "status" && !reasonFlag.MatchString(*reason) {
		return errors.New("outbox-control: --reason must be a short code like planned_enable")
	}
	actor := "owner_cli"
	con := newEnableConsole()
	if action == "enable" {
		who, err := requireApproval("outbox-control enable", *approver, *yes)
		if err != nil {
			return err
		}
		if actor, err = auditActor(who); err != nil {
			return err
		}
		if !con.IsTTY() {
			return errors.New("outbox-control enable: needs an interactive terminal; stdin is not a TTY, nothing changed")
		}
	}
	st, err := openControlStore(ctx, action)
	if err != nil {
		return err
	}
	defer st.Close()
	switch action {
	case "enable":
		if err := confirmEnable(ctx, st, con, *channel); err != nil {
			return err
		}
		changed, err := st.ControlEnable(ctx, *channel, actor, *reason)
		if err != nil {
			return err
		}
		slog.Info("outbox_control", "channel", *channel, "action", "enable", "changed", changed)
	case "disable":
		changed, err := st.ControlDisable(ctx, *channel, actor, *reason)
		if err != nil {
			return err
		}
		slog.Info("outbox_control", "channel", *channel, "action", "disable", "changed", changed)
	}
	c, err := st.ControlGet(ctx, *channel)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"channel": c.Channel, "enabled": c.Enabled, "reason": c.Reason, "tripped": c.TrippedCode, "consecutive_errors": c.ConsecutiveErrors})
}
