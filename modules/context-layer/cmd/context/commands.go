package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/devimap"
	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mcp"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/sources/caldav"
	"github.com/example-org/ai-context-layer/internal/sources/carddav"
	"github.com/example-org/ai-context-layer/internal/sources/dav"
	imap "github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/sources/plaud"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/migrations"
)

func cmdMigrate(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Refuse a malformed retry request before anything is applied.
	if _, _, err := selftestRetryRequest(os.Getenv); err != nil {
		return err
	}
	if _, _, err := classAAllowlistRequest(os.Getenv); err != nil {
		return err
	}
	if _, _, err := channelEnableAllowlistRequest(os.Getenv); err != nil {
		return err
	}
	if _, _, err := t422uSlotPreapproveRequest(os.Getenv); err != nil {
		return err
	}
	if _, _, err := t422uSlotRearmRequest(os.Getenv); err != nil {
		return err
	}
	if _, _, err := t422uEmailRetryRequest(os.Getenv); err != nil {
		return err
	}
	if _, _, err := t422uEmailRetry2Request(os.Getenv); err != nil {
		return err
	}
	if _, _, err := t422uEmailTest3Request(os.Getenv); err != nil {
		return err
	}
	if _, _, _, err := ms08cTestRequest(os.Getenv); err != nil {
		return err
	}
	if _, _, _, err := ms08cCloudTestRequest(os.Getenv); err != nil {
		return err
	}
	if err := applyMigrations(ctx, cfg.DatabaseURL); err != nil {
		if cfg.DatabaseURLBootstrap == "" || !migrations.IsPrivilege(err) {
			return err
		}
		slog.Warn("database role cannot apply DDL; retrying with the bootstrap role")
		if err := applyMigrations(ctx, cfg.DatabaseURLBootstrap); err != nil {
			return err
		}
		slog.Info("migrations applied with the bootstrap role")
		return nil
	}
	slog.Info("migrations applied")
	return nil
}

