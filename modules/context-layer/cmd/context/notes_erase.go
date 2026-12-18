package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

// ErasurePrefix is the only tree prefix this command will purge. Git history
// rewrite is not performed here; see docs/runbooks/notes-erasure.md.
const ErasurePrefix = "50-people/"

// errStillAtHead is returned when the path still exists at HEAD. The first
// step of the runbook is to delete or redact the file at HEAD first.
var errStillAtHead = errors.New("notes-erase: path still exists at HEAD; delete or redact the file at HEAD first (see docs/runbooks/notes-erasure.md)")

func cmdNotesErase(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("notes-erase", flag.ContinueOnError)
	filePath := fs.String("path", "", "repo path under 50-people/ that the owner has approved for erasure")
	approver := fs.String("approver", "", "name of the person who approved this erasure")
	yes := fs.Bool("i-have-owner-yes", false, "confirm the owner has given a fresh yes for this path")
	apply := fs.Bool("apply", false, "perform the purge; without this flag the command only checks and reports")
	if err := fs.Parse(args); err != nil {
		return err
	}
	clean, err := validateErasurePath(*filePath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*approver) == "" {
		return errors.New("notes-erase: --approver is required")
	}
	if !*yes {
		return errors.New("notes-erase: --i-have-owner-yes is required (git-history rewrite is a separate, later step and is not done here)")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dsn, err := worker.ResolveDSN(ctx, worker.RoleNotes)
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, dsn, store.NotesPoolMaxConns)
	if err != nil {
		return fmt.Errorf("notes-erase store: %w", err)
	}
	defer st.Close()

	atHead, err := headPathChecker(ctx)
	if err != nil {
		return err
	}
	return eraseFromIndex(ctx, st, clean, strings.TrimSpace(*approver), *apply, atHead)
}

// headPathChecker fails closed: if the GitHub client cannot be built, erase
// is refused rather than skipping the HEAD check.
func headPathChecker(ctx context.Context) (func(context.Context, string) (bool, error), error) {
	token, err := notes.GitHubToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("notes-erase: HEAD check requires a GitHub token: %w", err)
	}
	owner, repo, ref := notes.RepoFromEnv(nil)
	c := &notes.Client{Token: token}
	return func(ctx context.Context, p string) (bool, error) {
		return c.PathExists(ctx, owner, repo, ref, p)
	}, nil
}

// eraseFromIndex refuses while the path is still at HEAD, then scrubs and
// purges via store.EraseNote. atHead is required (fail closed).
//
// Logging the path here is the one approved exception to the rule that the
// path of a sensitivity: third-party note is never logged (50-people/ pages
// are third-party; Counsel requires the erasure log to name the path, never
// the page text).
func eraseFromIndex(ctx context.Context, st *store.Store, clean, approver string, apply bool, atHead func(context.Context, string) (bool, error)) error {
	if atHead == nil {
		return errors.New("notes-erase: HEAD check is required")
	}
	exists, err := atHead(ctx, clean)
	if err != nil {
		return fmt.Errorf("notes-erase: HEAD check: %w", err)
	}
	if exists {
		return errStillAtHead
	}

	if !apply {
		var present bool
		var blob string
		qerr := st.Pool.QueryRow(ctx, `SELECT present, blob_sha FROM note_files WHERE path = $1`, clean).Scan(&present, &blob)
		slog.Info("notes_erase",
			"path", clean,
			"approver", approver,
			"dry_run", true,
			"found", qerr == nil,
		)
		if qerr != nil {
			fmt.Printf("dry-run: %s is not in the index (and is not at HEAD)\n", clean)
			return nil
		}
		var chunks int
		_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks WHERE blob_sha = $1`, blob).Scan(&chunks)
		fmt.Printf("dry-run: would scrub and mark %s present=false and purge chunks of its blob if unshared (%d chunks currently)\n", clean, chunks)
		return nil
	}

	n, err := st.EraseNote(ctx, clean)
	if err != nil {
		return err
	}
	// Log approver, time, path; never the page text. Path is the approved
	// exception to the third-party-path rule; see docs/runbooks/notes-erasure.md.
	slog.Info("notes_erase",
		"path", clean,
		"approver", approver,
		"at", time.Now().UTC().Format(time.RFC3339),
		"chunks_deleted", n,
		"dry_run", false,
	)
	fmt.Printf("erased %s from the notes index (%d chunks deleted)\n", clean, n)
	return nil
}

func validateErasurePath(p string) (string, error) {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return "", errors.New("notes-erase: --path is required")
	}
	if strings.Contains(p, "..") || path.IsAbs(p) || strings.HasPrefix(p, "/") {
		return "", errors.New("notes-erase: path must be a relative 50-people/ path without ..")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", errors.New("notes-erase: path must not contain control characters")
		}
	}
	if p != ErasurePrefix[:len(ErasurePrefix)-1] && !strings.HasPrefix(p, ErasurePrefix) {
		return "", errors.New("notes-erase: path must be under 50-people/")
	}
	if !strings.HasSuffix(strings.ToLower(p), ".md") {
		return "", errors.New("notes-erase: path must be a markdown file")
	}
	return p, nil
}
