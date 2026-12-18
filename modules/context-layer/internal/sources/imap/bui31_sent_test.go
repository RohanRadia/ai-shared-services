package imap

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func sentMailRaw(id, to, subject string, at time.Time) []byte {
	return []byte("Message-ID: <" + id + "@mail.example.invalid>\r\n" +
		"From: Owner <owner@owner.example.com>\r\n" +
		"To: " + to + "\r\n" +
		"Subject: " + subject + "\r\n" +
		"Date: " + at.UTC().Format(time.RFC1123Z) + "\r\n\r\n" +
		"sent body " + id + "\r\n")
}

func readEmailCursor(t *testing.T, st *store.Store) Cursor {
	t.Helper()
	raw, err := st.GetCheckpoint(context.Background(), "email")
	if err != nil {
		t.Fatal(err)
	}
	var cur Cursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		t.Fatalf("unmarshal email checkpoint %s: %v", string(raw), err)
	}
	return cur
}

func healthBySource(t *testing.T, st *store.Store) map[string]store.Health {
	t.Helper()
	rows, err := st.ListHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Health{}
	for _, r := range rows {
		out[r.Source] = r
	}
	return out
}

// BUI-31 AC 1: single \Sent folder (even with a non-English name that does not
// match sentNames) is resolved via LIST "" "*", opened read-only (EXAMINE),
// recorded with role 'sent', and updates sent_sync + source_health('email_sent').
func TestBUI31_SentResolvedBySpecialUseOnlyAndExplicitRole(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Replace the default "Sent Messages" with a non-English folder flagged \Sent.
	srv.RemoveMailbox(mailfake.Sent)
	const customSent = "Envoyes-Custom"
	srv.AddMailbox(customSent, `\Sent`)

	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	srv.Deliver(mailfake.Inbox, mailRaw("in-1", "hello inbox"), now.Add(-2*time.Hour))
	srv.Deliver(customSent, sentMailRaw("sent-1", "alice@example.org", "Re: hello", now.Add(-1*time.Hour)), now.Add(-1*time.Hour))

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	// Read-only on the wire: EXAMINE, never SELECT; marker "Sent" never passed.
	if srv.CountCommand("SELECT") != 0 {
		t.Fatalf("SELECT was issued: %v", srv.Commands())
	}
	if srv.CountCommand("EXAMINE") < 2 {
		t.Fatalf("expected EXAMINE for INBOX and resolved Sent, got %v", srv.Commands())
	}
	for _, cmd := range srv.Commands() {
		if strings.Contains(cmd, `EXAMINE "Sent"`) || strings.Contains(cmd, `EXAMINE Sent`) {
			t.Fatalf("literal Sent marker was examined: %s", cmd)
		}
	}

	// Both messages landed, and the Sent copy got role = 'sent' despite custom name.
	var role, folder string
	if err := st.Pool.QueryRow(context.Background(), `
		SELECT l.role, l.folder
		FROM email_locations l
		JOIN raw_items r ON r.id = l.raw_item_id
		WHERE r.source_id = 'mid:sent-1@mail.example.invalid'
	`).Scan(&role, &folder); err != nil {
		t.Fatal(err)
	}
	if role != "sent" || folder != customSent {
		t.Fatalf("location = (%q, %q), want (sent, %q)", role, folder, customSent)
	}

	// Checkpoint records sent_sync ok with last_ok_at and since.
	cur := readEmailCursor(t, st)
	if cur.SentSync == nil || !cur.SentSync.Enabled || cur.SentSync.Status != "ok" || cur.SentSync.LastOKAt.IsZero() || cur.SentSync.Since.IsZero() {
		t.Fatalf("sent_sync = %+v, want enabled ok with last_ok_at and since", cur.SentSync)
	}
	// source_health mirrors email_sent = ok with persisted coverage start in lag_seconds.
	h := healthBySource(t, st)
	if es, ok := h[store.EmailSentHealthSource]; !ok || es.Status != "ok" || es.LastSuccessAt == nil {
		t.Fatalf("email_sent health = %+v (exists=%v), want ok with last_success_at", es, ok)
	} else if es.LagSeconds == nil || *es.LagSeconds != cur.SentSync.Since.UTC().Unix() {
		t.Fatalf("email_sent lag_seconds = %v, want coverage start unix %d", es.LagSeconds, cur.SentSync.Since.UTC().Unix())
	}
	if em := h["email"]; em.Status != "ok" || em.DegradedDetail != "" {
		t.Fatalf("email health = %+v, want ok", em)
	}
}

