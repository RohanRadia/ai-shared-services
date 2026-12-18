package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/sources/caldav"
	"github.com/example-org/ai-context-layer/internal/sources/carddav"
	"github.com/example-org/ai-context-layer/internal/sources/dav"
	"github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

// defaultSessionDir is where the VM mounts the session disk. `context pair`
// uses it when WHATSAPP_SESSION_DIR is not set, because the operator's shell
// does not carry the unit's environment.
const defaultSessionDir = "/var/lib/context-bridge/whatsapp"

// cmdWorker runs the always-on worker. The default is one process and one
// systemd unit, context-worker:
//
//	context worker                   every task: the WhatsApp bridge (session
//	                                 disk, writer role) and, as briefs land,
//	                                 the sync tasks, plus a loopback health
//	                                 check and a 5-minute heartbeat
//
// The optional split is behind a flag and is not deployed by default:
//
//	context worker --only=whatsapp   the session disk and the writer database
//	                                 role; no iCloud secret, no pairing
//	context worker --only=sync       iCloud and the database; no session disk
//
// Each goroutine opens its own pool with its own database role (see
// worker.ResolveDSN). Credentials come from Secret Manager into memory. The
// process never binds a non-loopback listener and never prints a QR code or
// pairing string.
func cmdWorker(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	only := fs.String("only", "", "optional: whatsapp or sync (default: run everything)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	unit := worker.UnitAll
	switch *only {
	case "":
	case worker.UnitWhatsApp, worker.UnitSync:
		unit = *only
	default:
		return fmt.Errorf("worker: --only must be %q or %q, or omitted to run everything", worker.UnitWhatsApp, worker.UnitSync)
	}
	if err := worker.CheckEnv(os.Getenv); err != nil {
		return err
	}
	if err := worker.CheckUnitEnv(unit, os.Getenv); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Round 85 / t422u: MAIL_DISPATCH_ENABLED / WHATSAPP_DISPATCH_ENABLED /
	// SEND_FROM_ADDRESS override; on the VM the metadata keys
	// context-mail-dispatch-enabled, context-whatsapp-dispatch-enabled and
	// context-send-from-address decide, read once here (restart to flip).
	cfg.MailDispatch = worker.MailDispatchGate{}.Enabled(ctx)
	cfg.WhatsAppDispatch = worker.WhatsAppDispatchGate{}.Enabled(ctx)
	cfg.SendFromAddress = worker.SendFromGate{}.Address(ctx)
	cfg.AttachmentsEnabled = worker.AttachmentsGate{}.Enabled(ctx)
	cfg.AttachStagingBucket = worker.AttachBucketGate{}.Bucket(ctx)
	sup := worker.New()
	vitals := worker.NewVitals()
	sources := []string{}
	// One chat-title resolver per process: the bridge attaches the local
	// whatsmeow store to it, and the processor task's title backfill reads
	// local names from it on the processor role. Under --only=sync it is
	// never attached, so the backfill waits and does nothing.
	names := bridge.NewChatNames()
	if unit != worker.UnitSync {
		// Fail at start, not in a restart loop, when the session path is not a
		// persistent mount (invariant 6).
		if err := bridge.ValidateSessionDir(cfg.WhatsAppSessionDir); err != nil {
			return err
		}
		registerWhatsAppTasks(sup, cfg, vitals, names)
		sources = append(sources, "whatsapp")
	}
	var notesMetrics *notes.Metrics
	if unit != worker.UnitWhatsApp {
		// SA-14.11 (e): DAV_ENABLED overrides; on the VM the metadata key
		// context-dav-enabled decides, read once here (restart to flip).
		cfg.DAVEnabled = worker.DAVGate{}.Enabled(ctx)
		// c-13: the processor rate is the same kind of key
		// (context-processor-rate), read once here.
		cfg.ProcessorRate = worker.RateGate{}.PerMinute(ctx)
		// Step 10: notes are the same kind of key (context-notes-enabled),
		// read once here; NOTES_ENABLED overrides it locally.
		cfg.NotesEnabled = worker.NotesGate{}.Enabled(ctx)
		// SA-RPT-35 C-1: the IMAP mailbox list is the same kind of key
		// (context-imap-mailboxes), read once here; fails closed to INBOX.
		cfg.IMAPMailboxes = worker.IMAPMailboxesGate{}.Mailboxes(ctx)
		notesMetrics = registerSyncTasks(sup, cfg, vitals, names)
	}
	health, err := worker.HealthTask(sup, os.Getenv("WORKER_HEALTH_ADDR"), time.Minute)
	if err != nil {
		return err
	}
	sup.Register(health)
	var extra worker.ExtraMetrics
	if notesMetrics != nil {
		m := notesMetrics
		extra = func() []any { return m.Attrs() }
	}
	sup.Register(worker.HeartbeatTaskExtra(vitals, worker.HeartbeatInterval, extra, sources...))
	slog.Info("worker starting", "unit", unit, "version", version, "tasks", len(sup.Statuses()))
	return sup.Run(ctx)
}

// registerWhatsAppTasks registers the bridge. It is the only place the
// session disk is touched.
func registerWhatsAppTasks(sup *worker.Supervisor, cfg config.Config, vitals *worker.Vitals, names *bridge.ChatNames) {
	maxConns := int32(workerMaxConns())
	sup.Register(worker.Task{Name: "whatsapp", Run: func(ctx context.Context) error {
		for {
			err := runWhatsApp(ctx, cfg, maxConns, vitals, names)
			if !errors.Is(err, bridge.ErrNotPaired) {
				return err
			}
			// Not paired yet: wait for `context pair` instead of restarting in
			// a loop. The session lock is free while we wait.
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Minute):
			}
		}
	}})

}

