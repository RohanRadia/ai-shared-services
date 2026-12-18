package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/store"
)

// SyncRequestsKeep is how long finished sync_requests rows stay.
const SyncRequestsKeep = 30 * 24 * time.Hour

// staleLimits are the observer's thresholds (Option C brief 06). Email is
// held live by IMAP IDLE; calendar and contacts poll every 5 minutes, so three
// missed polls is stale. The bridge records a success on every report tick
// while connected, so WhatsApp is stale after two hours without one; a dead
// worker is caught that way. The bridge writes "disconnected" before "error",
// so both are judged on how long the outage has lasted (SA-404). The phone-side
// limits are 10 days (bridge error) and 14 days (WhatsApp unlinks).
var staleLimits = map[string]time.Duration{
	"email":      30 * time.Minute,
	"email_sent": 30 * time.Minute,
	"calendar":   15 * time.Minute,
	"contacts":   15 * time.Minute,
	"plaud":      48 * time.Hour,
	"whatsapp":   2 * time.Hour,
}

const whatsappDisconnectedLimit = 6 * time.Hour

// tripAlertWindow is how long a tripped send channel (a ban, a logout, a
// rejected login: MS-01 / MS-04) keeps failing the hourly observe job, which is
// the alert (job_failed). The worker's logs do not reach Cloud Logging (the Ops
// Agent is metrics-only), so the database row is what can page. After the window
// the channel simply stays disabled until the owner enables it.
const tripAlertWindow = 72 * time.Hour

// c-16: observe fails closed if deferred IMAP UIDs linger or arrive in a burst.
const oldestPendingLimit = 2 * time.Hour
const maxDeferredPerRun = 10