// BUI-31 AC 1: zero \Sent mailboxes (even when "Sent Messages" and "Sent" exist
// by name!) must NOT fall back to names: skip Sent, degrade with sent_not_found,
// and keep INBOX working.
func TestBUI31_SentZeroSpecialUseDegradesNoNameFallback(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Drop \Sent from "Sent Messages" and also create a literal "Sent" without \Sent.
	srv.SetMailboxAttrs(mailfake.Sent)
	srv.AddMailbox("Sent")
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	srv.Deliver(mailfake.Inbox, mailRaw("in-only", "inbox survives"), now)
	srv.Deliver(mailfake.Sent, sentMailRaw("must-not-land-1", "bob@example.org", "nope", now), now)
	srv.Deliver("Sent", sentMailRaw("must-not-land-2", "bob@example.org", "nope", now), now)

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	gotIDs := rawSourceIDs(t, st)
	if len(gotIDs) != 1 || gotIDs[0] != "mid:in-only@mail.example.invalid" {
		t.Fatalf("landed %v, want only INBOX message (no name fallback)", gotIDs)
	}
	cur := readEmailCursor(t, st)
	if cur.SentSync == nil || !cur.SentSync.Enabled || cur.SentSync.Status != "degraded" || cur.SentSync.Reason != SentReasonNotFound {
		t.Fatalf("sent_sync = %+v, want degraded sent_not_found", cur.SentSync)
	}
	h := healthBySource(t, st)
	if es := h[store.EmailSentHealthSource]; es.Status != "degraded" || es.DegradedDetail != SentReasonNotFound {
		t.Fatalf("email_sent health = %+v, want degraded sent_not_found", es)
	}
	// Sent-only degradation must NOT degrade the 'email' (INBOX) source.
	if em := h["email"]; em.Status != "ok" || em.DegradedDetail != "" {
		t.Fatalf("email health = %+v, want ok (INBOX unaffected by Sent-only degradation)", em)
	}
}

// BUI-31 AC 1: two \Sent mailboxes -> skip Sent, degrade with sent_ambiguous,
// keep INBOX working.
func TestBUI31_SentTwoSpecialUseDegradesAmbiguous(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	srv.AddMailbox("Sent Copy", `\Sent`)
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	srv.Deliver(mailfake.Inbox, mailRaw("in-amb", "inbox survives"), now)
	srv.Deliver(mailfake.Sent, sentMailRaw("amb-1", "bob@example.org", "nope", now), now)
	srv.Deliver("Sent Copy", sentMailRaw("amb-2", "bob@example.org", "nope", now), now)

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	gotIDs := rawSourceIDs(t, st)
	if len(gotIDs) != 1 || gotIDs[0] != "mid:in-amb@mail.example.invalid" {
		t.Fatalf("landed %v, want only INBOX message", gotIDs)
	}
	cur := readEmailCursor(t, st)
	if cur.SentSync == nil || cur.SentSync.Status != "degraded" || cur.SentSync.Reason != SentReasonAmbiguous {
		t.Fatalf("sent_sync = %+v, want degraded sent_ambiguous", cur.SentSync)
	}
	h := healthBySource(t, st)
	if es := h[store.EmailSentHealthSource]; es.Status != "degraded" || es.DegradedDetail != SentReasonAmbiguous {
		t.Fatalf("email_sent health = %+v, want degraded sent_ambiguous", es)
	}
	// Sent-only degradation must NOT degrade the 'email' (INBOX) source.
	if em := h["email"]; em.Status != "ok" || em.DegradedDetail != "" {
		t.Fatalf("email health = %+v, want ok (INBOX unaffected by Sent-only degradation)", em)
	}
}