func runWhatsApp(ctx context.Context, cfg config.Config, maxConns int32, vitals *worker.Vitals, names *bridge.ChatNames) error {
	// DSN and pool are resolved on every (re)start, so a DB outage or a
	// rotated password restarts this task only; the process stays up. The
	// secret itself is cached in memory, and re-read at most every 15 minutes
	// after a login failure.
	dsn, err := worker.ResolveDSN(ctx, worker.RoleWriter)
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, maxConns)
	if err != nil {
		if worker.IsAuthFailure(err) {
			worker.RefreshDSN(ctx, worker.RoleWriter)
		}
		return fmt.Errorf("whatsapp store: %w", err)
	}
	defer st.Close()
	runner := &bridge.Runner{
		Store:        st,
		SessionDir:   cfg.WhatsAppSessionDir,
		OfflineAlert: cfg.WhatsAppOfflineAlert,
		Vitals:       vitals,
		Names:        names,
	}
	defer attachWhatsAppDispatch(ctx, cfg, runner, st)()
	return runner.Run(ctx)
}

// registerSyncTasks is the registration point for the sync goroutines (part of
// the default single unit; the whole of `--only=sync`).
//
// Brief 02 registers the IMAP IDLE listener here: it calls vitals.Landed("email")
// after each durable land, reads the iCloud login
// with worker.ICloudCredentials (Secret Manager, memory only) and the writer
// role with worker.ResolveDSN. The processor task (brief 03) uses
// worker.RoleProcessor.
func registerSyncTasks(sup *worker.Supervisor, cfg config.Config, vitals *worker.Vitals, names *bridge.ChatNames) *notes.Metrics {
	maxConns := int32(workerMaxConns())
	// One SyncSerial per process: the IDLE loop, sync_now and (brief 05) the
	// 5-minute poller take the same per-source lock, so they share one
	// checkpoint and never pull a source at once.
	serial := worker.NewSyncSerial()
	var notesMetrics *notes.Metrics
	sup.Register(worker.Task{Name: "imap-idle", Run: func(ctx context.Context) error {
		return runIMAPIdle(ctx, cfg, maxConns, vitals, serial)
	}})
	sup.Register(worker.Task{Name: "sync-now", Run: func(ctx context.Context) error {
		return runSyncNow(ctx, cfg, maxConns, vitals, serial)
	}})
	// Calendar and contacts start only when DAV is enabled (SA-407): DAV_ENABLED,
	// or on the VM the metadata key context-dav-enabled (worker.DAVGate), so mail
	// can go live first. Without them sync_now for those sources reports not
	// configured: nothing is registered with the SyncSerial.
	if cfg.DAVEnabled {
		sup.Register(worker.Task{Name: "dav-poll", Run: func(ctx context.Context) error {
			return runDAVPoll(ctx, cfg, maxConns, vitals, serial)
		}})
	}
	// The mail dispatcher is registered only on MAIL_DISPATCH_ENABLED=true (off by
	// default) and is inert even then: see runMailDispatch.
	if cfg.MailDispatch {
		sup.Register(worker.Task{Name: "mail-dispatch", Run: func(ctx context.Context) error {
			return runMailDispatch(ctx, cfg)
		}})
	}
	sup.Register(worker.Task{Name: "processor", Run: func(ctx context.Context) error {
		return runProcessor(ctx, cfg, maxConns, vitals, names)
	}})
	// Notes default off (worker.NotesGate): the task is not registered and no
	// notes pool is opened, so the worker is unchanged from VL-01.
	if cfg.NotesEnabled {
		notesMetrics = &notes.Metrics{}
		m := notesMetrics
		sup.Register(worker.Task{Name: "notes-sync", Run: func(ctx context.Context) error {
			return runNotesSync(ctx, cfg, m, serial)
		}})
	}
	return notesMetrics
}