func cmdMCP(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// BUI-25: the MCP query pool (store.MCPQueryMaxConns) plus the /readyz
	// probe connection, both with the cancel-request context handler and the
	// 25 s statement_timeout (store.OpenMCP).
	st, err := openMCPStoreAt(ctx, cfg, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	st.Probe.Start(ctx)
	auth, err := mcp.ParseAuth(cfg.MCPAuthToken, cfg.MCPAuthTokens, cfg.MCPRatePerMin, cfg.MCPIPRatePerMin, cfg.MCPMaxBodyBytes)
	if err != nil {
		return err
	}
	emb, err := embed.New(cfg)
	if err != nil {
		return err
	}
	srv := mcp.New(st, emb, auth)
	if err := srv.SetSendConfig(cfg.SendFromAddress, cfg.OwnerEmails); err != nil {
		return err
	}
	srv.SetAttachmentsEnabled(cfg.AttachmentsEnabled)
	if notesEmb, _, nerr := notes.NewQueryEmbedder(nil, store.NewLedger(st)); nerr != nil {
		return nerr
	} else {
		srv.NotesEmbedder = notesEmb
	}
	if cfg.MCPTokensSecret != "" && cfg.MCPTokensRefresh > 0 {
		go srv.RefreshTokens(ctx, cfg.MCPTokensSecret, cfg.MCPTokensRefresh)
	}
	httpSrv := &http.Server{
		Addr:              cfg.MCPAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("mcp listening", "addr", cfg.MCPAddr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		slog.Info("mcp shutting down")
		return httpSrv.Shutdown(shut)
	case err := <-errCh:
		return err
	}
}

func cmdIngest(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	source := fs.String("source", "email", "email, plaud, calendar, contacts, or all")
	once := fs.Bool("once", true, "pull once and exit")
	loop := fs.Bool("loop", false, "keep pulling until SIGTERM")
	interval := fs.Duration("interval", 15*time.Minute, "delay between pulls when --loop is set")
	reset := fs.Bool("reset-checkpoint", false, "email only: set the stored UID to 0 for the current UIDVALIDITY, then pull")
	clearHalt := fs.Bool("clear-quarantine-halt", false, "after reviewing the quarantine, let a halted source pull again")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, cfg, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	if *source == "whatsapp" {
		// The bridge has no puller; ingest can only clear its quarantine
		// halt (SA-445 R3). It never pulls or touches the session.
		if !*clearHalt {
			return fmt.Errorf("source whatsapp: only --clear-quarantine-halt is supported here")
		}
		if err := st.ClearQuarantineHalt(ctx, "whatsapp"); err != nil {
			return err
		}
		slog.Info("quarantine halt cleared", "source", "whatsapp")
		return nil
	}
	pullers, err := pullersFor(cfg, *source)
	if err != nil {
		return err
	}
	for _, p := range pullers {
		if d, ok := p.(*dav.Puller); ok {
			d.Deleter = st
		}
		if s, ok := p.(*imap.Source); ok {
			imap.BindAcknowledgements(s, st)
			if cfg.IMAPMailboxSyncEnabled { // MS-11c, default off
				imap.BindMailboxSync(s, st)
			}
		}
	}
	if *clearHalt {
		for _, p := range pullers {
			if err := st.ClearQuarantineHalt(ctx, p.Name()); err != nil {
				return err
			}
			slog.Info("quarantine halt cleared", "source", p.Name())
		}
	}
	if *reset {
		if err := resetEmailCheckpoint(ctx, st, pullers); err != nil {
			return err
		}
	}
	runner := &ingest.Runner{Store: st}
	return runLoop(ctx, *once && !*loop, *interval, func(ctx context.Context) error {
		return runner.RunAll(ctx, pullers...)
	})
}

func pullersFor(cfg config.Config, source string) ([]ingest.Puller, error) {
	all := []ingest.Puller{
		imap.FromConfig(cfg),
		plaud.FromConfig(cfg),
		caldav.FromConfig(cfg),
		carddav.FromConfig(cfg),
	}
	if source == "all" {
		return all, nil
	}
	for _, p := range all {
		if p.Name() == source {
			return []ingest.Puller{p}, nil
		}
	}
	return nil, fmt.Errorf("unknown source %q (email, plaud, calendar, contacts, all)", source)
}

// resetEmailCheckpoint zeroes the landed UID for the current UIDVALIDITY, clears
// the poison list and the degraded flag.
// The pull that follows writes a new UID only after each raw row is durable.
func resetEmailCheckpoint(ctx context.Context, st *store.Store, pullers []ingest.Puller) error {
	var src *imap.Source
	for _, p := range pullers {
		if s, ok := p.(*imap.Source); ok {
			src = s
			break
		}
	}
	if src == nil {
		return fmt.Errorf("--reset-checkpoint applies to the email source only")
	}
	raw, err := st.GetCheckpoint(ctx, "email")
	if err != nil {
		return err
	}
	next, err := imap.ZeroUIDs(raw)
	if err != nil {
		return err
	}
	if len(next) == 0 {
		slog.Info("email checkpoint reset skipped", "reason", "no checkpoint stored")
	} else if err := st.SaveCheckpoint(ctx, "email", next); err != nil {
		return err
	} else {
		slog.Info("email checkpoint uid reset")
	}
	// The owner has asked for a full re-read, so the skipped-UID flag is acknowledged.
	if err := st.ClearDegraded(ctx, "email"); err != nil {
		return err
	}
	src.Rescan = true
	return nil
}

func cmdProcess(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("process", flag.ContinueOnError)
	once := fs.Bool("once", true, "drain the queue and exit")
	loop := fs.Bool("loop", false, "keep processing until SIGTERM")
	interval := fs.Duration("interval", 10*time.Second, "delay between drains when --loop is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, cfg, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	emb, err := embed.New(cfg)
	if err != nil {
		return err
	}
	proc := newProcessor(st, emb, cfg)
	return runLoop(ctx, *once && !*loop, *interval, func(ctx context.Context) error {
		n, err := proc.Once(ctx)
		if n > 0 {
			slog.Info("processed", "count", n)
		}
		return err
	})
}

// cmdBridge runs the bridge in the foreground (compose, break-glass). It never
// pairs: an unpaired session exits with bridge.ErrNotPaired, and `context pair`
// is the only command that shows a QR code.
func cmdBridge(ctx context.Context) error {
	st, cfg, err := openStoreMax(ctx, store.WorkerPoolMaxConns)
	if err != nil {
		return err
	}
	defer st.Close()
	runner := &bridge.Runner{
		Store:        st,
		SessionDir:   cfg.WhatsAppSessionDir,
		OfflineAlert: cfg.WhatsAppOfflineAlert,
	}
	return runner.Run(ctx)
}

func cmdDevIMAP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("devimap", flag.ContinueOnError)
	addr := fs.String("addr", ":1143", "listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	srv, ln, err := devimap.Listen(*addr)
	if err != nil {
		return err
	}
	slog.Info("dev imap listening", "addr", ln.Addr().String(), "user", devimap.Username)
	<-ctx.Done()
	slog.Info("dev imap shutting down")
	return srv.Close()
}

// cmdHealth reads source_health and nothing else. It runs as a read-only role
// and never deletes; retention is the separate `context retention` command.
// `housekeeping --mode=observe` runs the same check.
func cmdHealth(ctx context.Context) error {
	st, _, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	return observeHealth(ctx, st, time.Now(), os.Stdout)
}

// applyMergeDocMoveLimit installs the configured inline document move limit
// into store and writes one scrubbed startup log line.
func applyMergeDocMoveLimit(cfg config.Config) {
	limit := cfg.MergeDocMoveLimit
	from := cfg.MergeDocMoveLimitFrom
	if from == "" {
		from = "default"
	}
	if err := store.SetMergeDocMoveLimit(limit); err != nil {
		slog.Warn("merge_doc_move_limit_invalid", "from", from, "max", store.MaxMergeDocMoveLimit)
		limit = store.DefaultMergeDocMoveLimit
		from = "default"
		_ = store.SetMergeDocMoveLimit(limit)
	}
	slog.Info("merge_doc_move_limit", "limit", limit, "from", from)
}

// newProcessor builds the processor shared by `context process` and the
// worker's processor task (runProcessor).
func newProcessor(st *store.Store, emb embed.Embedder, cfg config.Config) *ingest.Processor {
	applyMergeDocMoveLimit(cfg)
	owner := map[string]bool{}
	for _, email := range cfg.OwnerEmails {
		owner[email] = true
	}
	return &ingest.Processor{
		Store:    st,
		Embedder: emb,
		Normalizers: map[string]ingest.Normalizer{
			"email":    normalize.Email{Owner: normalize.Owner{Emails: owner}},
			"whatsapp": normalize.WhatsApp{},
			"plaud":    normalize.Plaud{},
			"calendar": normalize.Calendar{Owner: normalize.Owner{Emails: owner}},
			"contacts": normalize.Contact{},
		},
	}
}