// BUI-31: first Sent sync honours IMAP_SENT_SINCE_DAYS (older messages are not
// fetched); later syncs use the UID cursor and do not re-filter. Also verifies
// old checkpoints without sent_sync parse and round-trip cleanly.
func TestBUI31_FirstSentSyncHonoursSinceDaysAndLaterSyncUsesCursor(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	// Seed an old pre-BUI-31 checkpoint (no sent_sync key) with INBOX cursor 0.
	if err := st.SaveCheckpoint(context.Background(), "email", json.RawMessage(`{"mailboxes":{"INBOX":{"uid_validity":1,"uid":0}}}`)); err != nil {
		t.Fatal(err)
	}

	srv.Deliver(mailfake.Inbox, mailRaw("in-old", "old inbox ok"), now.AddDate(0, 0, -90))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-old-60d", "old@example.org", "old", now.AddDate(0, 0, -60)), now.AddDate(0, 0, -60))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-recent-5d", "recent@example.org", "recent", now.AddDate(0, 0, -5)), now.AddDate(0, 0, -5))

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.SentSinceDays = 45
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	// INBOX is unaffected (90-day-old inbox message landed); Sent skipped 60-day-old
	// message and landed only the 5-day-old one.
	got := rawSourceIDs(t, st)
	want := []string{"mid:in-old@mail.example.invalid", "mid:sent-recent-5d@mail.example.invalid"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after first sync landed %v, want %v", got, want)
	}
	cur1 := readEmailCursor(t, st)
	if cur1.SentSync == nil || cur1.SentSync.Status != "ok" {
		t.Fatalf("cur1.SentSync = %+v", cur1.SentSync)
	}
	firstSince := cur1.SentSync.Since
	wantSince := time.Date(now.AddDate(0, 0, -45).Year(), now.AddDate(0, 0, -45).Month(), now.AddDate(0, 0, -45).Day(), 0, 0, 0, 0, time.UTC)
	if !firstSince.Equal(wantSince) {
		t.Fatalf("first sent_sync.since = %v, want %v", firstSince, wantSince)
	}
	h1 := healthBySource(t, st)
	if es := h1[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != firstSince.Unix() {
		t.Fatalf("pull 1 email_sent lag_seconds = %v, want %d", es.LagSeconds, firstSince.Unix())
	}

	// Deliver a new Sent message and advance clock by 10 minutes; second sync
	// uses the UID cursor (no SINCE re-filter) and preserves sent_sync.since
	// (never widens even if SentSinceDays changes).
	later := now.Add(10 * time.Minute)
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-new", "new@example.org", "new", later), later)
	src.Now = func() time.Time { return later }
	src.SentSinceDays = 30
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatal(err)
	}

	got = rawSourceIDs(t, st)
	want = []string{"mid:in-old@mail.example.invalid", "mid:sent-new@mail.example.invalid", "mid:sent-recent-5d@mail.example.invalid"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("after second sync landed %v, want %v", got, want)
	}
	cur2 := readEmailCursor(t, st)
	if !cur2.SentSync.Since.Equal(firstSince) {
		t.Fatalf("sent_sync.since changed from %v to %v", firstSince, cur2.SentSync.Since)
	}
	if !cur2.SentSync.LastOKAt.Equal(later) {
		t.Fatalf("sent_sync.last_ok_at = %v, want %v", cur2.SentSync.LastOKAt, later)
	}
	h2 := healthBySource(t, st)
	if es := h2[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != firstSince.Unix() {
		t.Fatalf("pull 2 email_sent lag_seconds = %v, want unchanged %d", es.LagSeconds, firstSince.Unix())
	}
}