// runProcessor drains raw_items on the processor role (never the writer DSN).
// It LISTENs on context_landed and polls as a backstop. One connection is held
// by LISTEN and one by the drain, so the pool is at least two. The embedder is
// hash only: the worker never calls Vertex or OpenAI from the e2-micro.
func runProcessor(ctx context.Context, cfg config.Config, maxConns int32, vitals *worker.Vitals, names *bridge.ChatNames) error {
	dsn, err := worker.ResolveDSN(ctx, worker.RoleProcessor)
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, max(maxConns, 2))
	if err != nil {
		if worker.IsAuthFailure(err) {
			worker.RefreshDSN(ctx, worker.RoleProcessor)
		}
		return fmt.Errorf("processor store: %w", err)
	}
	defer st.Close()
	proc := newProcessor(st, embed.Hash{}, cfg)
	proc.RatePerMinute = cfg.ProcessorRate
	if proc.RatePerMinute <= 0 {
		proc.RatePerMinute = ingest.DefaultRatePerMinute
	}
	proc.DeferRetries = true
	wake := make(chan struct{}, 1)
	listenDone := make(chan struct{})
	lctx, stop := context.WithCancel(ctx)
	defer func() { stop(); <-listenDone }()
	go func() {
		defer close(listenDone)
		_ = st.ListenLanded(lctx, wake)
	}()
	// The WhatsApp title backfill shares this pool and this role
	// (context_processor): no extra pool, no other credential.
	backfillDone := make(chan struct{})
	defer func() { stop(); <-backfillDone }()
	go func() {
		defer close(backfillDone)
		runTitleBackfill(lctx, st, names, titleBackfillEvery)
	}()
	return proc.Run(ctx, wake, processFallback())
}

// titleBackfillEvery re-runs the backfill so names learned since (contacts
// synced, group names fetched on live messages) reach older rows.
const titleBackfillEvery = 6 * time.Hour

// runTitleBackfill waits for the bridge to attach the local store, then fills
// WhatsApp chat titles from local names, once at once and then every period.
// It never calls GetGroupInfo and logs counts only.
func runTitleBackfill(ctx context.Context, st bridge.TitleStore, names *bridge.ChatNames, every time.Duration) {
	if names == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-names.Ready():
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		_, _ = bridge.BackfillTitles(ctx, st, names)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runIMAPIdle runs the IDLE supervisor with the iCloud login from Secret
// Manager (memory only) and the writer role. Not configured means wait for
// shutdown: returning would put the supervisor in a restart loop.
func runIMAPIdle(ctx context.Context, cfg config.Config, maxConns int32, vitals *worker.Vitals, serial *worker.SyncSerial) error {
	user, pass, err := worker.ICloudCredentials(ctx)
	if errors.Is(err, ingest.ErrNotConfigured) {
		slog.Info("imap idle not started: iCloud login is not configured")
		<-ctx.Done()
		return nil
	}
	if err != nil {
		return err
	}
	dsn, err := worker.ResolveDSN(ctx, worker.RoleWriter)
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, maxConns)
	if err != nil {
		if worker.IsAuthFailure(err) {
			worker.RefreshDSN(ctx, worker.RoleWriter)
		}
		return fmt.Errorf("imap store: %w", err)
	}
	defer st.Close()
	cfg.IMAPUsername, cfg.IMAPPassword = user, pass
	src := imap.FromConfig(cfg)
	imap.BindAcknowledgements(src, st)
	if cfg.IMAPMailboxSyncEnabled { // MS-11c, default off
		imap.BindMailboxSync(src, st)
	}
	// Every connection re-reads the login from the in-memory secret cache. After
	// a rejected LOGIN the secret is refreshed first (at most once per
	// gcpsecret.RefreshInterval), so a rotated app password is used.
	src.Credentials = worker.ICloudCredentials
	src.RefreshCredentials = worker.RefreshICloud
	src.ShareBreaker(iCloudAuth) // IMAP and SMTP count rejected logins together
	runner := &ingest.Runner{Store: st, OnLand: vitals.Landed}
	// The IDLE loop and sync_now run this same delta (same checkpoint). The
	// returned function holds the per-source lock; sync_now takes the lock
	// itself and calls the raw delta.
	mailDelta := serial.Share(mailSource, func(ctx context.Context) (int, error) { return runner.RunCounted(ctx, src) })
	idler := imap.NewIdler(src, func(ctx context.Context) error {
		_, err := mailDelta(ctx)
		if errors.Is(err, ingest.ErrNotConfigured) {
			return nil
		}
		return err
	})
	defer serial.Unshare(mailSource)
	idler.Health = st
	if cfg.IMAPIdleRefresh > 0 {
		idler.Refresh = cfg.IMAPIdleRefresh
	}
	return idler.Run(ctx)
}

