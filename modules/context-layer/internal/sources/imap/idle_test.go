package imap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/server"

	"github.com/example-org/ai-context-layer/internal/ingest"
)

// ---- fake IMAP server with IDLE ------------------------------------------

// idleConn counts IDLE commands the client sends. go-imap's server already
// implements IDLE (RFC 2177), so the count is taken on the wire.
type idleConn struct {
	net.Conn
	srv *idleServer
}

func (c *idleConn) Write(p []byte) (int, error) {
	if bytes.HasSuffix(p, []byte(" IDLE\r\n")) {
		c.srv.mu.Lock()
		c.srv.entered++
		c.srv.mu.Unlock()
	}
	return c.Conn.Write(p)
}

// idleBox is a mailbox whose contents, UIDVALIDITY and search history the test
// controls.
type idleBox struct {
	mu       sync.Mutex
	mb       *memory.Mailbox
	validity uint32
	searches []string // UID set of every UID SEARCH, in order
}

func (b *idleBox) Name() string { return "INBOX" }
func (b *idleBox) Info() (*goimap.MailboxInfo, error) {
	return &goimap.MailboxInfo{Delimiter: "/", Name: "INBOX"}, nil
}
func (b *idleBox) Status(items []goimap.StatusItem) (*goimap.MailboxStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, err := b.mb.Status(items)
	if err != nil {
		return nil, err
	}
	st.Name = "INBOX"
	st.UidValidity = b.validity
	return st, nil
}
func (b *idleBox) SetSubscribed(bool) error { return nil }
func (b *idleBox) Check() error             { return nil }
func (b *idleBox) ListMessages(uid bool, set *goimap.SeqSet, items []goimap.FetchItem, ch chan<- *goimap.Message) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mb.ListMessages(uid, set, items, ch)
}
func (b *idleBox) SearchMessages(uid bool, c *goimap.SearchCriteria) ([]uint32, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.Uid != nil {
		b.searches = append(b.searches, c.Uid.String())
	}
	return b.mb.SearchMessages(uid, c)
}
func (b *idleBox) CreateMessage([]string, time.Time, goimap.Literal) error { return errors.New("ro") }
func (b *idleBox) UpdateMessagesFlags(bool, *goimap.SeqSet, goimap.FlagsOp, []string) error {
	return nil
}
func (b *idleBox) CopyMessages(bool, *goimap.SeqSet, string) error { return errors.New("ro") }
func (b *idleBox) Expunge() error                                  { return nil }

func (b *idleBox) add(msgs ...*memory.Message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mb.Messages = append(b.mb.Messages, msgs...)
}

// replace swaps the whole mailbox, as if it had been recreated.
func (b *idleBox) replace(validity uint32, msgs ...*memory.Message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.validity = validity
	b.mb = &memory.Mailbox{Messages: msgs}
}

func (b *idleBox) searchLog() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.searches...)
}

type idleServer struct {
	addr    string
	box     *idleBox
	updates chan backend.Update
	be      *idleBackend

	mu      sync.Mutex
	conns   []net.Conn
	dials   int
	entered int
}

func (s *idleServer) idleCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entered
}

func (s *idleServer) dial(context.Context) (*client.Client, error) {
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.conns = append(s.conns, c)
	s.dials++
	s.mu.Unlock()
	return client.New(&idleConn{Conn: c, srv: s})
}

func (s *idleServer) dialCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dials
}

// dropAll closes every client connection, as a network failure would.
func (s *idleServer) dropAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
}

// exists pushes an unsolicited EXISTS to every connection that selected INBOX.
func (s *idleServer) exists() {
	st := goimap.NewMailboxStatus("INBOX", []goimap.StatusItem{goimap.StatusMessages})
	s.box.mu.Lock()
	st.Messages = uint32(len(s.box.mb.Messages))
	s.box.mu.Unlock()
	s.updates <- &backend.MailboxUpdate{Update: backend.NewUpdate("owner", "INBOX"), MailboxStatus: st}
}

type idleBackend struct {
	box     *idleBox
	updates chan backend.Update

	mu     sync.Mutex
	pass   string // empty means "localdev"
	logins int
}

func (b *idleBackend) Login(_ *goimap.ConnInfo, u, p string) (backend.User, error) {
	b.mu.Lock()
	b.logins++
	want := b.pass
	b.mu.Unlock()
	if want == "" {
		want = "localdev"
	}
	if u == "owner@local" && p == want {
		return &testUser{box: b.box}, nil
	}
	return nil, &goimap.ErrStatusResp{Resp: &goimap.StatusResp{
		Type: goimap.StatusRespNo, Code: "AUTHENTICATIONFAILED", Info: "Invalid credentials",
	}}
}

func (b *idleBackend) loginCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.logins
}

func (b *idleBackend) setPass(p string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pass = p
}
func (b *idleBackend) Updates() <-chan backend.Update { return b.updates }

