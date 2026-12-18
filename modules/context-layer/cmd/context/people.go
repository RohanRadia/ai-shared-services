package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

// openProcessorStore connects as context_processor and nobody else, from
// DATABASE_URL_PROCESSOR (or _FILE, or _SECRET). ResolveDSN refuses a URL whose
// user is not context_processor, so --apply can never run as the migrator or
// the postgres superuser (review 50-r1 S1).
func openProcessorStore(ctx context.Context) (*store.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	dsn, err := worker.ResolveDSN(ctx, worker.RoleProcessor)
	if err != nil {
		return nil, err
	}
	return openStoreAt(ctx, cfg, dsn, 2)
}

// openOwnerStore connects as context_owner and nobody else, from
// DATABASE_URL_OWNER or DATABASE_URL_OWNER_FILE (not _SECRET: that path reads
// with a service account, which cannot read database-url-owner). There
// is no fallback to any other role or to DATABASE_URL, and a URL whose user is
// not context_owner is refused. No runtime service account can read that secret
// (SA-RPT-26 C5): the owner provisions it by hand (docs/RUNBOOK.md).
func openOwnerStore(ctx context.Context) (*store.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	dsn, err := worker.ResolveDSN(ctx, worker.RoleOwner)
	if err != nil {
		return nil, err
	}
	return openStoreAt(ctx, cfg, dsn, 2)
}

// requireApproval mirrors notes-erase: an owner identity change needs a named
// approver and the explicit flag (review 50-r1 S2).
func requireApproval(cmd, approver string, yes bool) (string, error) {
	approver, err := requireApprover(cmd, approver)
	if err != nil {
		return "", err
	}
	if !yes {
		return "", fmt.Errorf("%s: --i-have-owner-yes is required", cmd)
	}
	return approver, nil
}

var approverRe = regexp.MustCompile(`^[A-Za-z0-9 ._-]{1,64}$`)

func requireApprover(cmd, approver string) (string, error) {
	approver = strings.TrimSpace(approver)
	if approver == "" {
		return "", fmt.Errorf("%s: --approver is required", cmd)
	}
	if !approverRe.MatchString(approver) {
		return "", fmt.Errorf("%s: --approver may use letters, digits, space, '.', '_' and '-' only", cmd)
	}
	return approver, nil
}

// Owner-run identity commands (MS-00a). None of them is an MCP tool. Output,
// logs and errors carry codes, ids and counts only: never a phone number, JID,
// name or message text.

// cmdPeopleBackfill passes stored WhatsApp senders through the ingest join.
// Dry run by default; --apply writes. It runs as the processor role (the same
// role that performs the join at ingest), never as the retention role.
func cmdPeopleBackfill(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("people-backfill", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "write the joins (default is a dry run that changes nothing)")
	reviewed := fs.Bool("i-reviewed-the-dry-run", false, "with --apply: proceed without a matching dry-run report from the last 24 hours (audited; needs --approver)")
	approver := fs.String("approver", "", "with --i-reviewed-the-dry-run: who reviewed the dry run")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var reviewedBy string
	if *reviewed {
		if !*apply {
			return errors.New("people-backfill: --i-reviewed-the-dry-run needs --apply")
		}
		var err error
		if reviewedBy, err = requireApprover("people-backfill", *approver); err != nil {
			return err
		}
	}
	st, err := openProcessorStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	counts, err := st.RunBackfill(ctx, *apply, reviewedBy)
	if errors.Is(err, store.ErrBackfillNotReviewed) {
		return errors.New("people-backfill: --apply needs a dry run from the last 24 hours with the same counts; run people-backfill without --apply first (or pass --i-reviewed-the-dry-run --approver=NAME)")
	}
	if err != nil {
		return err
	}
	slog.Info("people_backfill", "apply", *apply, "reviewed_flag", reviewedBy != "", "senders", counts.Senders, "joins", counts.Proposed)
	return printJSON(map[string]any{"dry_run": !*apply, "report": counts})
}

