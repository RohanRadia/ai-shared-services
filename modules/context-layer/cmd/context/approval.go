package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/agentbox"
	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/approvalmail"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
)

// approvalPlan says what approval-serve starts for a configuration. With both flags off it
// opens no database and starts nothing. P (the passkey page and enrolment) and R (the card
// routes and the post-send notice mailer) are independent. Round 88: R on with P off opens the
// context_approval pool, runs the mailer and, when R is selectable (flag plus verified_by),
// serves /r/{token}, /r/{token}/tap and /static/*; /a/* and /enrol* stay 503 without P.
type approvalPlan struct{ OpenDB, ServeP, ServeR, Mailer bool }

func planApproval(cfg config.Config) approvalPlan {
	r := approval.RConfig{Enabled: cfg.ApprovalREnabled, VerifiedBy: cfg.ApprovalRVerifiedBy}
	return approvalPlan{
		OpenDB: cfg.ApprovalP || cfg.ApprovalREnabled,
		ServeP: cfg.ApprovalP,
		ServeR: r.Selectable(),
		Mailer: cfg.ApprovalREnabled,
	}
}

// approvalServer builds the HTTP server once the context_approval store is open. The DB and the
// R configuration are attached whenever the store is open (P or R); Enabled is the P surface
// only. The relying party (passkeys) is built only for P. With P off and R selectable the R
// POST origin list is APPROVAL_ORIGIN plus APPROVAL_EXTRA_ORIGINS, validated exactly as for the
// RP; an invalid list leaves the R surface unserved (503) and the mailer unaffected.
func approvalServer(cfg config.Config, plan approvalPlan, st *store.Store) (*approval.Server, error) {
	origins := append([]string{cfg.ApprovalOrigin}, cfg.ApprovalExtraOrigins...)
	srv := &approval.Server{
		Enabled: plan.ServeP, DB: st, Recheck: st.ClassAStillEligibleDraft,
		R: approval.RConfig{Enabled: cfg.ApprovalREnabled, VerifiedBy: cfg.ApprovalRVerifiedBy},
	}
	if plan.ServeP {
		rp, err := approval.NewRP(approval.RPConfig{RPID: cfg.ApprovalRPID, Origins: origins})
		if err != nil {
			return nil, err
		}
		srv.RP = rp
	}
	switch {
	case plan.ServeP:
		slog.Info("approval service: P served", "r", plan.ServeR)
	case plan.ServeR:
		if err := approval.ValidateRPConfig(approval.RPConfig{RPID: cfg.ApprovalRPID, Origins: origins}); err != nil {
			slog.Warn("approval service: P disabled; R HTTP not served, origin configuration invalid")
		} else {
			srv.ROrigins = origins
			slog.Info("approval service: P disabled, serving R HTTP (/r/*) and /healthz")
		}
	default:
		slog.Info("approval service: P disabled and R not selectable, answering /healthz only")
	}
	return srv, nil
}

// Fixed log messages for the start-up notice policy note (BUI-28 M4).
const (
	noticePolicyMsg           = "approval.notice.policy"
	noticePolicyMismatchMsg   = "approval.notice.policy_mismatch"
	noticePolicyUnreadableMsg = "approval.notice.policy_unreadable"
)

// noticePolicyNote logs, once at start, how APPROVAL_NOTICE_ENABLED (this service's mailer)
// compares with the database's notice policy (migration 059, outbox.notice_policy), which is
// what outbox_claim reads. It only logs: neither value is changed and nothing is refused.
//   - env on, policy not required: claims queue no notice, so the mailer has nothing to send.
//   - env off, policy required: every R claim queues a notice that nothing sends, and the next
//     card send waits (notice_unsent) until it is drained: the BUI-28 M4 stall.
func noticePolicyNote(ctx context.Context, envEnabled bool, read func(context.Context) (bool, error)) {
	required, err := read(ctx)
	switch {
	case err != nil:
		slog.Warn(noticePolicyUnreadableMsg, "env_enabled", envEnabled)
	case envEnabled && !required:
		slog.Warn(noticePolicyMismatchMsg, "env_enabled", true, "db_required", false,
			"effect", "claims queue no notice; the mailer has nothing to send")
	case !envEnabled && required:
		slog.Warn(noticePolicyMismatchMsg, "env_enabled", false, "db_required", true,
			"effect", "every R claim queues a notice nothing sends; card sends wait (notice_unsent)")
	default:
		slog.Info(noticePolicyMsg, "env_enabled", envEnabled, "db_required", required)
	}
}