func newIdleServer(t *testing.T, msgs ...*memory.Message) *idleServer {
	t.Helper()
	box := &idleBox{mb: &memory.Mailbox{Messages: msgs}, validity: 1}
	updates := make(chan backend.Update, 8)
	be := &idleBackend{box: box, updates: updates}
	srv := server.New(be)
	srv.AllowInsecureAuth = true
	srv.ErrorLog = log.New(io.Discard, "", 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })
	return &idleServer{addr: ln.Addr().String(), box: box, updates: updates, be: be}
}

// ---- harness: the real Pull against an in-memory landing table -------------

// landing stands in for the raw_items upsert on (source, source_id): a row is
// rewritten only when its content hash changes.
type landing struct {
	mu      sync.Mutex
	cursor  json.RawMessage
	rows    map[string]string
	changed int
	deltas  int
	signal  chan struct{}
}

func newLanding() *landing {
	return &landing{rows: map[string]string{}, signal: make(chan struct{}, 256)}
}

func (l *landing) delta(src *Source) func(context.Context) error {
	return func(ctx context.Context) error {
		l.mu.Lock()
		cur := l.cursor
		l.mu.Unlock()
		next, err := src.Pull(ctx, cur, func(_ context.Context, item ingest.Item) error {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.rows[item.SourceID] != item.Hash {
				l.rows[item.SourceID] = item.Hash
				l.changed++
			}
			if len(item.Cursor) > 0 {
				l.cursor = item.Cursor
			}
			return nil
		})
		var held *ingest.CheckpointError
		l.mu.Lock()
		if errors.As(err, &held) {
			l.cursor = held.Cursor
		}
		if err == nil {
			l.cursor = next
			l.deltas++
		}
		l.mu.Unlock()
		if err == nil {
			l.signal <- struct{}{}
		}
		return err
	}
}

func (l *landing) uid(t *testing.T) uint32 {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.cursor) == 0 {
		return 0
	}
	return decodeCursor(t, l.cursor).Mailboxes["INBOX"].UID
}

func (l *landing) stats() (rows, changed int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.rows), l.changed
}

func (l *landing) waitDelta(t *testing.T, what string) {
	t.Helper()
	select {
	case <-l.signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("no delta: %s", what)
	}
}

func (l *landing) noDelta(t *testing.T, within time.Duration, what string) {
	t.Helper()
	select {
	case <-l.signal:
		t.Fatalf("unexpected delta: %s", what)
	case <-time.After(within):
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type idleRig struct {
	srv   *idleServer
	land  *landing
	idler *Idler
}

func startIdler(t *testing.T, refresh time.Duration, msgs ...*memory.Message) *idleRig {
	t.Helper()
	srv := newIdleServer(t, msgs...)
	src := &Source{
		Username: "owner@local", Password: "localdev",
		Mailboxes: []string{"INBOX"}, Batch: 200,
		Dial: srv.dial,
	}
	land := newLanding()
	idler := NewIdler(src, land.delta(src))
	idler.Refresh = refresh
	idler.Backoff = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- idler.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v on cancel", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not stop on cancel")
		}
	})
	return &idleRig{srv: srv, land: land, idler: idler}
}

// ---- tests ------------------------------------------------------------------

func TestIdleRefreshIsAtMostEightMinutes(t *testing.T) {
	if DefaultIdleRefresh > 8*time.Minute || MaxIdleRefresh > 8*time.Minute {
		t.Fatalf("refresh bounds default=%s max=%s, want at most 8m", DefaultIdleRefresh, MaxIdleRefresh)
	}
	i := NewIdler(&Source{}, func(context.Context) error { return nil })
	if i.Refresh != 8*time.Minute {
		t.Fatalf("NewIdler refresh = %s", i.Refresh)
	}
	if err := i.Validate(); err != nil {
		t.Fatal(err)
	}
	i.Refresh = 0
	if i.refresh() != 8*time.Minute {
		t.Fatalf("zero refresh = %s, want the 8m default", i.refresh())
	}
	for _, bad := range []time.Duration{8*time.Minute + time.Nanosecond, 9 * time.Minute, 15 * time.Minute, -time.Second} {
		i.Refresh = bad
		if err := i.Validate(); err == nil {
			t.Fatalf("refresh %s accepted", bad)
		}
	}
	i.Refresh = 8 * time.Minute
	if err := i.Validate(); err != nil {
		t.Fatalf("8m rejected: %v", err)
	}
}