// cmdPeopleUnmerge splits one recorded merge, or lists them. Owner only: it
// connects as context_owner.
func cmdPeopleUnmerge(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("people-unmerge", flag.ContinueOnError)
	list := fs.Bool("list", false, "list recorded merges (ids and codes) and exit")
	mergeID := fs.String("merge-id", "", "merge id from --list")
	origin := fs.String("origin", "", "split every open merge of this origin (ingest, backfill, contact_arrival)")
	runFlag := fs.String("run", "", "with --origin=backfill: only the merges one apply made (its run_id)")
	sinceFlag := fs.String("since", "", "with --origin: only merges made at or after this RFC3339 time (a backfill apply prints run_at)")
	approver := fs.String("approver", "", "name of the person who approved this change")
	yes := fs.Bool("i-have-owner-yes", false, "confirm the owner has given a fresh yes for this change")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var approvedBy string
	if !*list {
		var err error
		if approvedBy, err = requireApproval("people-unmerge", *approver, *yes); err != nil {
			return err
		}
	}
	st, err := openOwnerStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	if *list {
		merges, err := st.ListMerges(ctx, true, 200)
		if err != nil {
			return err
		}
		rows := make([]map[string]any, 0, len(merges))
		for _, m := range merges {
			rows = append(rows, map[string]any{
				"merge_id": m.ID, "from_person": m.From, "into_person": m.Into,
				"reason": m.Reason, "origin": m.Origin, "created_at": m.CreatedAt.UTC().Format(time.RFC3339Nano),
			})
		}
		return printJSON(map[string]any{"open_merges": rows})
	}
	const note = "owner confirmations on the moved identities were cleared (fail closed); confirm again with people-confirm if wanted"
	if *origin != "" {
		if *mergeID != "" {
			return errors.New("people-unmerge: give --merge-id or --origin, not both")
		}
		var since time.Time
		if *sinceFlag != "" {
			t, err := time.Parse(time.RFC3339Nano, *sinceFlag)
			if err != nil {
				return errors.New("people-unmerge: --since must be RFC3339")
			}
			since = t
		}
		var run uuid.UUID
		if *runFlag != "" {
			if run, err = uuid.Parse(*runFlag); err != nil {
				return errors.New("people-unmerge: --run must be a uuid (a backfill apply prints run_id)")
			}
		}
		n, res, err := st.UnmergeBulk(ctx, *origin, since, run)
		if err != nil {
			return fmt.Errorf("people-unmerge: %w", err)
		}
		slog.Info("people_unmerge_bulk", "origin", *origin, "approver", approvedBy, "merges", n,
			"identities", res.Identities, "documents", res.Documents)
		return printJSON(map[string]any{
			"origin": *origin, "merges_undone": n, "identities_restored": res.Identities,
			"documents_restored": res.Documents, "identities_unconfirmed": res.Unconfirmed, "note": note,
		})
	}
	if *sinceFlag != "" || *runFlag != "" {
		return errors.New("people-unmerge: --since and --run need --origin")
	}
	id, err := uuid.Parse(*mergeID)
	if err != nil {
		return errors.New("people-unmerge: --merge-id must be a uuid (see --list)")
	}
	res, err := st.UnmergePeople(ctx, id)
	if err != nil {
		return fmt.Errorf("people-unmerge: %w", err)
	}
	slog.Info("people_unmerge", "merge_id", id.String(), "approver", approvedBy, "identities", res.Identities, "documents", res.Documents)
	return printJSON(map[string]any{
		"merge_id": id, "identities_restored": res.Identities, "documents_restored": res.Documents,
		"identities_unconfirmed": res.Unconfirmed, "note": note,
	})
}

// cmdPeopleConfirm marks one WhatsApp identity as owner-confirmed, the only
// way an identity becomes eligible for class A (MS-02). Owner only (context_owner). The value
// is read from the flag or from IDENTITY_VALUE and is never echoed or logged.
func cmdPeopleConfirm(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("people-confirm", flag.ContinueOnError)
	identityID := fs.String("identity-id", "", "identity row id")
	kind := fs.String("kind", "", "whatsapp_jid or whatsapp_lid (with --value or IDENTITY_VALUE)")
	value := fs.String("value", "", "the JID or LID; prefer the IDENTITY_VALUE env var so it stays out of shell history")
	approver := fs.String("approver", "", "name of the person who approved this change")
	yes := fs.Bool("i-have-owner-yes", false, "confirm the owner has given a fresh yes for this change")
	if err := fs.Parse(args); err != nil {
		return err
	}
	approvedBy, err := requireApproval("people-confirm", *approver, *yes)
	if err != nil {
		return err
	}
	st, err := openOwnerStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	var id uuid.UUID
	switch {
	case *identityID != "":
		id, err = uuid.Parse(*identityID)
		if err != nil {
			return errors.New("people-confirm: --identity-id must be a uuid")
		}
		err = st.ConfirmIdentityByID(ctx, id)
	case *kind != "":
		v := *value
		if v == "" {
			v = os.Getenv("IDENTITY_VALUE")
		}
		id, err = st.ConfirmIdentity(ctx, *kind, v)
	default:
		return errors.New("people-confirm: give --identity-id, or --kind with --value / IDENTITY_VALUE")
	}
	if err != nil {
		return fmt.Errorf("people-confirm: %w", err)
	}
	slog.Info("people_confirm", "identity_id", id.String(), "approver", approvedBy)
	return printJSON(map[string]any{"identity_id": id, "owner_confirmed": true})
}

// cmdPeopleUnconfirm revokes the owner confirmation on exactly one identity
// (50-r2 R2-F5). Owner role only; the identity is named by row id, never by a
// JID or number.
func cmdPeopleUnconfirm(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("people-unconfirm", flag.ContinueOnError)
	identityID := fs.String("identity-id", "", "identity row id")
	approver := fs.String("approver", "", "name of the person who approved this change")
	yes := fs.Bool("i-have-owner-yes", false, "confirm the owner has given a fresh yes for this change")
	if err := fs.Parse(args); err != nil {
		return err
	}
	approvedBy, err := requireApproval("people-unconfirm", *approver, *yes)
	if err != nil {
		return err
	}
	id, err := uuid.Parse(*identityID)
	if err != nil {
		return errors.New("people-unconfirm: --identity-id must be a uuid")
	}
	st, err := openOwnerStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.UnconfirmIdentityByID(ctx, id); err != nil {
		return fmt.Errorf("people-unconfirm: %w", err)
	}
	slog.Info("people_unconfirm", "identity_id", id.String(), "approver", approvedBy)
	return printJSON(map[string]any{"identity_id": id, "owner_confirmed": false})
}

// cmdPeopleListUnconfirmed lists WhatsApp identities the owner has not
// confirmed: identity id, person display name, masked handle. Never a number
// or JID. Owner role only.
func cmdPeopleListUnconfirmed(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("people-list-unconfirmed", flag.ContinueOnError)
	limit := fs.Int("limit", 200, "most rows to list (1 to 500)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := openOwnerStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	rows, err := st.ListUnconfirmed(ctx, *limit)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"unconfirmed": rows})
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
