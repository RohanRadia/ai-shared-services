package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/attachgcs"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

// iCloudAuth holds the one login breaker every iCloud connection in this process
// shares: the IMAP IDLE puller and the mail dispatcher's SMTP and Reconcile
// Sent-folder logins (the send-time Sent copy has its own, Round 104). Apple
// counts a rejected login against the account whichever protocol made it, so
// the breaker does too (MS-03).
var iCloudAuth = &imap.Source{}

// mailPoll is how often the dispatcher looks for an approved row; mailGap is
// the pause after a send, so two sends are never back to back (the SQL caps
// are the hard limit; this is the no-burst behaviour).
const (
	mailPoll      = 15 * time.Second
	mailGap       = 30 * time.Second
	mailReconcile = time.Minute
)

// runMailDispatch is the mail dispatcher: a logical path inside this process,
// with no separate unit, service account or isolation (F04 / D9, residual
// R-VM). It is registered only when MAIL_DISPATCH_ENABLED=true and does nothing
// until the email control row is enabled by the owner and a real
// icloud-smtp-app-password version exists; neither is true by default. Not
// configured means wait for shutdown rather than restart in a loop.
func runMailDispatch(ctx context.Context, cfg config.Config) error {
	idle := func(why string) error {
		slog.Info("mail dispatcher not started", "reason", why)
		<-ctx.Done()
		return nil
	}
	if cfg.SendFromAddress == "" {
		return idle("SEND_FROM_ADDRESS is not set")
	}
	// SMTP_EHLO must be an IPv4 address literal (smtpsend.ValidateEHLO). Env
	// wins if set; otherwise the VM's public IPv4 (the one-to-one NAT address
	// Apple will see) is used. Terraform still does not put SMTP_EHLO on the
	// worker unit: that path is ForceNew.
	ehlo, err := smtpsend.EHLOFromEnv(os.Getenv)
	if err != nil {
		if lit := (worker.SMTPEhloGate{}).Literal(ctx); lit != "" {
			ehlo = lit
			err = nil
		}
	}
	if err != nil {
		return idle("SMTP_EHLO is not an IPv4 address literal")
	}
	st, _, release, err := acquireDispatchStores(ctx, cfg)
	if err != nil {
		if errors.Is(err, errDispatchRole) {
			return idle("dispatcher database role is not configured")
		}
		return fmt.Errorf("mail dispatcher store: %w", err)
	}
	defer release()

	src := imap.FromConfig(cfg)
	src.Credentials = worker.ICloudCredentials
	src.RefreshCredentials = worker.RefreshICloud
	src.ShareBreaker(iCloudAuth)
	sent := imap.SentFolderFallback
	attEnabled := cfg.AttachmentsEnabled
	var attFetcher attach.Fetcher
	if cfg.AttachStagingBucket != "" {
		attFetcher = &attachgcs.Fetcher{Bucket: cfg.AttachStagingBucket}
	}
	d := &maildispatch.Dispatcher{
		DB: st, Breaker: iCloudAuth, From: cfg.SendFromAddress, AppendSent: cfg.SMTPAppendSent,
		Attachments:        attFetcher,
		AttachmentsEnabled: &attEnabled,
		Mail:               maildispatch.IMAPMailbox{Src: src, Fallback: sent},
		// Round 104: the send-time Sent copy logs in with the SMTP credential
		// (the Creds below) on its own breaker, so the copy is filed even when the
		// puller's login fails. Mail stays the Reconcile path. ICLOUD_APPEND_SENT
		// (AppendSent) is still the on/off switch.
		SentCopy: maildispatch.NewLoginMailbox(cfg.IMAPHost, cfg.IMAPPort, cfg.IMAPTLS),
		SMTP:     smtpsend.Config{Host: cfg.SMTPHost, Port: cfg.SMTPPort, EHLO: ehlo},
		Creds: func(ctx context.Context) (string, string, error) {
			u, p, err := worker.SMTPCredentials(ctx, cfg.SendFromAddress)
			return u, p, err
		},
	}
	tick := time.NewTicker(mailPoll)
	defer tick.Stop()
	recon := time.NewTicker(mailReconcile)
	defer recon.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-recon.C:
			if _, _, err := d.Reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("mail reconcile failed", "err", err)
			}
		case <-tick.C:
			res, err := d.RunOnce(ctx)
			if err == nil && res.Code != "" && res.Code != "none" && res.Code != maildispatch.CodeDisabled {
				slog.Info("mail dispatch", "code", res.Code)
			}
			switch {
			case err != nil && !errors.Is(err, context.Canceled):
				slog.Warn("mail dispatch failed", "err", err)
			case res.Code == maildispatch.CodeSent || res.Code == maildispatch.CodeUnknown:
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(mailGap):
				}
			}
		}
	}
}

const store1 = 1

var errDispatchRole = errors.New("dispatcher database role is not configured")

// dispatchShared is the one pair of one-connection pools (the dispatcher role and
// the eligibility reader) that the mail dispatcher and the WhatsApp dispatcher
// share, so the budgeted store.DispatcherPoolMaxConns = 2 holds whichever of them
// run (MS-03 pins it, MS-04 keeps it). It is reference counted: the last release
// closes both.
var dispatchShared struct {
	sync.Mutex
	n          int
	disp, elig *store.Store
}

// acquireDispatchStores returns the shared dispatcher store, with class A
// eligibility attached. The claim re-asks class A eligibility, which reads the
// corpus: the dispatcher role cannot, the processor role can (read-only use).
// errDispatchRole means the dispatcher database role is not configured, which is
// the state of every deployment until the owner creates it.
func acquireDispatchStores(ctx context.Context, cfg config.Config) (disp, elig *store.Store, release func(), err error) {
	dispatchShared.Lock()
	defer dispatchShared.Unlock()
	if dispatchShared.n == 0 {
		dsn, err := worker.ResolveDSN(ctx, worker.RoleDispatcher)
		if err != nil {
			return nil, nil, nil, errDispatchRole
		}
		// OpenReady, not openStoreAt: context_dispatcher has no SELECT on
		// schema_migrations, so migrations.Ensure fails 42501 (R90). Same
		// pattern as context_approval (R65). The eligibility (processor)
		// pool still uses openStoreAt; that role has the grant.
		d, err := store.OpenReady(ctx, dsn, store1, cfg.DBReadyWait)
		if err != nil {
			if worker.IsAuthFailure(err) {
				worker.RefreshDSN(ctx, worker.RoleDispatcher)
			}
			return nil, nil, nil, err
		}
		pdsn, err := worker.ResolveDSN(ctx, worker.RoleProcessor)
		if err != nil {
			d.Close()
			return nil, nil, nil, fmt.Errorf("dispatcher eligibility: %w", err)
		}
		e, err := openStoreAt(ctx, cfg, pdsn, store1)
		if err != nil {
			d.Close()
			return nil, nil, nil, fmt.Errorf("dispatcher eligibility store: %w", err)
		}
		d.SetClassAEligibility(e)
		dispatchShared.disp, dispatchShared.elig = d, e
	}
	dispatchShared.n++
	var once sync.Once
	return dispatchShared.disp, dispatchShared.elig, func() {
		once.Do(func() {
			dispatchShared.Lock()
			defer dispatchShared.Unlock()
			dispatchShared.n--
			if dispatchShared.n == 0 {
				dispatchShared.disp.Close()
				dispatchShared.elig.Close()
				dispatchShared.disp, dispatchShared.elig = nil, nil
			}
		})
	}, nil
}