func TestIdleEntersIdleAndRefreshRunsDelta(t *testing.T) {
	rig := startIdler(t, 150*time.Millisecond, sparseMessage(50, "idle-50", "first"))
	rig.land.waitDelta(t, "initial delta on connect")
	waitFor(t, "IDLE entered", func() bool { return rig.srv.idleCount() >= 1 })
	if rig.land.uid(t) != 50 {
		t.Fatalf("uid after first delta = %d", rig.land.uid(t))
	}
	// No EXISTS and no wake: only the refresh timer can produce this delta.
	rig.land.waitDelta(t, "refresh timer")
	rig.land.waitDelta(t, "second refresh")
	waitFor(t, "IDLE re-entered after refresh", func() bool { return rig.srv.idleCount() >= 2 })
}

func TestIdleExistsWakesSearchFromCheckpoint(t *testing.T) {
	rig := startIdler(t, DefaultIdleRefresh, sparseMessage(50, "ex-50", "a"), sparseMessage(900, "ex-900", "b"))
	rig.land.waitDelta(t, "initial delta")
	waitFor(t, "IDLE entered", func() bool { return rig.srv.idleCount() >= 1 })
	rig.land.noDelta(t, 100*time.Millisecond, "nothing changed")
	if rig.land.uid(t) != 900 {
		t.Fatalf("checkpoint = %d, want 900", rig.land.uid(t))
	}

	rig.srv.box.add(sparseMessage(2500, "ex-2500", "c"))
	rig.srv.exists()
	rig.land.waitDelta(t, "EXISTS")
	if rig.land.uid(t) != 2500 {
		t.Fatalf("checkpoint after EXISTS = %d, want 2500", rig.land.uid(t))
	}
	// The pulls searched from the checkpoint, not from 1.
	log := rig.srv.box.searchLog()
	if len(log) < 2 || log[0] != "1:*" || log[len(log)-1] != "901:*" {
		t.Fatalf("UID SEARCH sets = %v, want 1:* first and 901:* last", log)
	}
	waitFor(t, "IDLE entered again", func() bool { return rig.srv.idleCount() >= 2 })
	if rows, _ := rig.land.stats(); rows != 3 {
		t.Fatalf("rows = %d, want 3", rows)
	}
}

func TestIdleSyncNowRunsDelta(t *testing.T) {
	rig := startIdler(t, DefaultIdleRefresh, sparseMessage(50, "sn-50", "a"))
	rig.land.waitDelta(t, "initial delta")
	waitFor(t, "IDLE entered", func() bool { return rig.srv.idleCount() >= 1 })
	// No EXISTS is sent: the message is only found because of the wake.
	rig.srv.box.add(sparseMessage(60, "sn-60", "b"))
	rig.idler.SyncNow()
	rig.idler.SyncNow() // merged with the first
	rig.land.waitDelta(t, "sync_now")
	if rig.land.uid(t) != 60 {
		t.Fatalf("checkpoint = %d, want 60", rig.land.uid(t))
	}
	rig.land.noDelta(t, 150*time.Millisecond, "second SyncNow must merge")
}

func TestIdleDisconnectReconnectsAndRunsDelta(t *testing.T) {
	rig := startIdler(t, DefaultIdleRefresh, sparseMessage(50, "dc-50", "a"))
	rig.land.waitDelta(t, "initial delta")
	waitFor(t, "IDLE entered", func() bool { return rig.srv.idleCount() >= 1 })

	// Mail arrives while the link is down, so no EXISTS is ever delivered.
	rig.srv.box.add(sparseMessage(70, "dc-70", "b"))
	rig.srv.dropAll()
	rig.land.waitDelta(t, "delta after reconnect")
	if rig.land.uid(t) != 70 {
		t.Fatalf("checkpoint = %d, want 70 (delta must not wait for EXISTS)", rig.land.uid(t))
	}
	waitFor(t, "IDLE entered on the new connection", func() bool { return rig.srv.idleCount() >= 2 })
}