// BUI-31: if ALL existing Sent messages are older than IMAP_SENT_SINCE_DAYS on
// the first sync, Pull 1 lands 0 Sent messages without error and advances the
// frontier past them so Pull 2 never backfills older history.
func TestBUI31_FirstSentSyncAllOlderThanWindowDoesNotBackfillOnSecondSync(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-ancient", "old@example.org", "ancient", now.AddDate(0, 0, -120)), now.AddDate(0, 0, -120))

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.SentSinceDays = 45
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 1 failed: %v", err)
	}
	if got := rawSourceIDs(t, st); len(got) != 0 {
		t.Fatalf("pull 1 landed %v, want empty", got)
	}

	// Second pull with a newly delivered Sent message must land ONLY the new one.
	later := now.Add(5 * time.Minute)
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-fresh", "fresh@example.org", "fresh", later), later)
	src.Now = func() time.Time { return later }
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 2 failed: %v", err)
	}
	got := rawSourceIDs(t, st)
	if len(got) != 1 || got[0] != "mid:sent-fresh@mail.example.invalid" {
		t.Fatalf("pull 2 landed %v, want only sent-fresh", got)
	}
}

// BUI-31: a dispatcher-sent message later seen in Sent (including a custom
// \Sent folder name) stays one document and links to its outbox row.
func TestBUI31_DispatcherSentMessageSeenInSentIsOneDocumentLinkedToOutbox(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Use a non-English \Sent folder name to prove outbox_join honours item.Role == "sent".
	srv.RemoveMailbox(mailfake.Sent)
	const customSent = "Envoyes"
	srv.AddMailbox(customSent, `\Sent`)

	ctx := context.Background()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	const msgID = "bui31-disp-1@mail.example.invalid"

	// Create and transition an outbox email row to 'sent' with provider_id = <msgID>
	// through the real outbox functions (no direct state bypass).
	mcpRole := testutil.OpenRole(t, "context_mcp", 2)
	ownerRole := testutil.OpenRole(t, "context_owner", 2)
	dispRole := testutil.OpenRole(t, "context_dispatcher", 2)
	writerRole := testutil.OpenRole(t, "context_writer", 2)
	procRole := testutil.OpenRole(t, "context_processor", 2)
	if _, err := ownerRole.ClassAGateSet(ctx, true, "owner_cli", "test_open"); err != nil {
		t.Fatal(err)
	}
	if _, err := ownerRole.ControlEnable(ctx, "email", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	target := json.RawMessage(`{"mode":"new","from":"owner@owner.example.com","to":["nicole@swan-dolphin.example.org"],"cc":[]}`)
	body := json.RawMessage(`{"subject":"Re: Wednesday call","body_text":"Confirmed for 4:30pm UK."}`)
	draft, err := mcpRole.CreateDraft(ctx, "grokbot-drafter", "bui31-disp-1", "email", "email_new", "A", target, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := testutil.ApproveTokenForTest(t, mcpRole, draft.ID, draft.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("approve: %+v %v", r, err)
	}
	dispRole.SetClassAEligibility(alwaysEligible{})
	claim, err := dispRole.OutboxClaim(ctx, "email", "<"+msgID+">", time.Minute)
	if err != nil || claim.Code != "ok" {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	if err := dispRole.MarkSent(ctx, claim.ID, ""); err != nil {
		t.Fatal(err)
	}
	draftID := claim.ID

	raw := sentMailRaw("bui31-disp-1", "nicole@swan-dolphin.example.org", "Re: Wednesday call", now)
	srv.Deliver(customSent, raw, now)
	// Also deliver a copy to INBOX (same Message-ID) to verify single-document dedupe.
	srv.Deliver(mailfake.Inbox, raw, now)

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: writerRole}
	if err := runner.Run(ctx, src); err != nil {
		t.Fatal(err)
	}
	processAll(t, procRole)

	var docCount int
	var docID, rawID string
	if err := st.Pool.QueryRow(ctx, `SELECT count(*), min(id::text), min(raw_item_id::text) FROM documents WHERE source_id = $1`, "mid:"+msgID).Scan(&docCount, &docID, &rawID); err != nil {
		t.Fatal(err)
	}
	if docCount != 1 {
		t.Fatalf("documents for %s = %d, want 1", msgID, docCount)
	}

	var linkedRaw, linkedDoc *string
	if err := st.Pool.QueryRow(ctx, `SELECT raw_item_id::text, document_id::text FROM outbox.items WHERE id = $1::uuid`, draftID).Scan(&linkedRaw, &linkedDoc); err != nil {
		t.Fatal(err)
	}
	if linkedRaw == nil || *linkedRaw != rawID {
		t.Fatalf("outbox raw_item_id = %v, want %s", linkedRaw, rawID)
	}
	if linkedDoc == nil || *linkedDoc != docID {
		t.Fatalf("outbox document_id = %v, want %s", linkedDoc, docID)
	}
}

type alwaysEligible struct{}

func (alwaysEligible) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, store.ClassAOwnerConfirmed
}

// BUI-31: a UIDVALIDITY change on Sent re-applies the 45-day date bound so
// historical sent mail is never backfilled, advances coverage start only if
// later (never earlier / never widens), and keeps INBOX UIDVALIDITY rescan
// unbounded (unchanged).
func TestBUI31_SentUIDValidityChangeReappliesWindowAndKeepsINBOXUnchanged(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	srv.Deliver(mailfake.Inbox, mailRaw("in-old-90d", "old inbox ok"), now.AddDate(0, 0, -90))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-old-60d", "old@example.org", "old 60d", now.AddDate(0, 0, -60)), now.AddDate(0, 0, -60))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-recent-5d", "recent@example.org", "recent 5d", now.AddDate(0, 0, -5)), now.AddDate(0, 0, -5))

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.SentSinceDays = 45
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 1: %v", err)
	}

	want1 := []string{"mid:in-old-90d@mail.example.invalid", "mid:sent-recent-5d@mail.example.invalid"}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want1, ",") {
		t.Fatalf("pull 1 landed %v, want %v", got, want1)
	}
	cur1 := readEmailCursor(t, st)
	wantSince1 := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC) // Dec 15 - 45d
	if cur1.SentSync == nil || !cur1.SentSync.Since.Equal(wantSince1) {
		t.Fatalf("pull 1 sent_sync.since = %+v, want %v", cur1.SentSync, wantSince1)
	}

	// Advance clock by 10 days; add a Sent message older than the new 45d
	// window (Nov 5: 50d before Dec 25, though after Oct 31) and a fresh Sent
	// message, plus an ancient 120d-old INBOX message. Recreate both folders
	// (new UIDVALIDITY = 2).
	later := now.AddDate(0, 0, 10) // 2026-12-25
	srv.Deliver(mailfake.Inbox, mailRaw("in-ancient-120d", "ancient inbox still lands"), later.AddDate(0, 0, -120))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-mid-50d", "mid@example.org", "mid 50d", later.AddDate(0, 0, -50)), later.AddDate(0, 0, -50))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-fresh-1d", "fresh@example.org", "fresh 1d", later.AddDate(0, 0, -1)), later.AddDate(0, 0, -1))
	srv.ResetMailbox(mailfake.Inbox, 2)
	srv.ResetMailbox(mailfake.Sent, 2)

	src.Now = func() time.Time { return later }
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 2 (uidvalidity change): %v", err)
	}

	// Sent must NOT land sent-old-60d or sent-mid-50d; INBOX DOES land in-ancient-120d.
	want2 := []string{
		"mid:in-ancient-120d@mail.example.invalid",
		"mid:in-old-90d@mail.example.invalid",
		"mid:sent-fresh-1d@mail.example.invalid",
		"mid:sent-recent-5d@mail.example.invalid",
	}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want2, ",") {
		t.Fatalf("pull 2 landed %v, want %v", got, want2)
	}
	cur2 := readEmailCursor(t, st)
	wantSince2 := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC) // Dec 25 - 45d
	if cur2.SentSync == nil || !cur2.SentSync.Since.Equal(wantSince2) {
		t.Fatalf("pull 2 sent_sync.since = %+v, want advanced %v", cur2.SentSync, wantSince2)
	}
	h2 := healthBySource(t, st)
	if es := h2[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != wantSince2.Unix() {
		t.Fatalf("pull 2 email_sent lag_seconds = %v, want %d", es.LagSeconds, wantSince2.Unix())
	}

	// Never widen coverage: a UIDVALIDITY change with a tighter window (30d)
	// advances coverage to Nov 25, then a subsequent UIDVALIDITY change with
	// 45d (Nov 10, earlier) MUST keep coverage at Nov 25 (never earlier).
	srv.ResetMailbox(mailfake.Sent, 3)
	src.SentSinceDays = 30
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 3 (tighter 30d): %v", err)
	}
	wantSince3 := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC) // Dec 25 - 30d
	cur3 := readEmailCursor(t, st)
	if !cur3.SentSync.Since.Equal(wantSince3) {
		t.Fatalf("pull 3 sent_sync.since = %v, want %v", cur3.SentSync.Since, wantSince3)
	}
	h3 := healthBySource(t, st)
	if es := h3[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != wantSince3.Unix() {
		t.Fatalf("pull 3 email_sent lag_seconds = %v, want %d", es.LagSeconds, wantSince3.Unix())
	}

	srv.ResetMailbox(mailfake.Sent, 4)
	src.SentSinceDays = 45
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 4 (wider 45d must not widen coverage): %v", err)
	}
	cur4 := readEmailCursor(t, st)
	if !cur4.SentSync.Since.Equal(wantSince3) {
		t.Fatalf("pull 4 sent_sync.since widened from %v to %v", wantSince3, cur4.SentSync.Since)
	}
	h4 := healthBySource(t, st)
	if es := h4[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != wantSince3.Unix() {
		t.Fatalf("pull 4 email_sent lag_seconds widened to %v, want %d", es.LagSeconds, wantSince3.Unix())
	}
}

