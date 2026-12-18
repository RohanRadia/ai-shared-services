package imap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-11 integration tests: a fake IMAP server with several folders, a real
// Postgres, the real puller, runner and processor. Fake data only.

func mailRaw(id, subject string) []byte {
	return []byte("Message-ID: <" + id + "@mail.example.invalid>\r\nFrom: Alice <alice@example.invalid>\r\nTo: owner@example.invalid\r\n" +
		"Subject: " + subject + "\r\nDate: Sat, 28 Nov 2026 10:00:00 +0000\r\n\r\nbody of " + id + "\r\n")
}

func ms11Source(t *testing.T, srv *mailfake.IMAPServer, mode string, boxes ...string) *Source {
	t.Helper()
	host, portS, _ := net.SplitHostPort(srv.Addr())
	port, _ := strconv.Atoi(portS)
	return &Source{Host: host, Port: port, TLS: false, AllowPlaintext: true,
		Username: mailfake.IMAPUser, Password: mailfake.IMAPPass,
		Mailboxes: boxes, Batch: 2, FolderMode: mode}
}

func seedFolders(srv *mailfake.IMAPServer) {
	srv.AddMailbox("Archive", `\Archive`)
	srv.AddMailbox("Projects")
	srv.AddMailbox("Junk", `\Junk`)
	srv.AddMailbox("Trash", `\Trash`)
	srv.AddMailbox("Drafts", `\Drafts`)
	srv.AddMailbox("Spam")
	srv.AddMailbox("Ghost", `\Noselect`)
}

