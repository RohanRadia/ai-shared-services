package imap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/server"

	"github.com/example-org/ai-context-layer/internal/devimap"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/payload"
)

// countingBox is go-imap's memory mailbox with the sparse UIDs the test assigns.
// fetches counts UID FETCH commands so a batch size of 1 is visible.
type countingBox struct {
	*memory.Mailbox
	fetches int
}

func (b *countingBox) ListMessages(uid bool, seqset *goimap.SeqSet, items []goimap.FetchItem, ch chan<- *goimap.Message) error {
	b.fetches++
	return b.Mailbox.ListMessages(uid, seqset, items, ch)
}

// controlledBox is a memory mailbox whose FETCH and follow-up SEARCH can hide UIDs.
// dropFetch UIDs are never returned by FETCH. expungeOnFetch UIDs disappear from
// SEARCH after the first FETCH, which is a delete between SEARCH and FETCH.
type controlledBox struct {
	*memory.Mailbox
	dropFetch      map[uint32]bool
	expungeOnFetch map[uint32]bool
	// stripBody UIDs are returned by FETCH with no body section.
	stripBody map[uint32]bool
	// emptyBody UIDs are returned by FETCH with a present but empty body.
	emptyBody map[uint32]bool
	fetched   bool
	// fetchedUIDs records every UID a FETCH returned or hid, in order.
	fetchedUIDs []uint32
}

func (b *controlledBox) SearchMessages(uid bool, criteria *goimap.SearchCriteria) ([]uint32, error) {
	ids, err := b.Mailbox.SearchMessages(uid, criteria)
	if err != nil || !b.fetched {
		return ids, err
	}
	out := ids[:0]
	for _, id := range ids {
		if b.expungeOnFetch[id] {
			continue
		}
		out = append(out, id)
	}
	return out, nil
}

func (b *controlledBox) ListMessages(uid bool, seqset *goimap.SeqSet, items []goimap.FetchItem, ch chan<- *goimap.Message) error {
	b.fetched = true
	inner := make(chan *goimap.Message, 8)
	errc := make(chan error, 1)
	go func() {
		errc <- b.Mailbox.ListMessages(uid, seqset, items, inner)
	}()
	for msg := range inner {
		if msg != nil {
			b.fetchedUIDs = append(b.fetchedUIDs, msg.Uid)
		}
		if msg != nil && b.dropFetch[msg.Uid] {
			continue
		}
		if msg != nil && b.stripBody[msg.Uid] {
			cp := *msg
			cp.Body = nil
			msg = &cp
		}
		if msg != nil && b.emptyBody[msg.Uid] {
			cp := *msg
			cp.Body = map[*goimap.BodySectionName]goimap.Literal{
				&goimap.BodySectionName{}: nil,
			}
			msg = &cp
		}
		ch <- msg
	}
	close(ch)
	return <-errc
}

func TestSparseUIDsLandAndCheckpoint(t *testing.T) {
	// UIDs 50, 900 and 2500 with UIDNEXT 2501. A fixed window of 200 UIDs
	// starting at 1 misses 900 and 2500, and the next window 201:400 is still
	// short of both. SEARCH has to return the real UIDs.
	box := &countingBox{Mailbox: &memory.Mailbox{Messages: []*memory.Message{
		sparseMessage(50, "sparse-50", "fifty"),
		sparseMessage(900, "sparse-900", "nine hundred"),
		sparseMessage(2500, "sparse-2500", "two thousand"),
	}}}
	addr := serveIMAP(t, "owner@local", "localdev", box)
	src := &Source{
		Username:  "owner@local",
		Password:  "localdev",
		Mailboxes: []string{"INBOX"},
		Batch:     1,
		Dial: func(context.Context) (*client.Client, error) {
			return client.Dial(addr)
		},
	}

	ctx := context.Background()
	got, cursors, out, err := pullAll(ctx, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != 50 || got[1] != 900 || got[2] != 2500 {
		t.Fatalf("landed UIDs %v, want 50, 900, 2500", got)
	}
	if box.fetches != 3 {
		t.Fatalf("UID FETCH calls = %d, want 3 (one per batch)", box.fetches)
	}
	for i, uid := range []uint32{50, 900, 2500} {
		mb := cursors[i].Mailboxes["INBOX"]
		if mb.UID != uid {
			t.Fatalf("item %d cursor UID = %d, want %d (must not skip ahead)", i, mb.UID, uid)
		}
		if mb.UIDValidity != 1 {
			t.Fatalf("item %d validity = %d", i, mb.UIDValidity)
		}
	}
	final := decodeCursor(t, out)
	if final.Mailboxes["INBOX"].UID != 2500 || final.Mailboxes["INBOX"].UIDValidity != 1 {
		t.Fatalf("final checkpoint = %+v", final.Mailboxes["INBOX"])
	}

	box.fetches = 0
	again, _, out2, err := pullAll(ctx, src, out)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("second pull landed %v, want none", again)
	}
	if box.fetches != 0 {
		t.Fatalf("second pull fetched %d times, want 0", box.fetches)
	}
	if decodeCursor(t, out2).Mailboxes["INBOX"].UID != 2500 {
		t.Fatalf("second checkpoint = %s", out2)
	}
}

