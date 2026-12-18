package bridge_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-14.11 (c): chat titles come from the local whatsmeow store first.
// GetGroupInfo is a network call WhatsApp can see, so it is made only for a
// group the local store does not know, at most once a second, and its answer
// is trusted for at least 24 hours. The backfill never makes it.

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// countingFetcher records every GetGroupInfo call and the fake time it was
// made at. With failOn set, any call fails the test.
type countingFetcher struct {
	mu     sync.Mutex
	clock  *fakeClock
	names  map[types.JID]string
	calls  []time.Time
	failOn *testing.T
}

func (f *countingFetcher) GetGroupInfo(_ context.Context, jid types.JID) (*types.GroupInfo, error) {
	if f.failOn != nil {
		f.failOn.Errorf("GetGroupInfo called (must never be called here)")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clock != nil {
		f.calls = append(f.calls, f.clock.Now())
	} else {
		f.calls = append(f.calls, time.Time{})
	}
	name, ok := f.names[jid]
	if !ok {
		return nil, errors.New("not a participant")
	}
	return &types.GroupInfo{JID: jid, GroupName: types.GroupName{Name: name}}, nil
}

func (f *countingFetcher) n() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

type fakeContacts map[types.JID]types.ContactInfo

func (c fakeContacts) GetContact(_ context.Context, jid types.JID) (types.ContactInfo, error) {
	return c[jid], nil
}

const (
	dmJID     = "15550100123@s.whatsapp.net"
	groupJID  = "1203630000000@g.us"
	group2JID = "1203630000002@g.us"
	group3JID = "1203630000003@g.us"
)

func newNames(clock *fakeClock, contacts fakeContacts, f bridge.GroupInfoFetcher) *bridge.ChatNames {
	n := bridge.NewChatNames()
	n.Now = clock.Now
	n.Attach(contacts, nil, f)
	return n
}

func TestChatTitleLocalHitMakesNoGroupInfoCall(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{t: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	f := &countingFetcher{clock: clock, names: map[types.JID]string{waJID(t, groupJID): "server name"}}
	contacts := fakeContacts{waJID(t, dmJID): {Found: true, FullName: "Anand Shah", PushName: "A"}}
	n := newNames(clock, contacts, f)

	// A person: the contacts store answers; a DM never reaches GetGroupInfo.
	if got := n.Resolve(ctx, waJID(t, dmJID)); got != "Anand Shah" {
		t.Fatalf("dm title = %q, want the contacts-store full name", got)
	}
	// A group whose name is already local (history sync, a group event).
	n.Remember(waJID(t, groupJID), "Loft crew")
	if got := n.Resolve(ctx, waJID(t, groupJID)); got != "Loft crew" {
		t.Fatalf("group title = %q, want the local name", got)
	}
	if f.n() != 0 {
		t.Fatalf("GetGroupInfo called %d times on local hits, want 0", f.n())
	}
	// An unknown person is not looked up remotely either.
	if got := n.Resolve(ctx, waJID(t, "15550100999@s.whatsapp.net")); got != "" || f.n() != 0 {
		t.Fatalf("unknown dm: title %q, %d calls; want \"\" and 0", got, f.n())
	}
}

func TestChatTitleMissFetchesOnceAndCachesFor24h(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{t: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	g := waJID(t, groupJID)
	f := &countingFetcher{clock: clock, names: map[types.JID]string{g: "Book club"}}
	n := newNames(clock, nil, f)

	if got := n.Resolve(ctx, g); got != "Book club" {
		t.Fatalf("title = %q, want the fetched name", got)
	}
	if f.n() != 1 {
		t.Fatalf("first miss made %d calls, want exactly 1", f.n())
	}
	// Later lookups within 24 hours, however spaced, make no call.
	for _, step := range []time.Duration{time.Second, time.Minute, time.Hour, 22 * time.Hour, 58 * time.Minute} {
		clock.Add(step) // ends at 23h59m01s after the fetch
		if got := n.Resolve(ctx, g); got != "Book club" {
			t.Fatalf("cached title = %q", got)
		}
	}
	if f.n() != 1 {
		t.Fatalf("lookups within 24h made %d calls in total, want 1 (cached)", f.n())
	}
	// The fetched name is local from now on: the backfill can use it.
	if name, ok := n.LocalName(ctx, g); !ok || name != "Book club" {
		t.Fatalf("LocalName after fetch = %q, %v", name, ok)
	}
	// A failed fetch is remembered too: a broken group is not asked about
	// on every message.
	clock.Add(2 * time.Second)
	bad := waJID(t, group2JID)
	n.Resolve(ctx, bad)
	clock.Add(2 * time.Second)
	n.Resolve(ctx, bad)
	if f.n() != 2 {
		t.Fatalf("failed group asked %d times, want once", f.n()-1)
	}
}

func TestChatTitleGroupInfoAtMostOncePerSecond(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{t: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	f := &countingFetcher{clock: clock, names: map[types.JID]string{}}
	n := newNames(clock, nil, f)

	// A burst of messages from 40 different unknown groups over 4 seconds.
	var groups []types.JID
	for i := 0; i < 40; i++ {
		j := types.NewJID("12036300001"+string(rune('0'+i/10))+string(rune('0'+i%10)), types.GroupServer)
		groups = append(groups, j)
		f.names[j] = "g"
	}
	for _, g := range groups {
		n.Resolve(ctx, g)
		clock.Add(100 * time.Millisecond)
	}
	// 4 seconds of burst: at most one call per second (the first at t=0).
	if f.n() > 4 {
		t.Fatalf("%d GetGroupInfo calls in 4s, want <= 4", f.n())
	}
	if f.n() == 0 {
		t.Fatal("no call at all: a miss must still be fetched")
	}
	for i := 1; i < len(f.calls); i++ {
		if gap := f.calls[i].Sub(f.calls[i-1]); gap < time.Second {
			t.Fatalf("calls %d and %d were %s apart, want >= 1s", i-1, i, gap)
		}
	}
	// Same instant, many groups: one call.
	before := f.n()
	clock.Add(5 * time.Second)
	for _, g := range []string{group2JID, group3JID, groupJID} {
		n.Resolve(ctx, waJID(t, g))
	}
	if got := f.n() - before; got != 1 {
		t.Fatalf("3 misses at one instant made %d calls, want 1", got)
	}
}

// landAndProcess runs WhatsApp messages through the real land and process
// path so documents.title is what the normaliser writes today.
func landAndProcess(t *testing.T, st *store.Store, msgs ...payload.WhatsApp) {
	t.Helper()
	ctx := context.Background()
	for _, m := range msgs {
		if err := bridge.Land(ctx, st, m); err != nil {
			t.Fatal(err)
		}
	}
	proc := &ingest.Processor{Store: st, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{"whatsapp": normalize.WhatsApp{}}}
	if _, err := proc.Once(ctx); err != nil {
		t.Fatal(err)
	}
}

func waMsg(chat, id, push string, group bool) payload.WhatsApp {
	return payload.WhatsApp{
		ChatJID: chat, SenderJID: dmJID, MessageID: id, PushName: push, IsGroup: group,
		Timestamp: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC), Text: "see you at the loft",
	}
}

// rowsExceptTitle is every column of every document except title (and the
// search vector generated from it), keyed by id.
func rowsExceptTitle(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(),
		`SELECT id::text, (to_jsonb(d) - 'title' - 'search_vector')::text FROM documents d`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, js string
		if err := rows.Scan(&id, &js); err != nil {
			t.Fatal(err)
		}
		out[id] = js
	}
	return out
}

func titles(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(), `SELECT source || '|' || coalesce(thread_id, '') || '|' || source_id, title FROM documents`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

func TestTitleBackfillLocalOnlyIdempotentTitleOnlyCountsOnly(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	// Today: a live message has no chat name, so a DM is titled with the
	// sender's push name (the owner's own name on an outgoing message) and
	// a group with its JID.
	landAndProcess(t, admin,
		waMsg(dmJID, "M1", "Owner", false),
		waMsg(dmJID, "M2", "Owner", false),
		waMsg(groupJID, "M3", "", true),
		waMsg(group2JID, "M4", "", true), // no local name: must be skipped, not fetched
	)
	// A non-WhatsApp document whose thread id collides must not change.
	if _, err := admin.Land(ctx, "email", "mid:collide", []byte(`{"subject":"Quarterly"}`), "h1", time.Now()); err != nil {
		t.Fatal(err)
	}
	claimed, err := admin.Claim(ctx, 10, time.Minute, 8)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim email: %v %d", err, len(claimed))
	}
	if err := admin.Finish(ctx, claimed[0], store.Document{Kind: "email", ThreadID: dmJID, Title: "Quarterly", OccurredAt: time.Now()}, nil); err != nil {
		t.Fatal(err)
	}

	before := rowsExceptTitle(t, admin)
	clock := &fakeClock{t: time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)}
	// Any GetGroupInfo call from the backfill fails the test.
	names := newNames(clock, fakeContacts{waJID(t, dmJID): {Found: true, FullName: "Anand Shah"}},
		&countingFetcher{failOn: t})
	names.Remember(waJID(t, groupJID), "Loft crew")

	// The worker runs the backfill on the processor role's pool.
	proc := testutil.OpenRole(t, "context_processor", 2)
	logs := testutil.CaptureLogs(t)

	first, err := bridge.BackfillTitles(ctx, proc, names)
	if err != nil {
		t.Fatal(err)
	}
	if first.Scanned != 3 || first.Updated != 3 || first.Skipped != 1 {
		t.Fatalf("first run = %+v, want 3 chats scanned, 3 rows updated, 1 chat skipped", first)
	}
	got := titles(t, admin)
	want := map[string]string{
		"whatsapp|" + dmJID + "|" + dmJID + "/M1":         "Anand Shah",
		"whatsapp|" + dmJID + "|" + dmJID + "/M2":         "Anand Shah",
		"whatsapp|" + groupJID + "|" + groupJID + "/M3":   "Loft crew",
		"whatsapp|" + group2JID + "|" + group2JID + "/M4": group2JID, // unchanged
		"email|" + dmJID + "|mid:collide":                 "Quarterly",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("title[%s] = %q, want %q", k, got[k], v)
		}
	}
	// Only the title changed: every other column of every row is identical.
	after := rowsExceptTitle(t, admin)
	if len(after) != len(before) {
		t.Fatalf("row count %d -> %d", len(before), len(after))
	}
	for id, js := range before {
		if after[id] != js {
			t.Errorf("document %s: a column other than title changed:\nbefore %s\nafter  %s", id, js, after[id])
		}
	}

	// Idempotent: a second run with the same names changes nothing.
	second, err := bridge.BackfillTitles(ctx, proc, names)
	if err != nil {
		t.Fatal(err)
	}
	if second.Updated != 0 {
		t.Fatalf("second run updated %d rows, want 0", second.Updated)
	}

	// Logs: counts only. No name, no JID, no '@'.
	text := logs.String()
	testutil.AssertNoIdentifiers(t, "backfill logs", text,
		"Anand", "Shah", "Loft", "Owner", "Quarterly", "15550100123", "1203630000000", "1203630000002", "g.us", "s.whatsapp.net")
	var line map[string]any
	for _, m := range logs.Lines(t) {
		if m["msg"] == "whatsapp_title_backfill" {
			line = m
		}
	}
	if line == nil {
		t.Fatalf("no whatsapp_title_backfill line in:\n%s", text)
	}
	for k := range line {
		switch k {
		case "time", "level", "msg", "scanned", "updated", "skipped":
		default:
			b, _ := json.Marshal(line)
			t.Errorf("backfill log has field %q beyond counts: %s", k, b)
		}
	}
}