func TestIdleBackoffFollowsScheduleAndRepeatsLast(t *testing.T) {
	var mu sync.Mutex
	var at []time.Time
	src := &Source{
		Username: "owner@local", Password: "localdev",
		Dial: func(context.Context) (*client.Client, error) {
			mu.Lock()
			at = append(at, time.Now())
			mu.Unlock()
			return nil, errors.New("connection refused")
		},
	}
	i := NewIdler(src, func(context.Context) error { return nil })
	i.Backoff = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	i.Rand = func() float64 { return 0.5 } // no jitter: the gaps are exact
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- i.Run(ctx) }()
	waitFor(t, "six dial attempts", func() bool { mu.Lock(); defer mu.Unlock(); return len(at) >= 6 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []time.Duration{20, 40, 80, 80, 80}
	for k, w := range want {
		gap := at[k+1].Sub(at[k])
		w *= time.Millisecond
		if gap < w || gap > w+60*time.Millisecond {
			t.Fatalf("gap %d = %s, want about %s (20ms, 40ms, then 80ms repeating)", k, gap, w)
		}
	}
}

func TestIdleFailedDeltaBacksOffAndRetries(t *testing.T) {
	srv := newIdleServer(t, sparseMessage(50, "fd-50", "a"))
	src := &Source{Username: "owner@local", Password: "localdev", Mailboxes: []string{"INBOX"}, Dial: srv.dial}
	var mu sync.Mutex
	calls := 0
	i := NewIdler(src, func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return errors.New("raw write failed")
		}
		return nil
	})
	i.Backoff = []time.Duration{10 * time.Millisecond, 40 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- i.Run(ctx) }()
	waitFor(t, "retry after failed delta", func() bool { mu.Lock(); defer mu.Unlock(); return calls >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestIdleUIDValidityChangeNeitherSkipsNorDuplicates(t *testing.T) {
	rig := startIdler(t, DefaultIdleRefresh,
		sparseMessage(50, "uv-a", "a"),
		sparseMessage(900, "uv-b", "b"),
	)
	rig.land.waitDelta(t, "initial delta")
	waitFor(t, "IDLE entered", func() bool { return rig.srv.idleCount() >= 1 })
	rows, changed := rig.land.stats()
	if rows != 2 || changed != 2 || rig.land.uid(t) != 900 {
		t.Fatalf("rows=%d changed=%d uid=%d", rows, changed, rig.land.uid(t))
	}

	// The mailbox is recreated: same two messages, now UIDs 1 and 2, plus a
	// new one at 3. The old cursor (900) is above every new UID, so reusing it
	// would skip all three.
	rig.srv.box.replace(2,
		sparseMessage(1, "uv-a", "a"),
		sparseMessage(2, "uv-b", "b"),
		sparseMessage(3, "uv-c", "c"),
	)
	rig.idler.SyncNow()
	rig.land.waitDelta(t, "delta after UIDVALIDITY change")
	rows, changed = rig.land.stats()
	if rows != 3 {
		t.Fatalf("rows = %d, want 3 (uv-c must land, uv-a and uv-b must not duplicate)", rows)
	}
	if changed != 3 {
		t.Fatalf("changed = %d, want 3 (re-reading uv-a and uv-b is a no-op upsert)", changed)
	}
	rig.land.mu.Lock()
	cur := decodeCursor(t, rig.land.cursor).Mailboxes["INBOX"]
	rig.land.mu.Unlock()
	if cur.UIDValidity != 2 || cur.UID != 3 {
		t.Fatalf("cursor = %+v, want validity 2 uid 3", cur)
	}
}

func TestIdleStopsOnCancelWhileIdling(t *testing.T) {
	rig := startIdler(t, DefaultIdleRefresh, sparseMessage(50, "cx-50", "a"))
	rig.land.waitDelta(t, "initial delta")
	waitFor(t, "IDLE entered", func() bool { return rig.srv.idleCount() >= 1 })
	// startIdler's cleanup cancels and requires Run to return nil promptly.
}

type healthRec struct {
	mu   sync.Mutex
	rows []string
}

func (h *healthRec) RecordStatus(_ context.Context, source, status, msg string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rows = append(h.rows, source+"/"+status)
	return nil
}

func (h *healthRec) RecordFailure(_ context.Context, source, msg string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rows = append(h.rows, source+"/error/"+msg)
	return nil
}

func (h *healthRec) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rows)
}

func TestIdleThreeReconnectsInTenMinutesDegrade(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)}
	h := &healthRec{}
	i := NewIdler(&Source{}, func(context.Context) error { return nil })
	i.Health, i.Now = h, clk.Now
	ctx := context.Background()
	i.noteReconnect(ctx)
	clk.Advance(4 * time.Minute)
	i.noteReconnect(ctx)
	if h.count() != 0 {
		t.Fatal("degraded after two reconnects")
	}
	clk.Advance(5 * time.Minute) // third at t+9m
	i.noteReconnect(ctx)
	if h.count() != 1 || h.rows[0] != "email/degraded" {
		t.Fatalf("rows = %v, want one email/degraded", h.rows)
	}
	// A successful delta during the storm keeps the status degraded.
	i.markDegraded(ctx)
	if h.count() != 2 {
		t.Fatalf("storm not re-asserted after a delta: %v", h.rows)
	}
	// Spread out, they are not a storm.
	clk.Advance(11 * time.Minute)
	i.markDegraded(ctx)
	if h.count() != 2 {
		t.Fatalf("degraded outside the window: %v", h.rows)
	}
}

func TestIdleSlowReconnectsDoNotDegrade(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)}
	h := &healthRec{}
	i := NewIdler(&Source{}, func(context.Context) error { return nil })
	i.Health, i.Now = h, clk.Now
	for n := 0; n < 6; n++ {
		i.noteReconnect(context.Background())
		clk.Advance(6 * time.Minute)
	}
	if h.count() != 0 {
		t.Fatalf("degraded by reconnects 6 minutes apart: %v", h.rows)
	}
}
