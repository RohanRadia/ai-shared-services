package outboxfit

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// BUI-28 r13 follow-up (Security Reviewer ruling after draft 3a4850b6, migration 064):
// words_at (when the owner actually spoke) with a 24-hour window; verified_by.timestamp
// records when primary bot verified the words without a time-window check.

func TestBUI28R13b_WordsAtWindowAndBoundaries(t *testing.T) {
	e, _ := bui28Env(t)

	// 1. words_at 23 h old is accepted, even though the draft was just created (words before draft).
	d23h := e.ashDraft(t, "A", "email_new")
	words23h := time.Now().UTC().Add(-23 * time.Hour).Truncate(time.Second)
	verifiedNow := time.Now().UTC().Truncate(time.Second)
	ev23h := store.OwnerWordsEvidence{
		AshPosition: 7101,
		Timestamp:   verifiedNow.Format(time.RFC3339),
		ExactWords:  "yes send that once available",
	}
	words23hStr := words23h.In(time.FixedZone("BST", 3600)).Format(time.RFC3339) // non-UTC offset to check UTC conversion in audit + verbatim storage in approvals
	r, err := e.mcp.ApproveOwnerWords(ctx(t), d23h.ID, d23h.ContentSHA256, ashOwnerActor, ev23h, words23hStr)
	if err != nil || !r.OK || r.Code != "ok" {
		t.Fatalf("23 h old words_at: %+v %v, want ok", r, err)
	}

	// Verify approvals.owner_words stores words_at verbatim alongside ash_position, timestamp, exact_words.
	var rawOW []byte
	if err := e.admin.Pool.QueryRow(ctx(t),
		`SELECT owner_words FROM outbox.approvals WHERE draft_id = $1::uuid`, d23h.ID).Scan(&rawOW); err != nil {
		t.Fatal(err)
	}
	var ow map[string]any
	if err := json.Unmarshal(rawOW, &ow); err != nil {
		t.Fatal(err)
	}
	if ow["words_at"] != words23hStr || ow["timestamp"] != ev23h.Timestamp || ow["exact_words"] != ev23h.ExactWords || ow["ash_position"] != float64(7101) {
		t.Fatalf("approvals.owner_words = %s, want words_at=%q timestamp=%q", rawOW, words23hStr, ev23h.Timestamp)
	}

	// Verify 'approved' audit event has words_at = new words_at (UTC) and verified_at = verified_by.timestamp (UTC).
	_, det := e.r11ApprovedDetail(t, d23h.ID)
	wantWordsUTC := words23h.UTC().Format("2006-01-02T15:04:05Z")
	wantVerifiedUTC := verifiedNow.UTC().Format("2006-01-02T15:04:05Z")
	if det["words_at"] != wantWordsUTC {
		t.Errorf("audit words_at = %v, want %q", det["words_at"], wantWordsUTC)
	}
	if det["verified_at"] != wantVerifiedUTC {
		t.Errorf("audit verified_at = %v, want %q", det["verified_at"], wantVerifiedUTC)
	}

	// 2. Exact boundary: words_at equal to now() and exactly 24 h old are accepted.
	// Using SQL expressions based on pg_catalog.now() inside the same statement tests exact equality.
	dNow := e.ashDraft(t, "A", "email_new")
	var ok bool
	var code string
	evNowJSON := fmt.Sprintf(`{"ash_position":7102,"timestamp":%q,"exact_words":"yes"}`, verifiedNow.Format(time.RFC3339))
	if err := e.mcp.Pool.QueryRow(ctx(t),
		`SELECT ok, code FROM outbox.outbox_approve_owner_words($1::uuid, $2, $3, $4::jsonb,
		   to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'))`,
		dNow.ID, dNow.ContentSHA256, ashOwnerActor, evNowJSON).Scan(&ok, &code); err != nil || !ok || code != "ok" {
		t.Fatalf("words_at == now(): ok=%v code=%q err=%v, want ok", ok, code, err)
	}

	dExact24 := e.ashDraft(t, "A", "email_new")
	ev24JSON := fmt.Sprintf(`{"ash_position":7103,"timestamp":%q,"exact_words":"yes"}`, verifiedNow.Format(time.RFC3339))
	if err := e.mcp.Pool.QueryRow(ctx(t),
		`SELECT ok, code FROM outbox.outbox_approve_owner_words($1::uuid, $2, $3, $4::jsonb,
		   to_char((now() - interval '24 hours') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'))`,
		dExact24.ID, dExact24.ContentSHA256, ashOwnerActor, ev24JSON).Scan(&ok, &code); err != nil || !ok || code != "ok" {
		t.Fatalf("words_at == now() - 24h: ok=%v code=%q err=%v, want ok", ok, code, err)
	}

	// 3. Refusals: >24 h old -> words_at_too_old; future -> words_at_future; missing/blank -> words_at_required; malformed -> words_at_invalid.
	dRef := e.ashDraft(t, "A", "email_new")
	evRef := nextEvidence(7104)
	refCases := []struct {
		name    string
		wordsAt any
		want    string
	}{
		{"24h + 1s old", time.Now().UTC().Add(-24*time.Hour - time.Second).Format(time.RFC3339), "words_at_too_old"},
		{"25h old", time.Now().UTC().Add(-25 * time.Hour).Format(time.RFC3339), "words_at_too_old"},
		{"future +2s", time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339), "words_at_future"},
		{"future +1h", time.Now().UTC().Add(time.Hour).Format(time.RFC3339), "words_at_future"},
		{"null", nil, "words_at_required"},
		{"empty", "", "words_at_required"},
		{"blank spaces", "   \t\n ", "words_at_required"},
		{"no timezone", "2026-12-11T12:00:00", "words_at_invalid"},
		{"not a date", "not-a-timestamp", "words_at_invalid"},
		{"impossible calendar date", "2026-02-30T12:00:00Z", "words_at_invalid"},
		{"over 40 chars", "2026-12-11T12:00:00.12345678901234567890Z", "words_at_invalid"},
		{"missing seconds", "2026-12-11T12:00Z", "words_at_invalid"},
	}
	evRefRaw, _ := json.Marshal(evRef)
	for _, tc := range refCases {
		if err := e.mcp.Pool.QueryRow(ctx(t),
			`SELECT ok, code FROM outbox.outbox_approve_owner_words($1::uuid, $2, $3, $4::jsonb, $5)`,
			dRef.ID, dRef.ContentSHA256, ashOwnerActor, string(evRefRaw), tc.wordsAt).Scan(&ok, &code); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ok || code != tc.want {
			t.Errorf("%s: got (ok=%v, code=%q), want (false, %q)", tc.name, ok, code, tc.want)
		}
	}

	// 4. verified_by.timestamp 90 minutes old does NOT refuse when words_at is fresh.
	ev90 := store.OwnerWordsEvidence{
		AshPosition: 7105,
		Timestamp:   time.Now().UTC().Add(-90 * time.Minute).Truncate(time.Second).Format(time.RFC3339),
		ExactWords:  "yes send it",
	}
	freshWords := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second).Format(time.RFC3339)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dRef.ID, dRef.ContentSHA256, ashOwnerActor, ev90, freshWords); err != nil || !r.OK {
		t.Fatalf("90m-old verified_by.timestamp with fresh words_at: %+v %v, want ok", r, err)
	}
	_, det90 := e.r11ApprovedDetail(t, dRef.ID)
	if det90["words_at"] != freshWords || det90["verified_at"] != ev90.Timestamp {
		t.Errorf("90m audit detail = %v, want words_at=%q verified_at=%q", det90, freshWords, ev90.Timestamp)
	}

	// 5. Words spoken before draft was created (90 minutes ago, within 24 h) are accepted.
	dBefore := e.ashDraft(t, "B", "email_new")
	words90 := time.Now().UTC().Add(-90 * time.Minute).Truncate(time.Second).Format(time.RFC3339)
	evBefore := nextEvidence(7106)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dBefore.ID, dBefore.ContentSHA256, ashOwnerActor, evBefore, words90); err != nil || !r.OK {
		t.Fatalf("words_at 90m before draft created_at: %+v %v, want ok", r, err)
	}

	// 6. Audit chain remains valid.
	if ver, err := e.retention.AuditVerify(ctx(t), nil); err != nil || !ver.OK {
		t.Fatalf("audit verify: %+v %v", ver, err)
	}
}

