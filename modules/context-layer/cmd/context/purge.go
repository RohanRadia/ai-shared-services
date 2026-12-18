package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

// openRetentionStore connects as context_retention and nobody else. It reads
// DATABASE_URL_RETENTION (or _FILE, or _SECRET) and refuses a URL whose user is
// not context_retention, so a postgres or migrator URL left in DATABASE_URL is
// never used to delete.
func openRetentionStore(ctx context.Context) (*store.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	dsn, err := worker.ResolveDSN(ctx, worker.RoleRetention)
	if err != nil {
		return nil, err
	}
	return openStoreAt(ctx, cfg, dsn, 2)
}

func cmdPurge(ctx context.Context, args []string) error {
	req, kind, err := parsePurge(args)
	if err != nil {
		return err
	}
	st, err := openRetentionStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	counts, err := st.Purge(ctx, req)
	if err != nil {
		return err
	}
	slog.Info("purge",
		"selector", kind,
		"dry_run", !req.Apply,
		"raw_items", counts.RawItems,
		"documents", counts.Documents,
		"identities", counts.Identities,
		"people", counts.People,
	)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{
		"dry_run":    !req.Apply,
		"selector":   kind,
		"raw_items":  counts.RawItems,
		"documents":  counts.Documents,
		"identities": counts.Identities,
		"people":     counts.People,
		"change_log": counts.ChangeLogs,
	})
}

// cmdRetention deletes raw items older than RETENTION_DAYS_<SOURCE> for each
// source that has the variable set. It runs as context_retention. With no
// variable set it deletes nothing and exits 0. --dry-run counts and rolls back.
func cmdRetention(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("retention", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "report counts and change nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	days, err := config.RetentionDays()
	if err != nil {
		return err
	}
	if len(days) == 0 {
		slog.Info("retention: no RETENTION_DAYS_* set, keeping everything")
		return nil
	}
	st, err := openRetentionStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	return applyRetention(ctx, st, days, !*dry, time.Now().UTC())
}

// parsePurge accepts exactly one selector. Without --yes the request is a dry run.
func parsePurge(args []string) (store.PurgeRequest, string, error) {
	fs := flag.NewFlagSet("purge", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	source := fs.String("source", "", "email, whatsapp, plaud, calendar, or contacts")
	older := fs.String("older-than", "", "with --source only, as 365d or a Go duration such as 720h")
	chat := fs.String("chat-jid", "", "WhatsApp chat JID")
	email := fs.String("email", "", "email address")
	rawID := fs.String("raw-id", "", "raw_items id")
	yes := fs.Bool("yes", false, "delete; without this flag, print counts only")
	dry := fs.Bool("dry-run", false, "print counts and change nothing (the default without --yes)")
	if err := fs.Parse(args); err != nil {
		return store.PurgeRequest{}, "", err
	}
	if *dry && *yes {
		return store.PurgeRequest{}, "", errors.New("purge: --dry-run and --yes are mutually exclusive")
	}
	n := 0
	if strings.TrimSpace(*source) != "" {
		n++
	}
	if strings.TrimSpace(*chat) != "" {
		n++
	}
	if strings.TrimSpace(*email) != "" {
		n++
	}
	if strings.TrimSpace(*rawID) != "" {
		n++
	}
	if n != 1 {
		return store.PurgeRequest{}, "", errors.New("purge: exactly one of --source, --chat-jid, --email, --raw-id")
	}
	if strings.TrimSpace(*older) != "" && strings.TrimSpace(*source) == "" {
		return store.PurgeRequest{}, "", errors.New("purge: --older-than requires --source")
	}
	req := store.PurgeRequest{Apply: *yes}
	switch {
	case strings.TrimSpace(*source) != "":
		req.Kind = store.SelectorSource
		req.Source = strings.TrimSpace(*source)
		if strings.TrimSpace(*older) != "" {
			d, err := parseAge(*older)
			if err != nil {
				return store.PurgeRequest{}, "", err
			}
			cutoff := time.Now().UTC().Add(-d)
			req.OlderThan = &cutoff
		}
		return req, store.SelectorSource, nil
	case strings.TrimSpace(*chat) != "":
		req.Kind = store.SelectorChat
		req.ChatJID = strings.TrimSpace(*chat)
		return req, store.SelectorChat, nil
	case strings.TrimSpace(*email) != "":
		req.Kind = store.SelectorEmail
		req.Email = strings.ToLower(strings.TrimSpace(*email))
		return req, store.SelectorEmail, nil
	default:
		id, err := uuid.Parse(strings.TrimSpace(*rawID))
		if err != nil {
			return store.PurgeRequest{}, "", fmt.Errorf("purge: raw-id: %w", err)
		}
		req.Kind = store.SelectorRaw
		req.RawID = id
		return req, store.SelectorRaw, nil
	}
}

func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n < 1 {
			return 0, fmt.Errorf("purge: older-than %q", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("purge: older-than %q", s)
	}
	return d, nil
}

// applyRetention purges raw items of each source older than its retention
// window. The clock is raw_items.received_at. apply false is a dry run.
func applyRetention(ctx context.Context, st *store.Store, days map[string]int, apply bool, now time.Time) error {
	sources := make([]string, 0, len(days))
	for source := range days {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	for _, source := range sources {
		before := now.AddDate(0, 0, -days[source])
		counts, err := st.Purge(ctx, store.PurgeRequest{
			Kind:      store.SelectorSource,
			Source:    source,
			OlderThan: &before,
			Apply:     apply,
		})
		if err != nil {
			return fmt.Errorf("retention %s: %w", source, err)
		}
		slog.Info("retention",
			"selector", store.SelectorSource,
			"source", source,
			"dry_run", !apply,
			"raw_items", counts.RawItems,
			"documents", counts.Documents,
			"identities", counts.Identities,
			"people", counts.People,
		)
	}
	return nil
}