// sync_requests source names.
const (
	mailSource     = "icloud_mail"
	calendarSource = "icloud_calendar"
	contactsSource = "icloud_contacts"
)

// runDAVPoll polls iCloud calendar and contacts every 5 minutes on the writer
// role, one store for both. Each source registers its delta with the shared
// SyncSerial, so sync_now runs the same function under the same lock. Not
// configured means wait for shutdown rather than restart in a loop.
func runDAVPoll(ctx context.Context, cfg config.Config, maxConns int32, vitals *worker.Vitals, serial *worker.SyncSerial) error {
	if _, _, err := worker.ICloudCredentials(ctx); errors.Is(err, ingest.ErrNotConfigured) {
		slog.Info("dav poll not started: iCloud login is not configured")
		<-ctx.Done()
		return nil
	} else if err != nil {
		return err
	}
	dsn, err := worker.ResolveDSN(ctx, worker.RoleWriter)
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, maxConns)
	if err != nil {
		if worker.IsAuthFailure(err) {
			worker.RefreshDSN(ctx, worker.RoleWriter)
		}
		return fmt.Errorf("dav store: %w", err)
	}
	defer st.Close()
	runner := &ingest.Runner{Store: st, OnLand: vitals.Landed}
	// The secret is re-read from the in-memory cache on every pull, so a
	// rotated app password is picked up after RefreshICloud.
	cal, card := caldav.FromConfig(cfg), carddav.FromConfig(cfg)
	for _, s := range []*dav.Puller{cal, card} {
		s.Creds = func(ctx context.Context) (string, string, error) { return worker.ICloudCredentials(ctx) }
		s.Deleter = st
	}
	// A 401 from Apple means the cached app password is stale: re-read it
	// (rate limited to once per 15 minutes inside worker).
	withRefresh := func(d worker.Delta) worker.Delta {
		return func(ctx context.Context) (int, error) {
			n, err := d(ctx)
			var se *dav.StatusError
			if errors.As(err, &se) && se.Status == http.StatusUnauthorized {
				worker.RefreshICloud(ctx)
			}
			return n, err
		}
	}
	pollers := []*worker.Poller{
		{Source: calendarSource, Serial: serial, Delta: withRefresh(worker.DeltaFor(runner, cal))},
		{Source: contactsSource, Serial: serial, Delta: withRefresh(worker.DeltaFor(runner, card))},
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, len(pollers))
	for _, p := range pollers {
		go func() { done <- p.Run(ctx) }()
	}
	err = <-done // a poller returns only at shutdown
	cancel()
	for i := 1; i < len(pollers); i++ {
		<-done
	}
	return err
}

// runSyncNow consumes sync_requests on the writer role. Mail runs the IDLE
// task's own delta (shared checkpoint and lock); calendar and contacts run the
// dav-poll task's deltas the same way.
func runSyncNow(ctx context.Context, cfg config.Config, maxConns int32, vitals *worker.Vitals, serial *worker.SyncSerial) error {
	dsn, err := worker.ResolveDSN(ctx, worker.RoleWriter)
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, maxConns)
	if err != nil {
		if worker.IsAuthFailure(err) {
			worker.RefreshDSN(ctx, worker.RoleWriter)
		}
		return fmt.Errorf("sync-now store: %w", err)
	}
	defer st.Close()
	sn := &worker.SyncNow{
		Store:  st,
		Serial: serial,
		Deltas: map[string]worker.Delta{
			mailSource: serial.SharedDelta(mailSource),
			// The 5-minute poller registers these deltas (runDAVPoll): the
			// timer and sync_now run one function under one lock.
			calendarSource: serial.SharedDelta(calendarSource),
			contactsSource: serial.SharedDelta(contactsSource),
			notesSource:    serial.SharedDelta(notesSource),
			// VL-05: registered by startReconcile only when the gate is on.
			reconcileSource: serial.SharedDelta(reconcileSource),
		},
	}
	return sn.Run(ctx)
}