// newNoticeMailer builds the R notice mailer (038, 040). The SMTP password is the dedicated
// approval-notice-smtp-password secret, mounted by Cloud Run as APPROVAL_NOTICE_SMTP_PASSWORD;
// the shared iCloud SMTP secret is never read on this path. EHLO is SMTP_EHLO (Terraform
// local.smtp_ehlo, the reserved NAT IPv4 as an address literal); empty or invalid fails closed.
func newNoticeMailer(cfg config.Config, q approvalmail.Queue) *approvalmail.Mailer {
	return approvalmail.New(q, approvalmail.Config{
		Enabled: cfg.ApprovalNoticeEnabled, To: cfg.ApprovalNoticeTo, From: cfg.ApprovalNoticeFrom,
		Host: cfg.SMTPHost, Port: cfg.SMTPPort, EHLO: os.Getenv("SMTP_EHLO"),
		Username: cfg.ApprovalNoticeSMTPUser, Password: os.Getenv("APPROVAL_NOTICE_SMTP_PASSWORD"),
	})
}

// cmdApprovalServe is the Option P approval service (MS-10): the Cloud Run HTTP
// service that renders a draft in full and verifies a passkey assertion. It holds no
// send credential and imports no send code. With APPROVAL_P_ENABLED and APPROVAL_R_ENABLED
// both unset (the default) it opens NO database connection, answers every route except
// /healthz with 503 and writes nothing. With either set it connects as context_approval only
// (anything else is refused) with a one-connection pool. P enables /a/* and /enrol*; a
// selectable R enables /r/* (Round 88: with or without P); the R post-send notice mailer runs
// whenever R is on, even with P off.
func cmdApprovalServe(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	plan := planApproval(cfg)
	srv := &approval.Server{Enabled: false}
	if plan.OpenDB {
		// R65 must-fix: context_approval has no privilege on schema_migrations, so the
		// migrator-aware open path (the schema version check) looped on 42501 and never bound
		// :8080. The ready check is SELECT 1; the role check follows.
		st, err := store.OpenReady(ctx, cfg.DatabaseURL, store.ApprovalPoolMaxConns, cfg.DBReadyWait)
		if err != nil {
			return err
		}
		defer st.Close()
		var who string
		if err := st.Pool.QueryRow(ctx, `SELECT session_user`).Scan(&who); err != nil || who != "context_approval" {
			return errors.New("approval-serve: DATABASE_URL must be the context_approval role")
		}
		st.SetClassAEligibility(st)
		noticePolicyNote(ctx, cfg.ApprovalNoticeEnabled, st.NoticePolicy)
		srv, err = approvalServer(cfg, plan, st)
		if err != nil {
			return err
		}
		if plan.Mailer {
			go newNoticeMailer(cfg, st).Run(ctx)
		}
	} else {
		slog.Info("approval service disabled: answering /healthz only")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	httpSrv := &http.Server{
		Addr: ":" + port, Handler: srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 1 << 16,
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("approval service listening", "p", plan.ServeP, "r", plan.ServeR)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shut)
	case err := <-errCh:
		return err
	}
}

// approvePasskeyDeps is the seam the owner command is tested through.
type approvePasskeyDeps struct {
	Open    func(ctx context.Context) (*store.Store, error)
	Console enableConsole
	Probe   agentbox.Probe
	Cfg     config.Config
	Out     io.Writer
}

// cmdApprovePasskey is the owner's passkey command (MS-10 AC8, AC18):
//
//	context approve-passkey enrol  --approver=NAME --i-have-owner-yes [--count=1|2]
//	context approve-passkey list
//	context approve-passkey revoke --id=UUID --reason=CODE --approver=NAME --i-have-owner-yes
//
// enrol and revoke have the same bar as `outbox-control enable`: the context_owner
// credential (DATABASE_URL_OWNER, no fallback), a real terminal, a typed challenge, and
// they refuse on a machine agents drive. enrol prints a one-time URL (the token is in
// the fragment) and a short code that is shown only here and typed on the phone page.
// The URL is opened on the owner's phone, never in a browser on this machine.
func cmdApprovePasskey(ctx context.Context, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return runApprovePasskey(ctx, args, approvePasskeyDeps{
		Open: openOwnerStore, Console: newEnableConsole(), Probe: agentbox.OS(), Cfg: cfg, Out: os.Stdout,
	})
}

