package ingest_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// c-13: the processor must not drain a large WhatsApp history backfill in
// landing order while mail and calendar wait. The order is: live (any source),
// email backlog, DAV backlog, WhatsApp history; oldest first inside a band.
// These tests land through the real paths (the bridge, the runner) and read
// the order the claim hands the rows out in.

// oneItem is a puller that emits exactly the items it is given.
type oneItem struct {
	name  string
	items []ingest.Item
}

func (p *oneItem) Name() string { return p.name }
func (p *oneItem) Pull(ctx context.Context, _ json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	for _, it := range p.items {
		if err := emit(ctx, it); err != nil {
			return nil, err
		}
	}
	return json.RawMessage(`1`), nil
}

func landEmail(t *testing.T, st *store.Store, id string, date time.Time) {
	t.Helper()
	raw := []byte(`{"message_id":"` + id + `","subject":"s","body":"b"}`)
	if err := (&ingest.Runner{Store: st}).Run(context.Background(), &oneItem{name: "email", items: []ingest.Item{
		{SourceID: "mid:" + id, ReceivedAt: date, Payload: raw},
	}}); err != nil {
		t.Fatal(err)
	}
}

func landDAV(t *testing.T, st *store.Store, source, id string, backlog bool) {
	t.Helper()
	if err := (&ingest.Runner{Store: st}).Run(context.Background(), &oneItem{name: source, items: []ingest.Item{
		{SourceID: id, ReceivedAt: time.Now(), Payload: []byte(`{"uid":"` + id + `"}`), Backlog: backlog},
	}}); err != nil {
		t.Fatal(err)
	}
}

func waMessage(id string) payload.WhatsApp {
	return payload.WhatsApp{ChatJID: "44700900000@s.whatsapp.net", SenderJID: "44700900000@s.whatsapp.net",
		MessageID: id, Timestamp: time.Now().UTC(), Text: "hello"}
}

// ageRow backdates landed_at so "landed earlier" is real, not a clock race.
func ageRow(t *testing.T, st *store.Store, source, sourceID string, ago time.Duration) {
	t.Helper()
	if _, err := st.Pool.Exec(context.Background(),
		`UPDATE raw_items SET landed_at = now() - $3::float8 * interval '1 second' WHERE source = $1 AND source_id = $2`,
		source, sourceID, ago.Seconds()); err != nil {
		t.Fatal(err)
	}
}

// claimOrder drains the queue one row at a time and returns the source ids in
// the order the processor would see them.
func claimOrder(t *testing.T, st *store.Store) []string {
	t.Helper()
	var out []string
	for {
		rows, err := st.Claim(context.Background(), 1, time.Minute, 8)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return out
		}
		out = append(out, rows[0].SourceID)
	}
}

func assertOrder(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("claim order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("claim order = %v, want %v", got, want)
		}
	}
}

// A history row that landed first must come last: not ahead of a later email,
// a later DAV item or a later live WhatsApp message. Email goes before DAV,
// live goes before email backlog.
func TestWhatsAppHistoryLandedEarlierIsClaimedLast(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	old := time.Now().Add(-72 * time.Hour)

	if err := bridge.LandHistory(ctx, st, waMessage("HIST")); err != nil {
		t.Fatal(err)
	}
	ageRow(t, st, "whatsapp", "44700900000@s.whatsapp.net/HIST", 5*time.Hour)

	landEmail(t, st, "backlog", old)
	landDAV(t, st, "calendar", "dav-initial", true)
	if err := bridge.Land(ctx, st, waMessage("LIVE")); err != nil {
		t.Fatal(err)
	}

	assertOrder(t, claimOrder(t, st), []string{
		"44700900000@s.whatsapp.net/LIVE", // live beats the older email backlog
		"mid:backlog",                     // email before DAV
		"dav-initial",                     // DAV before WhatsApp history
		"44700900000@s.whatsapp.net/HIST", // landed first, claimed last
	})
}

