package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/migrations"
)

// version is stamped by the release build (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	setupLog()
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "migrate":
		err = cmdMigrate(ctx)
	case "mcp":
		err = cmdMCP(ctx)
	case "ingest":
		err = cmdIngest(ctx, os.Args[2:])
	case "process":
		err = cmdProcess(ctx, os.Args[2:])
	case "bridge":
		err = cmdBridge(ctx)
	case "worker":
		err = cmdWorker(ctx, os.Args[2:])
	case "pair":
		err = cmdPair(ctx, os.Args[2:])
	case "version":
		fmt.Println(version)
	case "devimap":
		err = cmdDevIMAP(ctx, os.Args[2:])
	case "health":
		err = cmdHealth(ctx)
	case "purge":
		err = cmdPurge(ctx, os.Args[2:])
	case "retention":
		err = cmdRetention(ctx, os.Args[2:])
	case "housekeeping":
		err = cmdHousekeeping(ctx, os.Args[2:])
	case "people-backfill":
		err = cmdPeopleBackfill(ctx, os.Args[2:])
	case "people-unmerge":
		err = cmdPeopleUnmerge(ctx, os.Args[2:])
	case "people-confirm":
		err = cmdPeopleConfirm(ctx, os.Args[2:])
	case "people-unconfirm":
		err = cmdPeopleUnconfirm(ctx, os.Args[2:])
	case "people-list-unconfirmed":
		err = cmdPeopleListUnconfirmed(ctx, os.Args[2:])
	case "approval-serve":
		err = cmdApprovalServe(ctx)
	case "approve-passkey":
		err = cmdApprovePasskey(ctx, os.Args[2:])
	case "outbox-control":
		err = cmdOutboxControl(ctx, os.Args[2:])
	case "outbox-item-state":
		err = cmdOutboxItemStateStdout(ctx, os.Args[2:])
	case "attach-stage":
		err = cmdAttachStage(ctx, os.Args[2:])
	case "notes-erase":
		err = cmdNotesErase(ctx, os.Args[2:])
	case "tidy-up":
		err = cmdTidyUp(ctx, os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		usage()
		os.Exit(2)
	}
	if code := exitCode(err); code != 0 {
		slog.Error("exit", "err", err)
		os.Exit(code)
	}
}

// exitPairRetry is the exit status of a `context pair` run whose QR codes ran
// out (EX_TEMPFAIL). The RUNBOOK supervisor loop restarts pair on this status
// only, so a persistent error (already paired, session locked by the running
// unit, no database) stops the loop instead of spinning (SA-447).
const exitPairRetry = 75