// BUI-31: Rescan (context ingest --reset-checkpoint, both ZeroUIDs+Rescan,
// direct Rescan, and ZeroUIDs-only after a mid-reset crash) re-applies the
// 45-day date bound on Sent, updates coverage start only if later (never
// earlier), and keeps INBOX rescan unbounded.
func TestBUI31_SentRescanReappliesWindowAndKeepsINBOXUnchanged(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	srv.Deliver(mailfake.Inbox, mailRaw("in-old-90d", "old inbox ok"), now.AddDate(0, 0, -90))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-old-60d", "old@example.org", "old 60d", now.AddDate(0, 0, -60)), now.AddDate(0, 0, -60))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-recent-5d", "recent@example.org", "recent 5d", now.AddDate(0, 0, -5)), now.AddDate(0, 0, -5))

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.SentSinceDays = 45
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 1: %v", err)
	}

	// Simulate `context ingest --reset-checkpoint` 10 days later: ZeroUIDs +
	// Rescan = true. Add an old INBOX message (120d) and an old Sent message
	// (50d) plus a recent Sent message (2d).
	later := now.AddDate(0, 0, 10) // 2026-12-25
	srv.Deliver(mailfake.Inbox, mailRaw("in-old-120d", "old inbox on rescan"), later.AddDate(0, 0, -120))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-old-50d", "old50@example.org", "old 50d", later.AddDate(0, 0, -50)), later.AddDate(0, 0, -50))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-new-2d", "new2@example.org", "new 2d", later.AddDate(0, 0, -2)), later.AddDate(0, 0, -2))

	rawCP, err := st.GetCheckpoint(context.Background(), "email")
	if err != nil {
		t.Fatal(err)
	}
	zeroed, err := ZeroUIDs(rawCP)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCheckpoint(context.Background(), "email", zeroed); err != nil {
		t.Fatal(err)
	}
	src.Rescan = true
	src.Now = func() time.Time { return later }
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 2 (reset-checkpoint): %v", err)
	}
	if src.Rescan {
		t.Fatal("Rescan was not cleared after pull")
	}

	want2 := []string{
		"mid:in-old-120d@mail.example.invalid",
		"mid:in-old-90d@mail.example.invalid",
		"mid:sent-new-2d@mail.example.invalid",
		"mid:sent-recent-5d@mail.example.invalid",
	}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want2, ",") {
		t.Fatalf("after reset-checkpoint landed %v, want %v", got, want2)
	}
	wantSince2 := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	cur2 := readEmailCursor(t, st)
	if cur2.SentSync == nil || !cur2.SentSync.Since.Equal(wantSince2) {
		t.Fatalf("after reset-checkpoint sent_sync.since = %+v, want %v", cur2.SentSync, wantSince2)
	}
	h2 := healthBySource(t, st)
	if es := h2[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != wantSince2.Unix() {
		t.Fatalf("after reset-checkpoint email_sent lag_seconds = %v, want %d", es.LagSeconds, wantSince2.Unix())
	}

	// Direct Rescan = true (without ZeroUIDs) with a tighter bound (20d)
	// advances coverage start to Dec 5; a subsequent Rescan with 45d (earlier)
	// MUST NOT widen coverage start back to Nov 10 and still skips sent-old-60d.
	src.SentSinceDays = 20
	src.Rescan = true
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 3 (direct rescan 20d): %v", err)
	}
	wantSince3 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	cur3 := readEmailCursor(t, st)
	if !cur3.SentSync.Since.Equal(wantSince3) {
		t.Fatalf("pull 3 sent_sync.since = %v, want %v", cur3.SentSync.Since, wantSince3)
	}
	h3 := healthBySource(t, st)
	if es := h3[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != wantSince3.Unix() {
		t.Fatalf("pull 3 email_sent lag_seconds = %v, want %d", es.LagSeconds, wantSince3.Unix())
	}

	src.SentSinceDays = 45
	src.Rescan = true
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 4 (direct rescan 45d): %v", err)
	}
	cur4 := readEmailCursor(t, st)
	if !cur4.SentSync.Since.Equal(wantSince3) {
		t.Fatalf("pull 4 sent_sync.since widened from %v to %v", wantSince3, cur4.SentSync.Since)
	}
	h4 := healthBySource(t, st)
	if es := h4[store.EmailSentHealthSource]; es.LagSeconds == nil || *es.LagSeconds != wantSince3.Unix() {
		t.Fatalf("pull 4 email_sent lag_seconds widened to %v, want %d", es.LagSeconds, wantSince3.Unix())
	}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want2, ",") {
		t.Fatalf("pull 4 landed %v, want unchanged %v (no old Sent backfill)", got, want2)
	}

	// Crash-recovery check: ZeroUIDs persisted without src.Rescan = true still
	// applies the date bound on Sent and does not backfill sent-old-60d.
	rawCP4, err := st.GetCheckpoint(context.Background(), "email")
	if err != nil {
		t.Fatal(err)
	}
	zeroed4, err := ZeroUIDs(rawCP4)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCheckpoint(context.Background(), "email", zeroed4); err != nil {
		t.Fatal(err)
	}
	src.Rescan = false
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 5 (zeroed checkpoint without Rescan): %v", err)
	}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want2, ",") {
		t.Fatalf("pull 5 landed %v, want unchanged %v (no old Sent backfill)", got, want2)
	}
}