func rawSourceIDs(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(), `SELECT source_id FROM raw_items WHERE source = 'email' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func processAll(t *testing.T, st *store.Store) {
	t.Helper()
	p := &ingest.Processor{Store: st, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{
		"email": normalize.Email{}}}
	if _, err := p.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// AC1 + AC2: discover mode ingests exactly the computed allowlist and records
// the folder of every message; the default (list) mode is today's behaviour.
func TestMS11DiscoverIngestsAllowlistOnlyAndRecordsFolders(t *testing.T) {
	st := testutil.Store(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	seedFolders(srv)
	for _, f := range []string{"INBOX", "Sent Messages", "Archive", "Projects", "Junk", "Trash", "Drafts", "Spam"} {
		srv.Deliver(f, mailRaw("in-"+strings.ReplaceAll(strings.ToLower(f), " ", "-"), "s"), time.Now())
	}
	ctx := context.Background()
	r := &ingest.Runner{Store: st}
	if err := r.Run(ctx, ms11Source(t, srv, "discover")); err != nil {
		t.Fatal(err)
	}
	want := []string{"mid:in-archive@mail.example.invalid", "mid:in-inbox@mail.example.invalid", "mid:in-projects@mail.example.invalid", "mid:in-sent-messages@mail.example.invalid"}
	if got := rawSourceIDs(t, st); !reflect.DeepEqual(got, want) {
		t.Fatalf("landed %v\nwant %v (no Junk, Trash, Drafts, Spam)", got, want)
	}
	processAll(t, st)
	folders := map[string]string{}
	rows, _ := st.Pool.Query(ctx, `SELECT d.source_id, l.folder FROM email_locations l JOIN documents d USING (raw_item_id)`)
	for rows.Next() {
		var sid, f string
		_ = rows.Scan(&sid, &f)
		folders[strings.TrimPrefix(strings.TrimSuffix(sid, "@mail.example.invalid"), "mid:in-")] = f
	}
	rows.Close()
	wantF := map[string]string{"inbox": "INBOX", "sent-messages": "Sent Messages", "archive": "Archive", "projects": "Projects"}
	if !reflect.DeepEqual(folders, wantF) {
		t.Fatalf("folders = %v, want %v", folders, wantF)
	}
	// Read-only on the wire: EXAMINE, never SELECT.
	if srv.CountCommand("SELECT") != 0 || srv.CountCommand("EXAMINE") < 4 {
		t.Fatalf("commands %v", srv.Commands())
	}
}

func TestMS11ListModeIsTodaysBehaviour(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	srv.Deliver("INBOX", mailRaw("a", "s"), time.Now())
	srv.Deliver("Archive", mailRaw("b", "s"), time.Now())
	srv.Deliver("Junk", mailRaw("c", "s"), time.Now())
	r := &ingest.Runner{Store: st}
	if err := r.Run(context.Background(), ms11Source(t, srv, "", "INBOX")); err != nil {
		t.Fatal(err)
	}
	if got := rawSourceIDs(t, st); !reflect.DeepEqual(got, []string{"mid:a@mail.example.invalid"}) {
		t.Fatalf("list mode landed %v, want INBOX only", got)
	}
	if srv.CountCommand("LIST") != 0 {
		t.Fatalf("list mode with INBOX must not even LIST: %v", srv.Commands())
	}
	// Naming Junk explicitly still works in list mode: that is today's rule.
	if err := r.Run(context.Background(), ms11Source(t, srv, "list", "INBOX", "Junk")); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountRaw(context.Background(), "email"); n != 2 {
		t.Fatalf("raw = %d", n)
	}
}

// AC2 dedupe: one message in INBOX and Archive is one raw row, one document,
// two location rows.
func TestMS11SameMessageInTwoFoldersIsOneDocument(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	m := mailRaw("dup", "same")
	srv.Deliver("INBOX", m, time.Now())
	srv.Deliver("Archive", m, time.Now())
	ctx := context.Background()
	r := &ingest.Runner{Store: st}
	if err := r.Run(ctx, ms11Source(t, srv, "discover")); err != nil {
		t.Fatal(err)
	}
	processAll(t, st)
	var docs, locs int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM documents`).Scan(&docs)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations`).Scan(&locs)
	if docs != 1 || locs != 2 {
		t.Fatalf("documents %d locations %d, want 1 and 2", docs, locs)
	}
	var id uuid.UUID
	_ = st.Pool.QueryRow(ctx, `SELECT id FROM documents`).Scan(&id)
	got, err := st.EmailLocations(ctx, id)
	if err != nil || len(got) != 2 {
		t.Fatalf("EmailLocations = %v %v", got, err)
	}
}

// AC3: a UIDVALIDITY change in one folder rescans only that folder; no
// duplicate documents; the old generation's location is marked superseded.
func TestMS11UIDValidityChangeRescansOnlyThatFolder(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	srv.Deliver("INBOX", mailRaw("i1", "s"), time.Now())
	srv.Deliver("Archive", mailRaw("a1", "s"), time.Now())
	srv.Deliver("Archive", mailRaw("a2", "s"), time.Now())
	ctx := context.Background()
	r := &ingest.Runner{Store: st}
	src := ms11Source(t, srv, "discover")
	if err := r.Run(ctx, src); err != nil {
		t.Fatal(err)
	}
	cp1, _ := st.GetCheckpoint(ctx, "email")
	srv.ResetMailbox("Archive", 99)
	srv.ResetCommands()
	if err := r.Run(ctx, src); err != nil {
		t.Fatal(err)
	}
	// Archive has two messages and a batch of 2: one FETCH, none for INBOX.
	if n := srv.CountCommand("UID FETCH"); n != 1 {
		t.Fatalf("UID FETCH commands = %d, want 1 (Archive only): %v", n, srv.Commands())
	}
	cp2, _ := st.GetCheckpoint(ctx, "email")
	if string(cp1) == string(cp2) {
		t.Fatal("the checkpoint did not record the new UIDVALIDITY")
	}
	processAll(t, st)
	var raws, docs, total, current int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM raw_items`).Scan(&raws)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM documents`).Scan(&docs)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE superseded_at IS NULL) FROM email_locations`).Scan(&total, &current)
	if raws != 3 || docs != 3 {
		t.Fatalf("raw %d documents %d, want 3 and 3 (no duplicates)", raws, docs)
	}
	var oldArchive, newArchive int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations WHERE folder = 'Archive' AND uidvalidity = 1 AND superseded_at IS NOT NULL`).Scan(&oldArchive)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations WHERE folder = 'Archive' AND uidvalidity = 99 AND superseded_at IS NULL`).Scan(&newArchive)
	if oldArchive != 2 || newArchive != 2 || current != 3 {
		t.Fatalf("old(superseded)=%d new=%d current=%d total=%d", oldArchive, newArchive, current, total)
	}
}

// crashAfter wraps a puller and fails its emit after n items, as a crash would.
type crashAfter struct {
	*Source
	n, seen int
}

func (c *crashAfter) Pull(ctx context.Context, cur json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	return c.Source.Pull(ctx, cur, func(ctx context.Context, it ingest.Item) error {
		if c.seen >= c.n {
			return errors.New("simulated crash")
		}
		c.seen++
		return emit(ctx, it)
	})
}

