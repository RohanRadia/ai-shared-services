package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/gcpsecret"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

const notesSource = "notes"

// runNotesSync is the supervised notes-sync task. It is excluded from
// countVMPools: its pool is the budgeted NotesPoolMaxConns term, not another
// WorkerPoolMaxConns slot.
func runNotesSync(ctx context.Context, cfg config.Config, metrics *notes.Metrics, serial *worker.SyncSerial) error {
	token, err := notes.GitHubToken(ctx)
	if err != nil {
		return err
	}
	dsn, err := worker.ResolveDSN(ctx, worker.RoleNotes)
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, store.NotesPoolMaxConns)
	if err != nil {
		if worker.IsAuthFailure(err) {
			worker.RefreshDSN(ctx, worker.RoleNotes)
		}
		return fmt.Errorf("notes store: %w", err)
	}
	defer st.Close()
	name, src := (worker.NotesEmbedderGate{}).Name(ctx)
	getenv := func(k string) string {
		if k == "NOTES_EMBEDDER" {
			if v := os.Getenv(k); v != "" {
				return v
			}
			return name
		}
		if v := os.Getenv(k); v != "" {
			return v
		}
		if (k == "NOTES_VERTEX_PROJECT" || k == "VERTEX_PROJECT") && name == worker.NotesEmbedderVertex {
			if p, err := gcpsecret.ProjectID(ctx); err == nil {
				return p
			}
		}
		return ""
	}
	_ = src
	emb, model, err := notes.NewEmbedder(getenv, store.NewLedger(st))
	if err != nil {
		return err
	}

	owner, repo, ref := notes.RepoFromEnv(nil)
	idx := &notes.Indexer{
		Store:          st,
		Client:         &notes.Client{Token: token},
		Embed:          emb,
		EmbedModel:     model,
		ChunkerVersion: store.ChunkerVersion,
		Owner:          owner,
		Repo:           repo,
		Ref:            ref,
		Metrics:        metrics,
		ReadDisableSecret: func(ctx context.Context) ([]byte, error) {
			return gcpsecret.Fetch(ctx, "notes-embedding-disabled")
		},
	}

	cycle := func(ctx context.Context) (int, error) {
		// Re-read the token from the in-memory cache each cycle so a 401
		// refresh is picked up. The raw token is never logged.
		if t, err := notes.GitHubToken(ctx); err == nil && t != "" {
			idx.Client.Token = t
		}
		if err := idx.Cycle(ctx); err != nil {
			if errors.Is(err, notes.ErrUnauthorized) {
				notes.RefreshGitHubToken(ctx)
			}
			return 0, err
		}
		return 1, nil
	}
	delta := serial.Share(notesSource, cycle)
	defer serial.Unshare(notesSource)
	// VL-05: the tidy-up judge, default off (context-reconcile-enabled).
	stopReconcile := startReconcile(ctx, st, idx.Client, owner, repo, ref, model, serial)
	defer stopReconcile()

	poll := notes.PollInterval(nil)
	// First cycle immediately, then on the interval. sync_now runs the same
	// function under the same lock.
	if _, err := delta(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("notes-sync cycle", "err", notesErr(err))
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if _, err := delta(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("notes-sync cycle", "err", notesErr(err))
			}
		}
	}
}

// notesErr is a text-free error label for worker logs.
func notesErr(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, notes.ErrNotPrivate), errors.Is(err, notes.ErrRepoNotFound):
		return "repo_not_private"
	case errors.Is(err, notes.ErrUnauthorized):
		return "unauthorized"
	default:
		return fmt.Sprintf("%T", err)
	}
}
