package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// The 013 backfill runs once on a live database that already holds pending
// rows of every source. A WhatsApp history sync has already run there, so
// pending WhatsApp rows must land in the history band, not the live band.
// The file is idempotent (IF NOT EXISTS), so the test puts rows back in their
// pre-013 state (priority default 1) and runs the real file again.
func TestClaimPriorityBackfillKeepsWhatsAppInHistoryBand(t *testing.T) {
	st := testutil.Store(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sql, err := os.ReadFile("../../migrations/013_claim_priority.sql")
	if err != nil {
		t.Fatal(err)
	}

	// The WhatsApp row landed first, so FIFO alone would claim it first.
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, landed_at, process_status, priority) VALUES
		 ('whatsapp', 'c@s.whatsapp.net/wa-pending', '{}', 'h1', now(), now() - interval '3 hours', 'pending', 1),
		 ('whatsapp', 'c@s.whatsapp.net/wa-failed',  '{}', 'h2', now(), now() - interval '3 hours', 'failed',  1),
		 ('whatsapp', 'c@s.whatsapp.net/wa-done',    '{}', 'h3', now(), now() - interval '3 hours', 'done',    1),
		 ('email',    'mid:e1',                      '{}', 'h4', now(), now() - interval '1 hour',  'pending', 1),
		 ('calendar', 'cal-1',                       '{}', 'h5', now(), now() - interval '2 hours', 'pending', 1),
		 ('contacts', 'card-1',                      '{}', 'h6', now(), now() - interval '2 hours', 'pending', 1)
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("apply 013: %v", err)
	}

	want := map[string]int{
		"c@s.whatsapp.net/wa-pending": 3,
		"c@s.whatsapp.net/wa-failed":  3,
		"c@s.whatsapp.net/wa-done":    1, // done rows are left alone
		"mid:e1":                      1,
		"cal-1":                       2,
		"card-1":                      2,
	}
	rows, err := st.Pool.Query(ctx, `SELECT source_id, priority FROM raw_items`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var id string
		var p int
		if err := rows.Scan(&id, &p); err != nil {
			t.Fatal(err)
		}
		got[id] = p
	}
	for id, p := range want {
		if got[id] != p {
			t.Errorf("%s: priority %d, want %d", id, got[id], p)
		}
	}

	// The later email row is claimed before the earlier WhatsApp rows.
	claimed, err := st.Claim(ctx, 3, time.Minute, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 3 {
		t.Fatalf("claimed %d rows, want 3", len(claimed))
	}
	order := map[string]int{}
	for i, c := range claimed {
		order[c.SourceID] = i
	}
	if _, ok := order["c@s.whatsapp.net/wa-pending"]; ok {
		t.Fatalf("WhatsApp history claimed among the first three: %v", order)
	}
	if _, ok := order["mid:e1"]; !ok {
		t.Fatalf("email not among the first three claimed: %v", order)
	}
}
