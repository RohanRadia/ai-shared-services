package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func setHealthAt(t *testing.T, st *store.Store, source, status string, successAgo, errorAgo time.Duration) {
	t.Helper()
	_, err := st.Pool.Exec(context.Background(), `
		INSERT INTO source_health (source, status, last_success_at, last_error_at, updated_at)
		VALUES ($1, $2, now() - $3::interval, now() - $4::interval, now())
		ON CONFLICT (source) DO UPDATE SET status = EXCLUDED.status,
		  last_success_at = EXCLUDED.last_success_at, last_error_at = EXCLUDED.last_error_at`,
		source, status, successAgo.String(), errorAgo.String())
	if err != nil {
		t.Fatal(err)
	}
}

func TestObserveFreshAndStale(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setHealthAt(t, st, "calendar", "ok", 5*time.Minute, 0)
	var out bytes.Buffer
	if err := observeHealth(ctx, st, time.Now(), &out); err != nil {
		t.Fatalf("fresh sources reported unhealthy: %v", err)
	}

	setHealthAt(t, st, "email", "ok", 45*time.Minute, 0) // over the 30 minute limit
	if err := observeHealth(ctx, st, time.Now(), &out); err == nil {
		t.Fatal("stale email not reported")
	}
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setHealthAt(t, st, "calendar", "ok", 20*time.Minute, 0) // over 3 x 5 minutes
	if err := observeHealth(ctx, st, time.Now(), &out); err == nil {
		t.Fatal("stale calendar not reported")
	}
}

func TestObserveWhatsAppDisconnectedOverSixHours(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	var out bytes.Buffer
	// The bridge writes "disconnected" before "error"; both count. The error
	// time is refreshed on every tick, so the outage is measured from the last
	// success.
	for _, status := range []string{"disconnected", "error"} {
		setHealthAt(t, st, "whatsapp", status, 7*time.Hour, time.Minute)
		if err := observeHealth(ctx, st, time.Now(), &out); err == nil {
			t.Fatalf("7h %s not reported", status)
		}
	}
	// A short disconnect is not yet an alert on the six hour rule, and is
	// reported by neither rule.
	setHealthAt(t, st, "whatsapp", "disconnected", time.Hour, time.Minute)
	if err := observeHealth(ctx, st, time.Now(), &out); err != nil {
		t.Fatalf("1h disconnect should not alert: %v", err)
	}
	// A quiet but connected session is not stale.
	setHealthAt(t, st, "whatsapp", "ok", time.Minute, 72*time.Hour)
	if err := observeHealth(ctx, st, time.Now(), &out); err != nil {
		t.Fatalf("connected whatsapp reported: %v", err)
	}
}

func TestObserveWhatsAppStaleAfterTwoHours(t *testing.T) {
	st := testutil.Store(t)
	var out bytes.Buffer
	setHealthAt(t, st, "whatsapp", "ok", 3*time.Hour, 72*time.Hour)
	if err := observeHealth(context.Background(), st, time.Now(), &out); err == nil {
		t.Fatal("whatsapp last_success_at 3h old not reported")
	}
}