// AC4: the per-pull, per-folder cap bounds a pull, and an interrupted backfill
// resumes with no duplicate and no gap.
func TestMS11BoundedResumableBackfill(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	const n = 9
	var want []string
	for i := 1; i <= n; i++ {
		srv.Deliver("Archive", mailRaw(fmt.Sprintf("b%02d", i), "s"), time.Now())
		want = append(want, fmt.Sprintf("mid:b%02d@mail.example.invalid", i))
	}
	ctx := context.Background()
	r := &ingest.Runner{Store: st}
	src := ms11Source(t, srv, "discover")
	src.FolderCap = 4
	// First pull: crashes after 2 landed items.
	if err := r.Run(ctx, &crashAfter{Source: src, n: 2}); err == nil {
		t.Fatal("expected the simulated crash")
	}
	if c, _ := st.CountRaw(ctx, "email"); c != 2 {
		t.Fatalf("after the crash %d raw rows, want 2", c)
	}
	// Each following pull reads at most FolderCap more; the cursor resumes.
	counts := []int{}
	for i := 0; i < 6; i++ {
		before, _ := st.CountRaw(ctx, "email")
		if err := r.Run(ctx, src); err != nil {
			t.Fatal(err)
		}
		after, _ := st.CountRaw(ctx, "email")
		counts = append(counts, after-before)
		if after-before > 4 {
			t.Fatalf("a pull read %d messages from one folder, cap is 4", after-before)
		}
		if after == n {
			break
		}
	}
	got := rawSourceIDs(t, st)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("raw rows %v (per pull %v)\nwant %v", got, counts, want)
	}
	var locs, distinct int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT uid) FROM email_locations WHERE folder = 'Archive'`).Scan(&locs, &distinct)
	if locs != n || distinct != n {
		t.Fatalf("locations %d distinct uids %d, want %d", locs, distinct, n)
	}
}

// AC6: against the fake server, a full discover backfill plus an incremental
// pull leaves every message's flags untouched, sends no write command, and
// opens folders only with EXAMINE.
func TestMS11FlagsUnchangedAndOnlyReadCommands(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	flagSets := [][]string{nil, {`\Seen`}, {`\Flagged`}, {`\Answered`}, {`\Seen`, `$Label1`}, {"$Custom", `\Flagged`, `\Answered`}}
	type key struct {
		box string
		uid uint32
	}
	before := map[key][]string{}
	for _, box := range []string{"INBOX", "Sent Messages", "Archive", "Projects"} {
		for i, fl := range flagSets {
			uid := srv.DeliverFlags(box, mailRaw(strings.ReplaceAll(strings.ToLower(box), " ", "")+fmt.Sprint(i), "s"), time.Now(), fl...)
			f, _ := srv.Flags(box, uid)
			before[key{box, uid}] = f
		}
	}
	ctx := context.Background()
	r := &ingest.Runner{Store: st}
	src := ms11Source(t, srv, "discover")
	if err := r.Run(ctx, src); err != nil {
		t.Fatal(err)
	}
	// Incremental: new mail arrives, a second pull.
	uid := srv.DeliverFlags("Archive", mailRaw("later", "s"), time.Now(), `\Flagged`)
	f, _ := srv.Flags("Archive", uid)
	before[key{"Archive", uid}] = f
	if err := r.Run(ctx, src); err != nil {
		t.Fatal(err)
	}
	for k, want := range before {
		got, ok := srv.Flags(k.box, k.uid)
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("flags of %v changed: %v -> %v", k, want, got)
		}
	}
	allowed := map[string]bool{"CAPABILITY": true, "LOGIN": true, "LIST": true, "EXAMINE": true, "UID SEARCH": true,
		"UID FETCH": true, "LOGOUT": true, "NOOP": true, "STATUS": true, "IDLE": true, "AUTHENTICATE": true}
	for _, c := range srv.Commands() {
		if !allowed[c] {
			t.Errorf("the reader sent %q", c)
		}
	}
	for _, c := range []string{"STORE", "UID STORE", "EXPUNGE", "UID EXPUNGE", "COPY", "UID COPY", "MOVE", "UID MOVE", "APPEND", "SELECT", "CREATE", "DELETE", "RENAME", "CLOSE", "SUBSCRIBE"} {
		if srv.CountCommand(c) != 0 {
			t.Errorf("server recorded %d %s", srv.CountCommand(c), c)
		}
	}
	if srv.Appends() != 0 {
		t.Error("an APPEND reached the server")
	}
	if srv.CountCommand("EXAMINE") == 0 || srv.CountCommand("UID FETCH") == 0 {
		t.Fatalf("the test did not exercise the reader: %v", srv.Commands())
	}
}

// The recorder itself must see a write: prove the AC6 assertion is not vacuous.
func TestMS11RecorderSeesWrites(t *testing.T) {
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	uid := srv.Deliver("INBOX", mailRaw("w", "s"), time.Now())
	src := ms11Source(t, srv, "")
	c, err := src.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select("INBOX", false); err != nil {
		t.Fatal(err)
	}
	_ = c.Logout()
	if srv.CountCommand("SELECT") != 1 {
		t.Fatalf("recorder missed SELECT: %v", srv.Commands())
	}
	_ = uid
}