type healthView struct {
	Source        string     `json:"source"`
	Status        string     `json:"status"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	StaleFor      string     `json:"stale_for,omitempty"`
	Degraded      string     `json:"degraded,omitempty"`
	ItemsLanded   int64      `json:"items_landed"`
	// Quarantined is how many items could not be landed and were passed
	// (SA-445). QuarantineHalted means too many were and the source stopped.
	Quarantined      int64 `json:"quarantined"`
	QuarantineHalted bool  `json:"quarantine_halted,omitempty"`
	// PendingUIDs and OldestPendingAt are outstanding deferred (not
	// skipped) UIDs. LastRunDeferred is how many were deferred in the
	// last pull. OldestPendingAge is a duration string for operators.
	PendingUIDs      int        `json:"pending_uids,omitempty"`
	OldestPendingAt  *time.Time `json:"oldest_pending_at,omitempty"`
	OldestPendingAge string     `json:"oldest_pending_age,omitempty"`
	LastRunDeferred  int        `json:"last_run_deferred,omitempty"`
}

// observeHealth prints source_health to out and returns an error (so the job
// exits non-zero and logs at ERROR) when a source is stale, degraded or in
// error, when unacknowledged quarantine rows remain, or when the pending /
// deferred-this-run limits are exceeded. Acknowledged historical rows do
// not fail observe once degraded_detail is cleared. It never writes.
func observeHealth(ctx context.Context, st *store.Store, now time.Time, out io.Writer) error {
	rows, err := st.ListHealth(ctx)
	if err != nil {
		return err
	}
	unacked, err := st.UnacknowledgedQuarantineSources(ctx)
	if err != nil {
		return err
	}
	unackedSet := make(map[string]struct{}, len(unacked))
	for _, src := range unacked {
		unackedSet[src] = struct{}{}
	}
	var bad []string
	views := make([]healthView, 0, len(rows))
	for _, row := range rows {
		v := healthView{
			Source: row.Source, Status: row.Status, LastSuccessAt: row.LastSuccessAt,
			LastError: row.LastError, ItemsLanded: row.ItemsLanded,
			Quarantined: row.Quarantined, QuarantineHalted: row.QuarantineHaltedAt != nil,
			PendingUIDs: row.PendingUIDs, OldestPendingAt: row.OldestPendingAt,
			LastRunDeferred: row.LastRunDeferred,
		}
		if row.DegradedDetail != "" {
			v.Degraded = "yes"
		}
		if row.LastSuccessAt != nil {
			v.StaleFor = now.Sub(*row.LastSuccessAt).Round(time.Second).String()
		}
		if row.OldestPendingAt != nil {
			v.OldestPendingAge = now.Sub(*row.OldestPendingAt).Round(time.Second).String()
		}
		views = append(views, v)
		if row.QuarantineHaltedAt != nil {
			// Never ok while halted: a mass skip must not pass silently.
			bad = append(bad, row.Source+": quarantine_halt")
		}
		if _, ok := unackedSet[row.Source]; ok {
			bad = append(bad, row.Source+": unacked_quarantine")
		}
		if row.Status == "not_configured" {
			continue
		}
		switch {
		case row.Source == "whatsapp":
			// last_error_at is rewritten on every report tick while the bridge is
			// offline, so it never ages. The outage began when the last success
			// stopped; fall back to the first error only if there was none.
			if row.Status == "error" || row.Status == "disconnected" {
				since := row.LastSuccessAt
				if since == nil {
					since = row.LastErrorAt
				}
				if since != nil && now.Sub(*since) > whatsappDisconnectedLimit {
					bad = append(bad, row.Source+": disconnected")
				}
			}
		case row.Status == "error":
			bad = append(bad, row.Source+": error")
		case row.Status == "degraded" || row.DegradedDetail != "":
			bad = append(bad, row.Source+": degraded")
		}
		if limit, ok := staleLimits[row.Source]; ok && row.LastSuccessAt != nil && now.Sub(*row.LastSuccessAt) > limit {
			bad = append(bad, row.Source+": stale")
		}
		// The 2h pending-UID stall (and the burst deferral check) is for
		// IMAP. notes lag is 24h record-only (notes_stale), never this email.
		if row.Source != "notes" && row.Source != "reconcile" {
			if row.OldestPendingAt != nil && now.Sub(*row.OldestPendingAt) > oldestPendingLimit {
				bad = append(bad, row.Source+": pending_too_old")
			}
			if row.LastRunDeferred > maxDeferredPerRun {
				bad = append(bad, row.Source+": deferred_this_run")
			}
		}
	}
	// A send channel the kill switch tripped is an alert, not only a status. The
	// code is from the allow-list (temporary_ban, logged_out, ...): nothing
	// personal. Reading the control row writes nothing.
	for _, ch := range []string{"whatsapp", "email"} {
		c, err := st.ControlGet(ctx, ch)
		if err != nil {
			return err
		}
		if !c.Enabled && c.TrippedCode != "" && now.Sub(c.ChangedAt) <= tripAlertWindow {
			bad = append(bad, ch+": channel_tripped_"+c.TrippedCode)
		}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(views); err != nil {
		return err
	}
	var quarantined int64
	for _, v := range views {
		quarantined += v.Quarantined
	}
	for _, src := range unacked {
		seen := false
		for _, row := range rows {
			if row.Source == src {
				seen = true
				break
			}
		}
		if !seen {
			bad = append(bad, src+": unacked_quarantine")
		}
	}
	// Heartbeat: the job read source_health and quarantine and reached a
	// verdict, healthy or not. The 3-hour absence alert watches this line, so a
	// designed processor error (exit 1, job_failed) is not mistaken for a dead
	// job. Not emitted when a read above failed.
	slog.Info("housekeeping observe ran")
	if len(bad) > 0 {
		slog.Error("observe: unhealthy sources", "count", len(bad), "detail", bad, "quarantined", quarantined)
		return fmt.Errorf("one or more sources are unhealthy")
	}
	slog.Info("observe: all sources healthy", "sources", len(rows), "quarantined", quarantined)
	// The healthy-sources line (exact string; the absence alert watches "ran").
	slog.Info("housekeeping observe ok")
	return nil
}

// pruneSyncRequests deletes finished sync_requests older than SyncRequestsKeep.
func pruneSyncRequests(ctx context.Context, st *store.Store, now time.Time) error {
	n, err := st.PruneSyncRequests(ctx, now.Add(-SyncRequestsKeep))
	if err != nil {
		return err
	}
	slog.Info("housekeeping: sync_requests pruned", "rows", n)
	return nil
}

// cmdHousekeeping is the one scheduled Cloud Run job (Option C brief 06).
//
//	--mode=observe    hourly: report stale sources; DATABASE_URL (context_mcp,
//	                  read only). Writes nothing.
//	--mode=retention  daily: retention and sync_requests pruning as
//	                  context_retention (DATABASE_URL_RETENTION).
//
// A mode reads only its own database URL.
func cmdHousekeeping(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("housekeeping", flag.ContinueOnError)
	mode := fs.String("mode", "", "observe or retention")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch *mode {
	case "observe":
		return observeOnce(ctx)
	case "retention":
		return housekeepingRetention(ctx)
	default:
		return errors.New("housekeeping: --mode must be observe or retention")
	}
}

func observeOnce(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := openStoreAt(ctx, cfg, cfg.DatabaseURL, 2)
	if err != nil {
		return err
	}
	defer st.Close()
	return observeHealth(ctx, st, time.Now(), io.Discard)
}

func housekeepingRetention(ctx context.Context) error {
	days, err := config.RetentionDays()
	if err != nil {
		return err
	}
	st, err := openRetentionStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	return retentionJob(ctx, st, days, time.Now().UTC(), dbTipSource{st})
}

// retentionJob is the daily retention step. The send-audit verify and tip line
// run whatever happened in the earlier steps, so an earlier retention error
// never skips a day's chain check (Architect 51-r1 S2); all errors are joined.
func retentionJob(ctx context.Context, st *store.Store, days map[string]int, now time.Time, tips TipSource) error {
	var errs []error
	if len(days) == 0 {
		slog.Info("retention: no RETENTION_DAYS_* set, keeping everything")
	} else if err := applyRetention(ctx, st, days, true, now); err != nil {
		errs = append(errs, err)
	}
	if err := pruneSyncRequests(ctx, st, now); err != nil {
		errs = append(errs, err)
	}
	// MS-11c: hard-delete mail iCloud deleted more than two years ago, with its
	// derived data. A no-op until the mailbox sync has marked something.
	if c, err := st.PurgeDeletedMail(ctx, now, true); err != nil {
		errs = append(errs, fmt.Errorf("purge deleted mail: %w", err))
	} else if c.RawItems > 0 {
		slog.Info("retention deleted mail", "raw_items", c.RawItems, "documents", c.Documents, "identities", c.Identities, "people", c.People)
	}
	if err := sendAuditHousekeeping(ctx, st, tips); err != nil {
		errs = append(errs, err)
	}
	// MS-05: cross-check each self-chat approval against its landed message.
	if err := selfChatEvidenceCheck(ctx, st); err != nil {
		errs = append(errs, err)
	}
	// MS-10 AC7: an approval row with no matching request, a passkey- or card-approved
	// row with no approval, an approval or consumption with no audit event, an R send
	// with no notice, a notice queued too long.
	if err := approvalOrphanCheck(ctx, st); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Fixed log messages a Terraform log-based metric counts (infra/terraform/approval.tf).
const (
	approvalOrphanMsg = "approval.orphan"
	noticeStaleMsg    = "approval.notice.stale"
)

// approvalOrphanCheck logs approval.orphan (counts only) and fails the job when the
// approval tables and the audit chain disagree, and approval.notice.stale when an R
// notice has been queued for more than 15 minutes (it could not be sent). Both raise
// job_failed and their own alert.
func approvalOrphanCheck(ctx context.Context, st *store.Store) error {
	counts, err := st.ApprovalOrphans(ctx)
	if err != nil {
		return fmt.Errorf("approval orphans: %w", err)
	}
	var errs []error
	total := int64(0)
	for _, n := range counts {
		total += n
	}
	if total > 0 {
		slog.Error(approvalOrphanMsg, "approval_without_request", counts["approval_without_request"],
			"approved_row_without_approval", counts["approved_row_without_approval"],
			"approval_without_audit", counts["approval_without_audit"],
			"consumed_without_audit", counts["consumed_without_audit"],
			"r_consumed_without_notice", counts["r_consumed_without_notice"])
		errs = append(errs, errors.New("approval rows disagree with their requests or the audit"))
	}
	stale, err := st.NoticeBacklog(ctx)
	if err != nil {
		return fmt.Errorf("notice backlog: %w", err)
	}
	if stale > 0 {
		slog.Error(noticeStaleMsg, "queued", stale)
		errs = append(errs, errors.New("a post-send notice is stale"))
	}
	return errors.Join(errs...)
}