// captureSlog swaps the default logger for one writing to buf.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestObserveLogsOkLineOnlyWhenHealthy(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setHealthAt(t, st, "calendar", "ok", 5*time.Minute, 0)
	setHealthAt(t, st, "whatsapp", "ok", time.Minute, 0)
	logs := captureSlog(t)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `msg="housekeeping observe ok"`) {
		t.Fatalf("healthy run did not log the ok line: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `msg="housekeeping observe ran"`) {
		t.Fatalf("healthy run did not log the ran line: %s", logs.String())
	}

	setHealthAt(t, st, "whatsapp", "disconnected", 7*time.Hour, time.Minute)
	logs.Reset()
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err == nil {
		t.Fatal("unhealthy run returned nil")
	}
	if strings.Contains(logs.String(), "housekeeping observe ok") {
		t.Fatalf("unhealthy run logged the ok line: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `msg="housekeeping observe ran"`) {
		t.Fatalf("unhealthy run did not log the ran line: %s", logs.String())
	}
}

// A designed processor error (8h backlog flag) still fails the job so
// job_failed fires, but the job did complete its checks: ran, not ok.
func TestObserveProcessorErrorLogsRanNotOk(t *testing.T) {
	st := testutil.Store(t)
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setHealthAt(t, st, "processor", "error", time.Minute, time.Minute)
	logs := captureSlog(t)
	if err := observeHealth(context.Background(), st, time.Now(), io.Discard); err == nil {
		t.Fatal("processor error did not fail observe")
	}
	out := logs.String()
	if !strings.Contains(out, `msg="housekeeping observe ran"`) || strings.Contains(out, "housekeeping observe ok") {
		t.Fatalf("want ran and no ok: %s", out)
	}
	if !strings.Contains(out, "processor: error") {
		t.Fatalf("processor error not reported: %s", out)
	}
}

// A failed read means the checks did not complete: neither line is logged.
func TestObserveReadFailureLogsNeitherLine(t *testing.T) {
	st := testutil.Store(t)
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	logs := captureSlog(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err == nil {
		t.Fatal("cancelled context did not fail observe")
	}
	out := logs.String()
	if strings.Contains(out, "housekeeping observe ran") || strings.Contains(out, "housekeeping observe ok") {
		t.Fatalf("heartbeat logged although checks did not complete: %s", out)
	}
}

func TestPoisonAfterStaysEightHours(t *testing.T) {
	if ingest.PoisonAfter != 8*time.Hour {
		t.Fatalf("PoisonAfter = %s, want 8h", ingest.PoisonAfter)
	}
}

func TestObserveWritesNothing(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, admin, "email", "ok", time.Minute, 0)
	ro, err := store.Open(ctx, roleURL(t, "context_mcp"))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := observeHealth(ctx, ro, time.Now(), &bytes.Buffer{}); err != nil {
		t.Fatalf("observe as context_mcp: %v", err)
	}
}

func TestHousekeepingModeRequired(t *testing.T) {
	if err := cmdHousekeeping(context.Background(), nil); err == nil {
		t.Fatal("missing --mode accepted")
	}
	if err := cmdHousekeeping(context.Background(), []string{"--mode=ingest"}); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestRetentionModePrunesOldSyncRequests(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO sync_requests (source, requester, requested_at, status) VALUES ('icloud_mail','old',now() - interval '31 days','done')`,
		`INSERT INTO sync_requests (source, requester, requested_at, status) VALUES ('icloud_calendar','recent',now() - interval '2 days','done')`,
		`INSERT INTO sync_requests (source, requester, requested_at, status) VALUES ('icloud_contacts','open-old',now() - interval '40 days','pending')`,
	} {
		if _, err := admin.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"EMAIL", "WHATSAPP", "PLAUD", "CALENDAR", "CONTACTS"} {
		t.Setenv("RETENTION_DAYS_"+k, "")
	}
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_retention"))
	if err := cmdHousekeeping(ctx, []string{"--mode=retention"}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := admin.Pool.QueryRow(ctx, `SELECT count(*) FROM sync_requests`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("%d sync_requests left, want 2 (recent and open kept)", n)
	}
}

func TestRetentionModeRefusesNonRetentionRole(t *testing.T) {
	testutil.Store(t)
	t.Setenv("DATABASE_URL_RETENTION", roleURL(t, "context_writer"))
	if err := cmdHousekeeping(context.Background(), []string{"--mode=retention"}); err == nil {
		t.Fatal("retention mode ran as context_writer")
	}
}

// SA-445: observe shows how many items were quarantined, and a source halted
// for quarantining too many is never ok, even right after a fresh success.
func TestObserveShowsQuarantinedAndFailsWhileHalted(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, admin, "email", "ok", time.Minute, 0)
	if err := admin.RecordQuarantine(ctx, store.Quarantine{Source: "email", ItemID: "0123456789ab", Mailbox: "INBOX", UID: 10482, SQLState: "22P05"}); err != nil {
		t.Fatal(err)
	}
	ro, err := store.Open(ctx, roleURL(t, "context_mcp"))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()

	logs := captureSlog(t)
	var out bytes.Buffer
	if err := observeHealth(ctx, ro, time.Now(), &out); err == nil {
		t.Fatal("unacknowledged quarantine row should fail observe")
	}
	if !strings.Contains(out.String(), `"quarantined": 1`) {
		t.Fatalf("observe output has no quarantined count: %s", out.String())
	}
	if !strings.Contains(logs.String(), "unacked_quarantine") || strings.Contains(logs.String(), "housekeeping observe ok") {
		t.Fatalf("observe log: %s", logs.String())
	}

	if err := admin.HaltForQuarantine(ctx, "email", "quarantine_halt: test"); err != nil {
		t.Fatal(err)
	}
	// A later success must not hide the halt.
	if err := admin.RecordSuccess(ctx, "email", 0); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	out.Reset()
	if err := observeHealth(ctx, ro, time.Now(), &out); err == nil {
		t.Fatal("observe ok while a source is halted for quarantine")
	}
	if strings.Contains(logs.String(), "housekeeping observe ok") {
		t.Fatalf("halted run logged the ok line: %s", logs.String())
	}
	if !strings.Contains(out.String(), `"quarantine_halted": true`) {
		t.Fatalf("observe output does not show the halt: %s", out.String())
	}
}

// SA-445 R3: WhatsApp quarantines (live after three refusals, every refused
// history message) show in observe per source, and a WhatsApp halt fails it.
func TestObserveShowsWhatsAppQuarantinedCount(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, admin, "whatsapp", "ok", time.Minute, 0)
	if err := admin.RecordQuarantine(ctx, store.Quarantine{Source: "whatsapp", ItemID: "0123456789ab", SQLState: "PARSE"}); err != nil {
		t.Fatal(err)
	}
	ro, err := store.Open(ctx, roleURL(t, "context_mcp"))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var out bytes.Buffer
	if err := observeHealth(ctx, ro, time.Now(), &out); err == nil {
		t.Fatal("unacknowledged whatsapp quarantine should fail observe")
	}
	var views []healthView
	if err := json.Unmarshal(out.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	var wa *healthView
	for i := range views {
		if views[i].Source == "whatsapp" {
			wa = &views[i]
		}
	}
	if wa == nil || wa.Quarantined != 1 {
		t.Fatalf("observe output has no whatsapp quarantined count: %s", out.String())
	}

	if err := admin.HaltForQuarantine(ctx, "whatsapp", "quarantine_halt: test"); err != nil {
		t.Fatal(err)
	}
	// The bridge's 30 s report records success; that must not hide the halt.
	if err := admin.RecordSuccess(ctx, "whatsapp", 0); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := observeHealth(ctx, ro, time.Now(), &out); err == nil {
		t.Fatal("observe ok while whatsapp is halted for quarantine")
	}
}

func setPending(t *testing.T, st *store.Store, source string, count, lastRunDeferred int, oldestAgo time.Duration) {
	t.Helper()
	var oldest any
	if oldestAgo > 0 {
		oldest = time.Now().Add(-oldestAgo)
	}
	if err := st.RecordPending(context.Background(), source, count, func() *time.Time {
		if oldestAgo <= 0 {
			return nil
		}
		ts := time.Now().Add(-oldestAgo)
		return &ts
	}(), lastRunDeferred); err != nil {
		t.Fatal(err)
	}
	_ = oldest
}

func TestObserveFailsWhenOldestPendingOlderThanTwoHours(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setPending(t, st, "email", 1, 1, 2*time.Hour+time.Minute)
	logs := captureSlog(t)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err == nil {
		t.Fatal("observe returned nil with a UID pending over 2 hours")
	}
	if !strings.Contains(logs.String(), "pending_too_old") || strings.Contains(logs.String(), "housekeeping observe ok") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestObserveAllowsPendingYoungerThanTwoHours(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setPending(t, st, "email", 3, 3, time.Hour)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err != nil {
		t.Fatalf("young pending UIDs should not fail observe: %v", err)
	}
}

func TestObserveFailsWhenMoreThanTenDeferredInOneRun(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setPending(t, st, "email", 11, 11, time.Minute)
	logs := captureSlog(t)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err == nil {
		t.Fatal("observe returned nil with 11 UIDs deferred in one run")
	}
	if !strings.Contains(logs.String(), "deferred_this_run") || strings.Contains(logs.String(), "housekeeping observe ok") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestObserveAllowsTenDeferredInOneRun(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setPending(t, st, "email", 10, 10, time.Minute)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err != nil {
		t.Fatalf("exactly 10 deferred UIDs should not fail observe: %v", err)
	}
}

func TestObserveFailsOnUnacknowledgedSkippedAndQuarantine(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "degraded", 5*time.Minute, 0)
	if err := st.RecordDegraded(ctx, "email", "3 uids skipped, UIDs: INBOX/15414, INBOX/118126, INBOX/119450"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO ingest_quarantine (source, item_id, mailbox, uid, sqlstate)
		VALUES ('email', 'b6d63f570568', 'INBOX', 15414, 'POISN'),
		       ('email', '80b4ddd1e9c4', 'INBOX', 119409, 'PARSE')
	`); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err == nil {
		t.Fatal("observe returned nil with unacknowledged skips and quarantine rows")
	}
	out := logs.String()
	if !strings.Contains(out, "email: degraded") || !strings.Contains(out, "unacked_quarantine") || strings.Contains(out, "housekeeping observe ok") {
		t.Fatalf("logs = %s", out)
	}
}

func TestObserveOKAfterAcknowledgementLeavesCheckpointSkippedList(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	checkpoint := []byte(`{"mailboxes":{"INBOX":{"uid_validity":1383598554,"uid":189740,"frontier":189740,"poison":[{"uid":15414,"skipped":true},{"uid":118126,"skipped":true},{"uid":119450,"skipped":true}]}}}`)
	if err := st.SaveCheckpoint(ctx, "email", checkpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO ingest_quarantine (source, item_id, mailbox, uid, sqlstate, acknowledged_at, acknowledged_by, ack_reason)
		VALUES
		  ('email', 'b6d63f570568', 'INBOX', 15414,  'POISN', now(), 'ops', 'reviewed §14.14 §14.16 §14.17'),
		  ('email', 'f69ede0290e7', 'INBOX', 118126, 'POISN', now(), 'ops', 'reviewed §14.16 §14.17'),
		  ('email', '1121f5635e4b', 'INBOX', 119450, 'POISN', now(), 'ops', 'reviewed §14.16 §14.17'),
		  ('email', '80b4ddd1e9c4', 'INBOX', 119409, 'PARSE', now(), 'ops', 'reviewed §14.16')
	`); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearDegraded(ctx, "email"); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err != nil {
		t.Fatalf("observe after ack should be ok: %v\n%s", err, logs.String())
	}
	if !strings.Contains(logs.String(), "housekeeping observe ok") {
		t.Fatalf("missing observe ok line: %s", logs.String())
	}
	got, err := st.GetCheckpoint(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	raw := string(got)
	if !strings.Contains(raw, "15414") || !strings.Contains(raw, "118126") || !strings.Contains(raw, "119450") || !strings.Contains(raw, "skipped") {
		t.Fatalf("checkpoint skipped list was pruned: %s", raw)
	}
}

func TestObserveFailsOnNewSkipAfterAcknowledgement(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO ingest_quarantine (source, item_id, mailbox, uid, sqlstate, acknowledged_at, acknowledged_by, ack_reason)
		VALUES ('email', 'b6d63f570568', 'INBOX', 15414, 'POISN', now(), 'ops', 'reviewed')
	`); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordDegraded(ctx, "email", "1 uids skipped, UIDs: INBOX/200001"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO ingest_quarantine (source, item_id, mailbox, uid, sqlstate)
		VALUES ('email', 'aaaaaaaaaaaa', 'INBOX', 200001, 'POISN')
	`); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err == nil {
		t.Fatal("observe returned nil after a new unacknowledged skip")
	}
	out := logs.String()
	if !strings.Contains(out, "email: degraded") || !strings.Contains(out, "unacked_quarantine") || strings.Contains(out, "housekeeping observe ok") {
		t.Fatalf("logs = %s", out)
	}
}

func TestObserveDoesNotFailNotesOnTwoHourPending(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	setHealthAt(t, st, "notes", "ok", 5*time.Minute, 0)
	setPending(t, st, "notes", 20, 20, 3*time.Hour)
	if err := observeHealth(ctx, st, time.Now(), io.Discard); err != nil {
		t.Fatalf("notes pending older than 2 hours must not fail observe: %v", err)
	}
}

// MS-04: a send channel tripped by a ban, logout or rejected login fails the
// hourly observe job (job_failed pages the owner). The worker's logs do not reach
// Cloud Logging, so the control row is the signal. A disabled channel that was
// never tripped (the default) is healthy.
func TestObserveFailsWhileASendChannelIsTripped(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	var out bytes.Buffer
	if err := observeHealth(ctx, st, time.Now(), &out); err != nil {
		t.Fatalf("default (disabled, never tripped) reported unhealthy: %v", err)
	}
	owner := testutil.OpenRole(t, "context_owner", 2)
	if _, err := owner.ControlEnable(ctx, "whatsapp", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	if err := observeHealth(ctx, st, time.Now(), &out); err != nil {
		t.Fatalf("an enabled channel reported unhealthy: %v", err)
	}
	if _, err := st.ControlTrip(ctx, "whatsapp", store.TripTemporaryBan); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := observeHealth(ctx, st, time.Now(), &out); err == nil {
		t.Fatal("a tripped channel was not reported")
	}
	// Past the alert window the channel is simply disabled: not an hourly page.
	if err := observeHealth(ctx, st, time.Now().Add(tripAlertWindow+time.Hour), &out); err != nil {
		t.Fatalf("a trip older than the window still alerts: %v", err)
	}
}

// BUI-31: housekeeping observe tolerates a missing email_sent row (INBOX-only)
// and status='not_configured', passes when fresh with persisted coverage start
// in lag_seconds, and fails when email_sent is stale (>30 min) or degraded.
func TestObserveEmailSentHealth(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	now := time.Now().UTC()
	covStart := time.Date(now.AddDate(0, 0, -45).Year(), now.AddDate(0, 0, -45).Month(), now.AddDate(0, 0, -45).Day(), 0, 0, 0, 0, time.UTC)

	setHealthAt(t, st, "email", "ok", 5*time.Minute, 0)
	// Missing email_sent row -> healthy.
	if err := observeHealth(ctx, st, now, io.Discard); err != nil {
		t.Fatalf("missing email_sent row failed observe: %v", err)
	}

	// Fresh ok email_sent with lag_seconds storing coverage start -> healthy.
	if err := st.RecordSentSyncHealth(ctx, true, "ok", "", now.Add(-5*time.Minute), covStart); err != nil {
		t.Fatal(err)
	}
	if err := observeHealth(ctx, st, now, io.Discard); err != nil {
		t.Fatalf("fresh email_sent failed observe: %v", err)
	}

	// Stale email_sent (>30 min) -> unhealthy.
	if err := st.RecordSentSyncHealth(ctx, true, "ok", "", now.Add(-35*time.Minute), covStart); err != nil {
		t.Fatal(err)
	}
	if err := observeHealth(ctx, st, now, io.Discard); err == nil {
		t.Fatal("stale email_sent (>30m) did not fail observe")
	}

	// Degraded email_sent -> unhealthy (while email stays ok).
	if err := st.RecordSentSyncHealth(ctx, true, "degraded", "sent_not_found", now.Add(-2*time.Minute), covStart); err != nil {
		t.Fatal(err)
	}
	if err := observeHealth(ctx, st, now, io.Discard); err == nil {
		t.Fatal("degraded email_sent did not fail observe")
	}

	// Disabled (not_configured) -> healthy even when last_success_at is older than 30 min.
	if err := st.RecordSentSyncHealth(ctx, true, "ok", "", now.Add(-2*time.Hour), covStart); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSentSyncHealth(ctx, false, "disabled", "sent_disabled", time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := observeHealth(ctx, st, now, io.Discard); err != nil {
		t.Fatalf("not_configured email_sent failed observe: %v", err)
	}
}