// BUI-31: first Sent sync with a per-folder cap (FolderCap / capUIDs) pulls the
// lowest in-window UIDs first, then subsequent pulls continue by UID cursor so
// every in-window message is landed (even if the clock advances past 45d for
// remaining items) and older pre-window messages are never pulled.
func TestBUI31_FirstSentSyncWithFolderCapContinuesByCursor(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	// Two messages older than the 45-day window (UIDs 1, 2).
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-old-1", "old1@example.org", "old 1", now.AddDate(0, 0, -90)), now.AddDate(0, 0, -90))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-old-2", "old2@example.org", "old 2", now.AddDate(0, 0, -60)), now.AddDate(0, 0, -60))
	// Five messages inside the 45-day window (UIDs 3..7). Note UID 5 is 44 days
	// old at Pull 1 so advancing the clock by 2 days before Pull 2 proves Pull 2
	// resumes by UID cursor without dropping UID 5.
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-win-1", "w1@example.org", "win 1", now.AddDate(0, 0, -44)), now.AddDate(0, 0, -44))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-win-2", "w2@example.org", "win 2", now.AddDate(0, 0, -44)), now.AddDate(0, 0, -44))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-win-3", "w3@example.org", "win 3", now.AddDate(0, 0, -44)), now.AddDate(0, 0, -44))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-win-4", "w4@example.org", "win 4", now.AddDate(0, 0, -10)), now.AddDate(0, 0, -10))
	srv.Deliver(mailfake.Sent, sentMailRaw("sent-win-5", "w5@example.org", "win 5", now.AddDate(0, 0, -1)), now.AddDate(0, 0, -1))

	src := ms11Source(t, srv, "list", "INBOX", "Sent")
	src.SentSinceDays = 45
	src.FolderCap = 2
	src.Now = func() time.Time { return now }
	runner := &ingest.Runner{Store: st}

	// Pull 1: capped at 2 -> lands UIDs 3, 4; skips UIDs 1, 2.
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 1: %v", err)
	}
	want1 := []string{"mid:sent-win-1@mail.example.invalid", "mid:sent-win-2@mail.example.invalid"}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want1, ",") {
		t.Fatalf("pull 1 landed %v, want %v", got, want1)
	}
	cur1 := readEmailCursor(t, st)
	firstSince := cur1.SentSync.Since
	if cur1.Mailboxes[mailfake.Sent].Frontier != 4 || cur1.Mailboxes[mailfake.Sent].UID != 4 {
		t.Fatalf("pull 1 sent cursor = %+v, want UID=4 Frontier=4", cur1.Mailboxes[mailfake.Sent])
	}

	// Pull 2 (2 days later): resumes by UID cursor (> 4) -> lands UIDs 5, 6
	// (UID 5 is not lost even though 46d old now; UIDs 1, 2 are not pulled).
	later := now.AddDate(0, 0, 2)
	src.Now = func() time.Time { return later }
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 2: %v", err)
	}
	want2 := []string{
		"mid:sent-win-1@mail.example.invalid",
		"mid:sent-win-2@mail.example.invalid",
		"mid:sent-win-3@mail.example.invalid",
		"mid:sent-win-4@mail.example.invalid",
	}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want2, ",") {
		t.Fatalf("pull 2 landed %v, want %v", got, want2)
	}
	cur2 := readEmailCursor(t, st)
	if !cur2.SentSync.Since.Equal(firstSince) {
		t.Fatalf("pull 2 sent_sync.since changed from %v to %v", firstSince, cur2.SentSync.Since)
	}

	// Pull 3: finishes the remaining in-window message (UID 7).
	src.Now = func() time.Time { return later.Add(5 * time.Minute) }
	if err := runner.Run(context.Background(), src); err != nil {
		t.Fatalf("pull 3: %v", err)
	}
	want3 := []string{
		"mid:sent-win-1@mail.example.invalid",
		"mid:sent-win-2@mail.example.invalid",
		"mid:sent-win-3@mail.example.invalid",
		"mid:sent-win-4@mail.example.invalid",
		"mid:sent-win-5@mail.example.invalid",
	}
	if got := rawSourceIDs(t, st); strings.Join(got, ",") != strings.Join(want3, ",") {
		t.Fatalf("pull 3 landed %v, want %v", got, want3)
	}
	cur3 := readEmailCursor(t, st)
	if !cur3.SentSync.Since.Equal(firstSince) {
		t.Fatalf("pull 3 sent_sync.since changed from %v to %v", firstSince, cur3.SentSync.Since)
	}
}