// processFallback is the poll interval that backstops a missed NOTIFY. It is
// 30s by default and never above a minute.
func processFallback() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("WORKER_PROCESS_FALLBACK")); err == nil && d > 0 {
		return ingest.ClampFallback(d)
	}
	return ingest.DefaultFallbackInterval
}

// workerMaxConns bounds each worker pool. Cloud SQL db-f1-micro allows 25
// connections in total, shared with Cloud Run, so the default is 2 per pool
// (five pools at most on the VM).
func workerMaxConns() int {
	if n, err := strconv.Atoi(os.Getenv("WORKER_DB_MAX_CONNS")); err == nil && n > 0 && n <= store.DefaultMaxConns {
		return n
	}
	return store.WorkerPoolMaxConns
}

// cmdPair links the phone. It is run by hand, as the context-worker user, over IAP
// SSH, with the context-worker unit stopped. It is never a unit.
//
// The QR code goes to a mode-0600 file on the session disk, which is deleted
// when pairing succeeds, on exit, and at the next start. With --tty it is also
// drawn on the terminal; it is never written to a pipe or a log. After the
// phone confirms, the process keeps running for --stay so the one-shot history
// sync is landed (the phone only sends it at pairing), then exits 0. If the QR
// codes run out (whatsmeow's "timeout") or the QR channel ends without a
// success, it exits non-zero at once (bridge.ErrPairTimeout, SA-447), so the
// supervisor loop in docs/RUNBOOK.md starts a fresh run with fresh codes.
func cmdPair(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	tty := fs.Bool("tty", false, "also draw the QR code on this terminal")
	stay := fs.Duration("stay", 10*time.Minute, "keep running this long after pairing to land the history sync")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := worker.CheckEnv(os.Getenv); err != nil {
		return err
	}
	if err := worker.CheckUnitEnv(worker.UnitWhatsApp, os.Getenv); err != nil {
		return err
	}
	dir := os.Getenv("WHATSAPP_SESSION_DIR")
	if dir == "" {
		dir = defaultSessionDir
	}
	if err := bridge.ValidateSessionDir(dir); err != nil {
		return err
	}
	if os.Getenv("DATABASE_URL_WRITER") == "" && os.Getenv("DATABASE_URL_WRITER_FILE") == "" &&
		os.Getenv("DATABASE_URL_WRITER_SECRET") == "" && os.Getenv(worker.SecretsEnv) == "" {
		_ = os.Setenv(worker.SecretsEnv, worker.SecretsFromManager)
	}
	runner := &bridge.Runner{SessionDir: dir, Pair: true}
	if *tty {
		fi, err := os.Stdout.Stat()
		if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
			return errors.New("pair --tty: stdout is not a terminal")
		}
		runner.QRTTY = os.Stdout
	}
	if paired, err := bridge.IsPaired(ctx, dir); err != nil {
		return err
	} else if paired {
		return errors.New("pair: this session is already paired")
	}

	dsn, err := worker.ResolveDSN(ctx, worker.RoleWriter)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, store.WorkerPoolMaxConns)
	if err != nil {
		return fmt.Errorf("pair store: %w", err)
	}
	defer st.Close()
	runner.Store = st

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	runner.PairedHook = func() {
		fmt.Fprintf(os.Stderr, "paired. Staying %s to land the history sync, then exiting.\n", *stay)
		time.AfterFunc(*stay, cancel)
	}
	fmt.Fprintf(os.Stderr, "waiting for a scan. QR file: %s (mode 0600, deleted on exit)\n", bridge.QRPath(dir))
	if err := runner.Run(ctx); err != nil {
		if errors.Is(err, bridge.ErrPairTimeout) {
			fmt.Fprintln(os.Stderr, "QR codes expired without a scan; exiting non-zero so the loop starts again.")
		}
		return err
	}
	return nil
}