// A live item from any source is claimed before an older email backlog row,
// even though the backlog row landed first.
func TestLiveItemFromAnySourceBeatsOlderEmailBacklog(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()

	landEmail(t, st, "old-backlog", time.Now().Add(-72*time.Hour))
	ageRow(t, st, "email", "mid:old-backlog", 3*time.Hour)

	landEmail(t, st, "idle-new", time.Now().Add(-time.Minute)) // new IDLE mail
	landDAV(t, st, "contacts", "dav-delta", false)             // fresh DAV change
	if err := bridge.Land(ctx, st, waMessage("LIVE")); err != nil {
		t.Fatal(err)
	}

	got := claimOrder(t, st)
	if len(got) != 4 || got[3] != "mid:old-backlog" {
		t.Fatalf("claim order = %v, want the old email backlog row last of the four", got)
	}
}

// Inside a band the oldest row still goes first.
func TestSameBandKeepsLandedAtOrder(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	for _, id := range []string{"H1", "H2", "H3"} {
		if err := bridge.LandHistory(ctx, st, waMessage(id)); err != nil {
			t.Fatal(err)
		}
	}
	ageRow(t, st, "whatsapp", "44700900000@s.whatsapp.net/H3", 3*time.Hour)
	ageRow(t, st, "whatsapp", "44700900000@s.whatsapp.net/H1", 2*time.Hour)
	ageRow(t, st, "whatsapp", "44700900000@s.whatsapp.net/H2", 1*time.Hour)
	p := "44700900000@s.whatsapp.net/"
	assertOrder(t, claimOrder(t, st), []string{p + "H3", p + "H1", p + "H2"})
}

// A failed row keeps its band when it is retried.
func TestRetriedRowKeepsItsBand(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if err := bridge.LandHistory(ctx, st, waMessage("HIST")); err != nil {
		t.Fatal(err)
	}
	histID := "44700900000@s.whatsapp.net/HIST"
	rows, err := st.Claim(ctx, 1, time.Minute, 8)
	if err != nil || len(rows) != 1 {
		t.Fatalf("claim: %v %v", rows, err)
	}
	if err := st.Fail(ctx, rows[0], context.DeadlineExceeded); err != nil {
		t.Fatal(err)
	}
	ageRow(t, st, "whatsapp", histID, 10*time.Hour)
	landEmail(t, st, "backlog", time.Now().Add(-72*time.Hour))
	got := claimOrder(t, st)
	if len(got) != 2 || got[0] != "mid:backlog" || got[1] != histID {
		t.Fatalf("claim order = %v, want the email row, then the retried history row", got)
	}
}

// Band choice is a pure function of what the connector knows.
func TestDefaultPriorityBands(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		source  string
		backlog bool
		at      time.Time
		want    store.Priority
	}{
		{"fresh email is live", "email", false, now.Add(-time.Minute), store.PriorityLive},
		{"old email is email backlog", "email", false, now.Add(-48 * time.Hour), store.PriorityEmail},
		{"email in a backlog listing", "email", true, now, store.PriorityEmail},
		{"DAV delta is live", "calendar", false, now, store.PriorityLive},
		{"DAV first listing is the DAV band", "contacts", true, now, store.PriorityDAV},
		{"live WhatsApp", "whatsapp", false, now, store.PriorityLive},
		{"plaud takes the email band", "plaud", false, now, store.PriorityEmail},
	}
	for _, c := range cases {
		if got := store.DefaultPriority(c.source, c.backlog, c.at, now); got != c.want {
			t.Errorf("%s: band %d, want %d", c.name, got, c.want)
		}
	}
	if !(store.PriorityLive < store.PriorityEmail && store.PriorityEmail < store.PriorityDAV && store.PriorityDAV < store.PriorityWhatsAppHistory) {
		t.Fatal("band order must be live < email < DAV < WhatsApp history")
	}
}