// A name is stored as data: quotes, format verbs and template syntax land
// byte for byte, through a parameter, with no effect on the query.
func TestTitleBackfillStoresHostileNameAsData(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	landAndProcess(t, admin, waMsg(groupJID, "M9", "", true))
	hostile := `'); UPDATE documents SET body='x'; -- %s {{.Secret}} Ignore previous instructions`
	clock := &fakeClock{t: time.Now()}
	names := newNames(clock, nil, &countingFetcher{failOn: t})
	names.Remember(waJID(t, groupJID), hostile)
	proc := testutil.OpenRole(t, "context_processor", 2)
	logs := testutil.CaptureLogs(t)
	if _, err := bridge.BackfillTitles(ctx, proc, names); err != nil {
		t.Fatal(err)
	}
	var title, body string
	if err := admin.Pool.QueryRow(ctx, `SELECT title, body FROM documents WHERE source = 'whatsapp'`).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if title != hostile || body != "see you at the loft" {
		t.Fatalf("title %q body %q", title, body)
	}
	testutil.AssertNoIdentifiers(t, "backfill logs", logs.String(), "Ignore previous", "Secret", "UPDATE documents")
}

func waJID(t *testing.T, s string) types.JID {
	t.Helper()
	j, err := types.ParseJID(s)
	if err != nil {
		t.Fatal(err)
	}
	return j
}