func TestBUI28R13b_ReplayHashCapRGateAnd064Grants(t *testing.T) {
	e, _ := bui28Env(t)

	// Old 4-argument overload was dropped by migration 064.
	var oldOID *string
	if err := e.admin.Pool.QueryRow(ctx(t),
		`SELECT to_regprocedure('outbox.outbox_approve_owner_words(uuid, text, text, jsonb)')::text`).Scan(&oldOID); err != nil {
		t.Fatal(err)
	}
	if oldOID != nil {
		t.Fatalf("old 4-arg outbox_approve_owner_words still exists: %s", *oldOID)
	}

	// Replay, hash mismatch, R gate, and daily cap still refuse as before.
	d1 := e.ashDraft(t, "A", "email_new")
	ev1 := nextEvidence(7200)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d1.ID, bui28Hex(64, 'a'), ashOwnerActor, ev1, ev1.Timestamp); err != nil || r.OK || r.Code != "hash_mismatch" {
		t.Fatalf("wrong hash: %+v %v, want hash_mismatch", r, err)
	}
	if _, err := e.owner.RGateSet(ctx(t), false, "", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d1.ID, d1.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || r.OK || r.Code != "r_not_enabled" {
		t.Fatalf("R gate closed: %+v %v, want r_not_enabled", r, err)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test reopen", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d1.ID, d1.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || !r.OK {
		t.Fatalf("approve d1: %+v %v", r, err)
	}

	d2 := e.ashDraft(t, "A", "email_new")
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d2.ID, d2.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
		t.Fatalf("replay ash_position: %+v %v, want words_reused", r, err)
	}

	// Fill up to the 5/day r_daily_cap (d1 is #1, add #2..#5), then #6 is refused.
	for i := 2; i <= 5; i++ {
		d := d2
		if i > 2 {
			d = e.ashDraft(t, "A", "email_new")
		}
		ev := nextEvidence(int64(7200 + i))
		if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || !r.OK {
			t.Fatalf("approval #%d: %+v %v", i, r, err)
		}
	}
	d6 := e.ashDraft(t, "A", "email_new")
	ev6 := nextEvidence(7206)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), d6.ID, d6.ContentSHA256, ashOwnerActor, ev6, ev6.Timestamp); err != nil || r.OK || r.Code != "r_daily_cap" {
		t.Fatalf("6th approval: %+v %v, want r_daily_cap", r, err)
	}

	// Migration 064 is pure ASCII.
	sql := readMigration(t, "064_owner_words_at.sql")
	for i, r := range sql {
		if r > 0x7f {
			t.Errorf("064 contains non-ASCII rune U+%04X at byte %d", r, i)
			break
		}
	}
	if !strings.Contains(sql, "GRANT EXECUTE ON FUNCTION outbox.outbox_approve_owner_words(uuid, text, text, jsonb, text) TO context_mcp;") {
		t.Error("064 missing GRANT EXECUTE to context_mcp")
	}
}
