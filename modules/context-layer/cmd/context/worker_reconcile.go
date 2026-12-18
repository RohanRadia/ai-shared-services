package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/example-org/ai-context-layer/internal/gcpsecret"
	"github.com/example-org/ai-context-layer/internal/reconcile"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

const reconcileSource = "reconcile"

// reconcileTick is how often the weekly schedule is checked.
const reconcileTick = 10 * time.Minute

// startReconcile wires the tidy-up judge into the notes-sync task when the
// reconcile gate is on (default off). It shares the notes store (the
// budgeted context_notes pool) and the RO GitHub client, so it adds no
// connection and no write credential. It returns a stop function.
func startReconcile(ctx context.Context, st *store.Store, client *notes.Client, owner, repo, ref, embedModel string, serial *worker.SyncSerial) func() {
	if !(worker.ReconcileGate{}).Enabled(ctx) {
		return func() {}
	}
	cfg, cfgErr := reconcile.ConfigFromEnv(nil)
	project, perr := gcpsecret.ProjectID(ctx)
	if perr != nil {
		slog.Error("reconcile: project id unavailable; judge calls will be refused")
	}
	r := &reconcile.Runner{
		Store:      st,
		Ledger:     store.NewLedger(st),
		Judge:      &reconcile.VertexJudge{Project: project},
		Source:     &reconcile.GitHubSource{Client: client, Owner: owner, Repo: repo, Ref: ref},
		Config:     cfg,
		ConfigErr:  cfgErr,
		EmbedModel: embedModel,
	}
	run := func(trigger string) worker.Delta {
		return func(ctx context.Context) (int, error) {
			res, err := r.Run(ctx, trigger)
			slog.Info("reconcile run", "run_id", res.RunID, "status", res.Status, "reason", res.Reason,
				"candidates", res.Candidates, "judged", res.Judged, "calls", res.JudgeCalls,
				"proposed", res.Proposed, "archives", res.Archives)
			return res.Proposed, err
		}
	}
	// sync_now / request_reconcile path: the worker's 24-hour guard decides.
	serial.Share(reconcileSource, run(store.ReconcileTriggerRequest))
	weekly := run(store.ReconcileTriggerWeekly)
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(reconcileTick)
		defer t.Stop()
		for {
			last, err := st.LastReconcileRunStart(cctx)
			// Not due again inside the 24-hour window, so a request_reconcile
			// just before Sunday 02:00 does not make every tick record a refusal.
			now := time.Now()
			if err == nil && reconcile.WeeklyDue(now, last) && now.Sub(last) >= store.ReconcileRunWindow {
				unlock := serial.Lock(reconcileSource)
				if _, err := weekly(cctx); err != nil && !errors.Is(err, context.Canceled) {
					slog.Error("reconcile weekly run", "err", notesErr(err))
				}
				unlock()
			}
			select {
			case <-cctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return func() {
		cancel()
		serial.Unshare(reconcileSource)
	}
}