// exitCode maps a command's result to the process exit status: 0 for success
// or a clean SIGTERM/SIGINT (context.Canceled), exitPairRetry for a pairing
// QR timeout, 1 for anything else.
func exitCode(err error) int {
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		return 0
	case errors.Is(err, bridge.ErrPairTimeout):
		return exitPairRetry
	default:
		return 1
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `context-layer commands:

  migrate                 apply database migrations
  mcp                     serve the MCP server
  ingest --source email   pull one source (email, plaud, calendar, contacts, all)
                          --reset-checkpoint sets the email UID back to 0
                          --clear-quarantine-halt lets a source halted for quarantining (SA-445) pull again
                          (--source whatsapp --clear-quarantine-halt clears the bridge's halt only)
  process                 normalise landed items
  bridge                  run the WhatsApp bridge (never pairs; use pair)
  worker [--only=UNIT]    run the always-on worker under a supervisor (default: everything; optional split: whatsapp or sync)
  pair                    link the phone (by hand, as the context-worker user; QR to a 0600 file)
  version                 print the build version
  devimap                 local IMAP fixture server
  health                  print source health and exit 1 when a source is stale (never deletes)
  purge --source|--chat-jid|--email|--raw-id ...   delete one selector as context_retention
                          counts only unless --yes; --dry-run is explicit
  housekeeping --mode=observe|retention   the scheduled Cloud Run job: hourly observer, daily retention
  retention [--dry-run]   delete raw items older than RETENTION_DAYS_<SOURCE>, as context_retention
  people-backfill [--apply [--i-reviewed-the-dry-run --approver=NAME]]   (processor role) join stored WhatsApp senders to contacts by exact phone (MS-00a); dry run by default, counts only; --apply needs a matching dry run from the last 24 h
  people-unmerge --list | --merge-id=ID | --origin=backfill [--run=RUN_ID] [--since=RFC3339]  --approver=NAME --i-have-owner-yes   owner only (context_owner, DATABASE_URL_OWNER): split one recorded merge, or a whole run, exactly
  people-confirm --identity-id=ID | --kind=K (--value=V | IDENTITY_VALUE) --approver=NAME --i-have-owner-yes   owner only (context_owner): confirm one WhatsApp identity
  people-unconfirm --identity-id=ID --approver=NAME --i-have-owner-yes   owner only (context_owner): revoke one owner confirmation
  people-list-unconfirmed [--limit=N]   owner only (context_owner): identity id, display name, masked handle
  approval-serve   Option P approval service (APPROVAL_P_ENABLED, default off: /healthz only; context_approval role; no send credential)
  approve-passkey enrol|list|revoke   owner only (context_owner): passkey enrolment (off the agent box, real terminal, typed challenge, code shown only there)
  outbox-control status|enable|disable --channel=whatsapp|email [--reason=CODE]   owner only (context_owner, DATABASE_URL_OWNER): the send kill switch (default disabled; enable is only here; enable needs --approver=NAME --i-have-owner-yes)
  outbox-control class-a-status|class-a-open|class-a-close [--reason=CODE]   owner only: the class A pre-enable gate (closed by default; open needs --approver=NAME --i-have-owner-yes, a terminal and a typed challenge)
  outbox-item-state   read-only: print named columns of outbox.outbox_item_state() as context_retention (DATABASE_URL_RETENTION). Invoke via an args override on housekeeping-retain; do not use that job's default retention args
  attach-stage --file=PATH [--inline] [--bucket=NAME]   owner CLI (run with the owner's own ADC/gcloud user credentials; no DB): validate and stage a local file to the private GCS staging bucket (Route A) and print the Part JSON line for draft_email
  notes-erase --path=50-people/... --approver=NAME --i-have-owner-yes
  tidy-up [run|digest]    box tidy-up writer (grokbot:tidy-up); off unless RECONCILE_APPLY_ENABLED=true
                          purge one approved 50-people/ path from the notes index
                          (context_notes). Counts only unless --apply. Does not rewrite git history.

`)
}

func setupLog() {
	level := slog.LevelInfo
	switch os.Getenv("LOG_LEVEL") {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	var h slog.Handler
	opts := &slog.HandlerOptions{Level: level}
	if os.Getenv("LOG_FORMAT") == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(h))
}

func openStore(ctx context.Context) (*store.Store, config.Config, error) {
	return openStoreMax(ctx, store.JobMaxConns)
}

func openStoreMax(ctx context.Context, maxConns int32) (*store.Store, config.Config, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, cfg, err
	}
	st, err := openStoreAt(ctx, cfg, cfg.DatabaseURL, maxConns)
	return st, cfg, err
}

// openStoreAt opens url with a pool of at most maxConns and waits for the
// schema, as openStore does.
func openStoreAt(ctx context.Context, cfg config.Config, url string, maxConns int32) (*store.Store, error) {
	return openStoreRetry(ctx, cfg, func() (*store.Store, error) { return store.OpenMax(ctx, url, maxConns) })
}

