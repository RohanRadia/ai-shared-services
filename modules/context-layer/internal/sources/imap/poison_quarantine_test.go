package imap

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-448: a poison skip must show in ingest_quarantine and in
// source_health.quarantined (what observe prints), but only after the whole
// 60 minute confirmation, never on the first "listed but not returned".
func TestPoisonSkipIsQuarantinedAfterTheConfirmationPeriodOnly(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	src, clk := poisonFixture(t) // uid 50 is listed, never fetched; uid 900 is fine
	runner := &ingest.Runner{Store: st}

	// Confirmations at t+0, +10, ..., +50 minutes: each defers uid 50 and
	// nothing is quarantined yet.
	for i := 0; i < 6; i++ {
		if i > 0 {
			clk.Advance(10 * time.Minute)
		}
		if _, err := runner.RunCounted(ctx, src); err != nil {
			t.Fatalf("pull %d: a deferred uid must not fail the pull: %v", i+1, err)
		}
		q, err := st.ListQuarantine(ctx, "email")
		if err != nil {
			t.Fatal(err)
		}
		if len(q) != 0 {
			t.Fatalf("pull %d (t+%dm) quarantined %d UIDs before the 60 minute span", i+1, i*10, len(q))
		}
	}

	clk.Advance(10 * time.Minute) // t+60m: the third+ confirmation spans the hour
	if _, err := runner.RunCounted(ctx, src); err != nil {
		t.Fatalf("pull after the span: %v", err)
	}

	raw, err := st.GetCheckpoint(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	inbox := decodeCursor(t, raw).Mailboxes["INBOX"]
	if inbox.UIDValidity == 0 || inbox.UID != 900 {
		t.Fatalf("cursor = %+v, want UIDVALIDITY set and UID 900", inbox)
	}
	q, err := st.ListQuarantine(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 {
		t.Fatalf("quarantine rows = %d, want 1", len(q))
	}
	// The Message-ID is unknown (FETCH returned nothing), so the id is the
	// hash of mailbox/UIDVALIDITY/UID.
	wantID := store.ShortHash("INBOX/" + itoa32(inbox.UIDValidity) + "/50")
	if q[0].ItemID != wantID {
		t.Fatalf("item_id = %q, want %q", q[0].ItemID, wantID)
	}
	if q[0].Mailbox != "INBOX" || q[0].UID != 50 || q[0].SQLState != "POISN" {
		t.Fatalf("quarantine row = %+v, want INBOX / 50 / POISN", q[0])
	}
	health, err := st.ListHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := int64(-1)
	for _, h := range health {
		if h.Source == "email" {
			got = h.Quarantined
		}
	}
	if got != 1 {
		t.Fatalf("source_health.quarantined = %d, want 1 (observe shows this)", got)
	}
	if _, err := st.RawBySourceID(ctx, "email", "mid:after-poison@example.com"); err != nil {
		t.Fatalf("the mail after the skipped UID did not land: %v", err)
	}

	// Later pulls neither re-fetch nor count it again.
	if _, err := runner.RunCounted(ctx, src); err != nil {
		t.Fatal(err)
	}
	for _, h := range mustHealth(t, st) {
		if h.Source == "email" && h.Quarantined != 1 {
			t.Fatalf("quarantined = %d after a later pull, want 1", h.Quarantined)
		}
	}
}

func mustHealth(t *testing.T, st *store.Store) []store.Health {
	t.Helper()
	h, err := st.ListHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func itoa32(v uint32) string { return strconv.FormatUint(uint64(v), 10) }