func TestCheckpointDoesNotSkipUnfetchedUIDs(t *testing.T) {
	box := &memory.Mailbox{Messages: []*memory.Message{
		sparseMessage(50, "low-50", "still here"),
		sparseMessage(900, "high-900", "later"),
	}}
	addr := serveIMAP(t, "owner@local", "localdev", box)
	src := &Source{
		Username:  "owner@local",
		Password:  "localdev",
		Mailboxes: []string{"INBOX"},
		Batch:     200,
		Dial: func(context.Context) (*client.Client, error) {
			return client.Dial(addr)
		},
	}
	// The production runs stored UID 400 after two empty windows.
	stored, err := json.Marshal(Cursor{Mailboxes: map[string]MailboxCursor{
		"INBOX": {UIDValidity: 1, UID: 400},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, _, out, err := pullAll(ctx, src, stored)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 900 {
		t.Fatalf("without rescan landed %v, want only 900", got)
	}
	if decodeCursor(t, out).Mailboxes["INBOX"].UID != 900 {
		t.Fatalf("checkpoint = %s", out)
	}

	src.Rescan = true
	got, _, out, err = pullAll(ctx, src, stored)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 50 || got[1] != 900 {
		t.Fatalf("rescan landed %v, want 50 then 900", got)
	}
	inbox := decodeCursor(t, out).Mailboxes["INBOX"]
	if inbox.UID != 900 || inbox.UIDValidity != 1 {
		t.Fatalf("rescan checkpoint = %+v", inbox)
	}
}

func TestDevIMAPFixtureLandsAndResumes(t *testing.T) {
	_, ln, err := devimap.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	src := &Source{
		Username:  devimap.Username,
		Password:  devimap.Password,
		Mailboxes: []string{"INBOX"},
		Batch:     2,
		Dial: func(context.Context) (*client.Client, error) {
			return client.Dial(ln.Addr().String())
		},
	}
	ctx := context.Background()
	got, _, out, err := pullAll(ctx, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Fatalf("fixture UIDs %v, want 1, 2, 3", got)
	}
	if decodeCursor(t, out).Mailboxes["INBOX"].UID != 3 {
		t.Fatalf("fixture checkpoint = %s", out)
	}
	again, _, _, err := pullAll(ctx, src, out)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("second fixture pull landed %v", again)
	}
}

func TestEmptyFetchDoesNotAdvanceCheckpoint(t *testing.T) {
	box := &controlledBox{Mailbox: &memory.Mailbox{Messages: []*memory.Message{
		sparseMessage(50, "gone-fetch-50", "present to search"),
		sparseMessage(900, "gone-fetch-900", "present to search"),
	}}, dropFetch: map[uint32]bool{50: true, 900: true}}
	src := dialSource(t, box)
	var n int
	out, err := src.Pull(context.Background(), nil, func(context.Context, ingest.Item) error {
		n++
		return nil
	})
	if err != nil {
		t.Fatalf("listed-but-not-returned UIDs must defer, not abort: %v", err)
	}
	if n != 0 {
		t.Fatalf("emitted %d items from an empty fetch", n)
	}
	inbox := decodeCursor(t, out).Mailboxes["INBOX"]
	if inbox.UID >= 50 {
		t.Fatalf("checkpoint UID = %d, want before the pending uid 50", inbox.UID)
	}
	if inbox.Frontier != 900 {
		t.Fatalf("frontier = %d, want 900", inbox.Frontier)
	}
	if poisonAttempts(inbox.Poison, 50) != 1 || poisonAttempts(inbox.Poison, 900) != 1 {
		t.Fatalf("poison = %+v, want both uids deferred at attempt 1", inbox.Poison)
	}
}

func TestExpungedBatchDoesNotError(t *testing.T) {
	box := &controlledBox{
		Mailbox: &memory.Mailbox{Messages: []*memory.Message{
			sparseMessage(50, "expunge-50", "gone"),
			sparseMessage(900, "expunge-900", "gone"),
		}},
		dropFetch:      map[uint32]bool{50: true, 900: true},
		expungeOnFetch: map[uint32]bool{50: true, 900: true},
	}
	got, _, out, err := pullAll(context.Background(), dialSource(t, box), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("emitted %v, want none", got)
	}
	if decodeCursor(t, out).Mailboxes["INBOX"].UID != 900 {
		t.Fatalf("checkpoint = %s, want UID 900 (both gone, nothing pending)", out)
	}
}

func TestExpungedUIDDoesNotBlockLaterMail(t *testing.T) {
	box := &controlledBox{
		Mailbox: &memory.Mailbox{Messages: []*memory.Message{
			sparseMessage(50, "expunge-50", "gone"),
			sparseMessage(900, "keep-900", "kept"),
		}},
		dropFetch:      map[uint32]bool{50: true},
		expungeOnFetch: map[uint32]bool{50: true},
	}
	got, _, out, err := pullAll(context.Background(), dialSource(t, box), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 900 {
		t.Fatalf("landed %v, want 900", got)
	}
	if decodeCursor(t, out).Mailboxes["INBOX"].UID != 900 {
		t.Fatalf("checkpoint = %s", out)
	}
}

// fakeClock is a settable clock for poison confirmations.
type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func poisonFixture(t *testing.T) (*Source, *fakeClock) {
	t.Helper()
	box := &controlledBox{Mailbox: &memory.Mailbox{Messages: []*memory.Message{
		sparseMessage(50, "poison-50", "never fetched"),
		sparseMessage(900, "after-poison", "lands after the skip"),
	}}, dropFetch: map[uint32]bool{50: true}}
	src := dialSource(t, box)
	clk := &fakeClock{t: time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)}
	src.Now = clk.Now
	return src, clk
}

// deferredPull runs one pull that must succeed (the missing UID is deferred,
// not fatal), must keep the contiguous cursor before uid 50, and returns the
// cursor the runner would save.
func deferredPull(t *testing.T, src *Source, raw json.RawMessage) json.RawMessage {
	t.Helper()
	got, _, out, err := pullAll(context.Background(), src, raw)
	if err != nil {
		t.Fatalf("pull failed, want success with uid 50 deferred: %v", err)
	}
	for _, u := range got {
		if u == 50 {
			t.Fatal("uid 50 landed although FETCH never returns it")
		}
	}
	if inbox := decodeCursor(t, out).Mailboxes["INBOX"]; inbox.UID >= 50 {
		t.Fatalf("cursor UID = %d, want before the pending uid 50", inbox.UID)
	}
	return out
}

func TestPoisonPullsInsideTheGapDoNotCount(t *testing.T) {
	src, clk := poisonFixture(t)
	var raw json.RawMessage
	// Under IDLE a pull can run every few seconds. Ten pulls in ten minutes
	// are one confirmation, so a slow iCloud delivery is never skipped.
	for i := 0; i < 10; i++ {
		raw = deferredPull(t, src, raw)
		inbox := decodeCursor(t, raw).Mailboxes["INBOX"]
		if poisonSkipped(inbox.Poison, 50) {
			t.Fatalf("pull %d skipped uid 50", i+1)
		}
		clk.Advance(time.Minute)
	}
	inbox := decodeCursor(t, raw).Mailboxes["INBOX"]
	if got := poisonAttempts(inbox.Poison, 50); got != 1 {
		t.Fatalf("confirmations = %d, want 1 (pulls inside the %s gap do not count)", got, poisonMinGap)
	}
	if poisonAttempts(inbox.Poison, 900) != 0 {
		t.Fatalf("uid 900 marked poison: %+v", inbox.Poison)
	}
}

func TestPoisonLateFetchLandsMessageAndClearsClock(t *testing.T) {
	box := &controlledBox{Mailbox: &memory.Mailbox{Messages: []*memory.Message{
		sparseMessage(50, "late-50", "slow delivery"),
	}}, dropFetch: map[uint32]bool{50: true}}
	src := dialSource(t, box)
	clk := &fakeClock{t: time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)}
	src.Now = clk.Now
	raw := deferredPull(t, src, nil)
	clk.Advance(10 * time.Minute)
	box.dropFetch = nil // the pull is synchronous, so no lock is needed
	got, _, out, err := pullAll(context.Background(), src, raw)
	if err != nil || len(got) != 1 || got[0] != 50 {
		t.Fatalf("late fetch landed %v err %v, want uid 50", got, err)
	}
	inbox := decodeCursor(t, out).Mailboxes["INBOX"]
	if inbox.UID != 50 || len(inbox.Poison) != 0 {
		t.Fatalf("after late fetch = %+v, want UID 50 and no poison clock", inbox)
	}
}

func TestPoisonConstants(t *testing.T) {
	if poisonFetchLimit != 3 || poisonMinGap != 10*time.Minute || poisonMinSpan != 60*time.Minute {
		t.Fatalf("poison rule = %d pulls, %s apart, %s span; want 3, 10m, 60m", poisonFetchLimit, poisonMinGap, poisonMinSpan)
	}
}

func TestPoisonSkipNeedsAnHourSpan(t *testing.T) {
	src, clk := poisonFixture(t)
	var raw json.RawMessage
	for _, min := range []int{0, 10, 20, 30, 40, 50} {
		if min > 0 {
			clk.Advance(10 * time.Minute)
		}
		raw = deferredPull(t, src, raw)
	}
	inbox := decodeCursor(t, raw).Mailboxes["INBOX"]
	if got := poisonAttempts(inbox.Poison, 50); got != 6 || poisonSkipped(inbox.Poison, 50) {
		t.Fatalf("at t+50m poison = %+v, want 6 confirmations, not skipped (span 50m)", inbox.Poison)
	}
	clk.Advance(9*time.Minute + 59*time.Second) // t+59m59s: no new confirmation
	raw = deferredPull(t, src, raw)
	if poisonSkipped(decodeCursor(t, raw).Mailboxes["INBOX"].Poison, 50) {
		t.Fatal("skipped before the 60 minute span")
	}
	clk.Advance(10 * time.Minute) // confirmation at t+69m59s, span >= 60m
	ctx, sink := ingest.WithDegradedSink(context.Background())
	got, _, out, err := pullAll(ctx, src, raw)
	if err != nil {
		t.Fatalf("pull after the span: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("after the span landed %v, want none (900 landed on the first pull)", got)
	}
	final := decodeCursor(t, out).Mailboxes["INBOX"]
	if final.UID != 900 || !poisonSkipped(final.Poison, 50) {
		t.Fatalf("final = %+v, want UID 900 and uid 50 skipped", final)
	}
	if want := "1 uids skipped, UIDs: INBOX/50"; sink.Detail() != want {
		t.Fatalf("degraded detail = %q, want %q", sink.Detail(), want)
	}
	// A later pull keeps reporting the skip and does not re-fetch or fail.
	ctx2, sink2 := ingest.WithDegradedSink(context.Background())
	again, _, _, err := pullAll(ctx2, src, out)
	if err != nil || len(again) != 0 {
		t.Fatalf("pull after skip: landed %v err %v", again, err)
	}
	if sink2.Detail() == "" {
		t.Fatal("a later pull stopped reporting the skipped uid")
	}
}

func TestZeroUIDsClearsPoison(t *testing.T) {
	raw, _ := json.Marshal(Cursor{Mailboxes: map[string]MailboxCursor{
		"INBOX": {UIDValidity: 1, UID: 900, Poison: []PoisonUID{{UID: 50, Attempts: 3, Skipped: true}}},
	}})
	out, err := ZeroUIDs(raw)
	if err != nil {
		t.Fatal(err)
	}
	inbox := decodeCursor(t, out).Mailboxes["INBOX"]
	if inbox.UID != 0 || len(inbox.Poison) != 0 || inbox.UIDValidity != 1 {
		t.Fatalf("after reset = %+v, want UID 0, no poison, validity kept", inbox)
	}
}

func TestLegacyPoisonAtLimitIsTreatedAsSkipped(t *testing.T) {
	cur := Cursor{Mailboxes: map[string]MailboxCursor{
		"INBOX": {Poison: []PoisonUID{{UID: 50, Attempts: 3}, {UID: 60, Attempts: 2}}},
	}}
	migratePoison(&cur)
	p := cur.Mailboxes["INBOX"].Poison
	if !p[0].Skipped || p[1].Skipped {
		t.Fatalf("poison = %+v, want only the entry at the old limit marked skipped", p)
	}
}

func TestRescanAppliesToFirstPullOnly(t *testing.T) {
	src, _ := poisonFixture(t)
	src.Rescan = true
	_, _, _, _ = pullAll(context.Background(), src, nil)
	if src.Rescan {
		t.Fatal("Rescan still set after the first pull; --loop would rescan every interval")
	}
}

func dialSource(t *testing.T, box backend.Mailbox) *Source {
	t.Helper()
	addr := serveIMAP(t, "owner@local", "localdev", box)
	return &Source{
		Username:  "owner@local",
		Password:  "localdev",
		Mailboxes: []string{"INBOX"},
		Batch:     200,
		Dial: func(context.Context) (*client.Client, error) {
			return client.Dial(addr)
		},
	}
}

func heldCursor(t *testing.T, err error) json.RawMessage {
	t.Helper()
	var held *ingest.CheckpointError
	if !errors.As(err, &held) || len(held.Cursor) == 0 {
		t.Fatalf("err = %v, want a checkpoint to store", err)
	}
	return held.Cursor
}

func serveIMAP(t *testing.T, user, pass string, box backend.Mailbox) string {
	t.Helper()
	srv := server.New(&testBackend{user: user, pass: pass, box: box})
	srv.AllowInsecureAuth = true
	srv.ErrorLog = log.New(io.Discard, "", 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

type testBackend struct {
	user, pass string
	box        backend.Mailbox
}

func (b *testBackend) Login(_ *goimap.ConnInfo, username, password string) (backend.User, error) {
	if username == b.user && password == b.pass {
		return &testUser{box: b.box}, nil
	}
	return nil, backend.ErrInvalidCredentials
}

type testUser struct {
	box backend.Mailbox
}

func (u *testUser) Username() string { return "owner" }
func (u *testUser) ListMailboxes(bool) ([]backend.Mailbox, error) {
	return []backend.Mailbox{u.box}, nil
}
func (u *testUser) GetMailbox(name string) (backend.Mailbox, error) {
	if name != "INBOX" {
		return nil, backend.ErrNoSuchMailbox
	}
	return u.box, nil
}
func (u *testUser) CreateMailbox(string) error         { return errors.New("read only") }
func (u *testUser) DeleteMailbox(string) error         { return errors.New("read only") }
func (u *testUser) RenameMailbox(string, string) error { return errors.New("read only") }
func (u *testUser) Logout() error                      { return nil }

func sparseMessage(uid uint32, id, body string) *memory.Message {
	raw := "From: Anand Shah <anand@example.com>\r\n" +
		"To: Context Owner <owner@example.com>\r\n" +
		"Subject: " + id + "\r\n" +
		"Date: Wed, 18 Nov 2026 14:10:00 +0000\r\n" +
		"Message-ID: <" + id + "@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		body + "\r\n"
	return &memory.Message{
		Uid:  uid,
		Date: time.Date(2026, 11, 18, 14, 10, 0, 0, time.UTC),
		Size: uint32(len(raw)),
		Body: []byte(raw),
	}
}

func pullAll(ctx context.Context, src *Source, raw json.RawMessage) ([]uint32, []Cursor, json.RawMessage, error) {
	var uids []uint32
	var cursors []Cursor
	out, err := src.Pull(ctx, raw, func(_ context.Context, item ingest.Item) error {
		if item.Poison {
			return nil // a skip is asserted by the SA-448 tests, not a landed uid
		}
		var email payload.Email
		if err := json.Unmarshal(item.Payload, &email); err != nil {
			return err
		}
		uids = append(uids, email.UID)
		var cur Cursor
		if len(item.Cursor) > 0 {
			if err := json.Unmarshal(item.Cursor, &cur); err != nil {
				return err
			}
		}
		cursors = append(cursors, cur)
		return nil
	})
	return uids, cursors, out, err
}

func decodeCursor(t *testing.T, raw json.RawMessage) Cursor {
	t.Helper()
	var cur Cursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		t.Fatal(err)
	}
	return cur
}