func runApprovePasskey(ctx context.Context, args []string, d approvePasskeyDeps) error {
	if len(args) == 0 {
		return errors.New("approve-passkey: enrol, list or revoke")
	}
	action, rest := args[0], args[1:]
	fs := flag.NewFlagSet("approve-passkey "+action, flag.ContinueOnError)
	approver := fs.String("approver", "", "who is doing this")
	yes := fs.Bool("i-have-owner-yes", false, "the owner's explicit yes")
	count := fs.Int("count", 2, "enrol: passkeys this token allows (first key, then one same-sitting backup)")
	id := fs.String("id", "", "revoke: credential id from list")
	reason := fs.String("reason", "", "revoke: short code")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	switch action {
	case "list":
		st, err := d.Open(ctx)
		if err != nil {
			return err
		}
		defer st.Close()
		rows, err := st.PasskeyList(ctx)
		if err != nil {
			return err
		}
		out := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			out = append(out, map[string]any{"id": r.ID, "label": r.Label, "enrolled_at": r.EnrolledAt, "revoked_at": r.RevokedAt,
				"sign_count": r.SignCount, "cred_hash": r.CredHash})
		}
		return json.NewEncoder(d.Out).Encode(out)
	case "enrol", "revoke":
	default:
		return errors.New("approve-passkey: enrol, list or revoke")
	}
	cmd := "approve-passkey " + action
	who, err := requireApproval(cmd, *approver, *yes)
	if err != nil {
		return err
	}
	actor, err := auditActor(who)
	if err != nil {
		return err
	}
	// Off the agent box (AC18): refused here, before the owner credential is touched.
	if m := agentbox.Markers(d.Probe); len(m) > 0 {
		return fmt.Errorf("%s: refusing to run on a machine agents drive (%s). Passkey enrolment and revocation never run on the agent box: use your own machine, and open the enrolment URL on your phone", cmd, strings.Join(m, ", "))
	}
	if !d.Console.IsTTY() {
		return fmt.Errorf("%s: needs an interactive terminal; stdin is not a TTY, nothing changed", cmd)
	}
	switch action {
	case "enrol":
		if *count < 1 || *count > 2 {
			return errors.New("approve-passkey enrol: --count must be 1 or 2")
		}
		if err := approval.ValidateRPConfig(approval.RPConfig{RPID: d.Cfg.ApprovalRPID, Origins: append([]string{d.Cfg.ApprovalOrigin}, d.Cfg.ApprovalExtraOrigins...)}); err != nil {
			return fmt.Errorf("approve-passkey enrol: %w", err)
		}
	case "revoke":
		if !reasonFlag.MatchString(*reason) || *id == "" {
			return errors.New("approve-passkey revoke: --id and a short --reason code are required")
		}
	}
	st, err := d.Open(ctx)
	if err != nil {
		return fmt.Errorf("%s: needs the owner credential (DATABASE_URL_OWNER, the context_owner login): %w", cmd, err)
	}
	defer st.Close()
	res, err := st.AuditVerify(ctx, nil)
	if err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("%s: audit chain does not verify (%s)", cmd, res.Reason)
	}
	code, err := d.Console.Code()
	if err != nil {
		return err
	}
	tip := res.Tip.RowHash
	if len(tip) > 8 {
		tip = tip[:8]
	}
	want := fmt.Sprintf("%s %s %s", action, code, tip)
	if _, err := fmt.Fprintf(d.Console.Out, "%s a passkey.\nType this line exactly to continue:\n  %s\n> ", strings.ToUpper(action[:1])+action[1:], want); err != nil {
		return err
	}
	line, rerr := bufio.NewReader(d.Console.In).ReadString('\n')
	if rerr != nil && line == "" {
		return fmt.Errorf("%s: no answer to the challenge", cmd)
	}
	if strings.TrimSpace(line) != want {
		return fmt.Errorf("%s: challenge did not match; nothing changed", cmd)
	}
	if action == "revoke" {
		ok, err := st.PasskeyRevoke(ctx, *id, actor, *reason)
		if err != nil {
			return err
		}
		slog.Info("approve_passkey", "action", "revoke", "changed", ok)
		return json.NewEncoder(d.Out).Encode(map[string]any{"revoked": ok})
	}
	token, err := approval.NewLinkToken() // 32 random bytes, the same shape
	if err != nil {
		return err
	}
	th, err := approval.TokenHash(token)
	if err != nil {
		return err
	}
	enrolCode, err := approval.NewEnrolCode()
	if err != nil {
		return err
	}
	_, exp, needs, err := st.EnrolTokenCreate(ctx, th, approval.CodeHash(enrolCode), actor, *count, 10*time.Minute)
	if err != nil {
		return err
	}
	slog.Info("approve_passkey", "action", "enrol_token", "needs_assertion", needs) // never the token or the code
	// To the terminal only. The token is in the URL fragment; the code is not in the URL.
	if _, err := fmt.Fprintf(d.Console.Out, "\nOpen this on YOUR PHONE (not in a browser on this machine):\n  %s/enrol#%s\n\nThen type this code on the phone page:  %s\n\nExpires %s. %s\n",
		d.Cfg.ApprovalOrigin, token, approval.FormatCode(enrolCode), exp.UTC().Format("15:04 UTC"), enrolNote(needs, *count)); err != nil {
		return err
	}
	return nil
}

func enrolNote(needsAssertion bool, count int) string {
	if needsAssertion {
		return "A passkey already exists, so this adds ONE more and the phone first asks an existing passkey to sign."
	}
	if count == 2 {
		return "First key, then one backup in the same sitting."
	}
	return "One key."
}