// openStoreRetry opens with open, then waits for the schema
// (migrations.Ensure), retrying a database that is not ready for up to
// cfg.DBReadyWait.
func openStoreRetry(ctx context.Context, cfg config.Config, open func() (*store.Store, error)) (*store.Store, error) {
	deadline := time.Now().Add(cfg.DBReadyWait)
	var last error
	for {
		st, err := open()
		if err == nil {
			err = migrations.Ensure(ctx, st.Pool)
			if err == nil {
				return st, nil
			}
			st.Close()
		}
		last = err
		if !retryableDB(err) || cfg.DBReadyWait <= 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return nil, last
		}
		slog.Warn("database not ready", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// openMCPStoreAt is openStoreAt for the MCP service: store.OpenMCP instead
// of store.OpenMax, with the same migrations.Ensure and retry loop.
func openMCPStoreAt(ctx context.Context, cfg config.Config, url string) (*store.Store, error) {
	return openStoreRetry(ctx, cfg, func() (*store.Store, error) { return store.OpenMCP(ctx, url) })
}

func applyMigrations(ctx context.Context, url string) error {
	st, err := connectRetry(ctx, url, 2*time.Minute)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := migrations.Up(ctx, st.Pool); err != nil {
		return err
	}
	if err := migrations.GrantOpsIAMMembers(ctx, st.Pool); err != nil {
		return err
	}
	if err := migrations.AssertLimitedRoles(ctx, st.Pool); err != nil {
		return err
	}
	// Migration 042: the one notice self-test retry, only on NOTICE_SELFTEST_ALLOW_RETRY=true
	// (unset by default; see selftest_retry.go for the reviewed sequence).
	if err := runSelftestRetry(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 046: the class A open for allowlisted recipients, only on
	// CLASS_A_ALLOWLIST_OPEN=true (unset by default; see classa_allowlist.go).
	if err := runClassAAllowlistOpen(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 047: the email and whatsapp channel enable for the test window, only on
	// CHANNEL_ENABLE_ALLOWLIST=true (unset by default; see channel_allowlist.go).
	if err := runChannelEnableAllowlist(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 048: pre-approve the three hash-bound t422u slots, only on
	// T422U_SLOT_PREAPPROVE=true (unset by default; see t422u_preapprove.go).
	if err := runT422uSlotPreapprove(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 049: re-arm the three unclaimed t422u slots and re-enable email
	// and whatsapp, only on T422U_SLOT_REARM=true (unset by default; see t422u_rearm.go).
	if err := runT422uSlotRearm(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 052: retry the two failed t422u test emails once and enable email only,
	// only on T422U_EMAIL_RETRY=true (unset by default; see t422u_email_retry.go).
	if err := runT422uEmailRetry(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 053: the second, single-use retry of the two t422u test emails (email only),
	// only on T422U_EMAIL_RETRY2=true (unset by default; see t422u_email_retry2.go).
	if err := runT422uEmailRetry2(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 054: arm ONE more t422u test email (email only, single use),
	// only on T422U_EMAIL_TEST3=true (unset by default; see t422u_email_test3.go).
	if err := runT422uEmailTest3(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 055: the single-use MS-08c live test email (inline JPEG + PDF, email only),
	// only on MS08C_TEST=true (unset by default; see ms08c_test_hook.go).
	if err := runMS08cTest(ctx, os.Getenv, st); err != nil {
		return err
	}
	// Migration 056: one cloud live test after the 055 hook failed (same parts,
	// distinct subject). Only on MS08C_CLOUD_TEST=true (unset by default).
	return runMS08cCloudTest(ctx, os.Getenv, st)
}

func connectRetry(ctx context.Context, url string, wait time.Duration) (*store.Store, error) {
	deadline := time.Now().Add(wait)
	var last error
	for {
		st, err := store.OpenMax(ctx, url, store.MigrateMaxConns)
		if err == nil {
			return st, nil
		}
		last = err
		if !retryableDB(err) || wait <= 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return nil, last
		}
		slog.Warn("database not ready", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func retryableDB(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, migrations.ErrPending) || migrations.IsPrivilege(err) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "connect:") || strings.Contains(s, "ping:") || strings.Contains(s, "connection refused") || strings.Contains(s, "failed to connect")
}

// runLoop calls fn immediately and then on each interval until ctx is done.
// A failing fn is logged. The process exits 0 on SIGTERM so a deploy is clean.
func runLoop(ctx context.Context, once bool, interval time.Duration, fn func(context.Context) error) error {
	if err := fn(ctx); err != nil && once {
		return err
	} else if err != nil {
		slog.Error("run", "err", err)
	}
	if once {
		return nil
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("shutting down")
			return nil
		case <-t.C:
			if err := fn(ctx); err != nil && ctx.Err() == nil {
				slog.Error("run", "err", err)
			}
		}
	}
}
