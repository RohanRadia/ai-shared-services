package notes

import (
	"context"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/worker"
)

type fixtureFile struct {
	Path, Body string
	SHA        string
}

type githubFixture struct {
	Private    bool
	Visibility string
	Status     int // if non-zero, Repo/everything returns this
	Head       string
	HeadTime   time.Time
	ETag       string
	Files      map[string]fixtureFile
	Compare    string
	Commits304 bool
	// Force304 304s any commits request that carries If-None-Match, even if
	// the tag does not match the current ETag. Used to exercise the 304
	// short-circuit after a mid-tree crash (Architect B1).
	Force304  bool
	Truncated bool
	BlobFails map[string]error
}

func (f *githubFixture) set(path, body string) {
	if f.Files == nil {
		f.Files = map[string]fixtureFile{}
	}
	sha := fmt.Sprintf("%x", sha1.Sum([]byte(body)))
	f.Files[path] = fixtureFile{Path: path, Body: body, SHA: sha}
}

func (f *githubFixture) del(path string) { delete(f.Files, path) }

func (f *githubFixture) server(t *testing.T) (*httptest.Server, *Client) {
	t.Helper()
	if f.Head == "" {
		f.Head = "headsha"
	}
	if f.ETag == "" {
		f.ETag = `"etag-1"`
	}
	if f.Visibility == "" {
		if f.Private {
			f.Visibility = "private"
		} else {
			f.Visibility = "public"
		}
	}
	if f.HeadTime.IsZero() {
		f.HeadTime = time.Now().UTC().Add(-time.Minute)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if f.Status == http.StatusUnauthorized {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.Status == http.StatusNotFound && !strings.Contains(r.URL.Path, "/compare/") {
			http.NotFound(w, r)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/repos/example-org/ai-context") || strings.Count(r.URL.Path, "/") == 3 && strings.Contains(r.URL.Path, "/repos/"):
			if f.Status != 0 && f.Status != 200 {
				w.WriteHeader(f.Status)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"private": f.Private, "visibility": f.Visibility})
		case strings.Contains(r.URL.Path, "/commits/"):
			if (f.Force304 || f.Commits304) && r.Header.Get("If-None-Match") != "" {
				if f.Force304 || r.Header.Get("If-None-Match") == f.ETag {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			w.Header().Set("ETag", f.ETag)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha": f.Head,
				"commit": map[string]any{
					"committer": map[string]any{"date": f.HeadTime.Format(time.RFC3339)},
				},
			})
		case strings.Contains(r.URL.Path, "/git/trees/"):
			var tree []map[string]any
			for _, file := range f.Files {
				tree = append(tree, map[string]any{"path": file.Path, "sha": file.SHA, "type": "blob", "mode": "100644", "size": len(file.Body)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"truncated": f.Truncated, "tree": tree})
		case strings.Contains(r.URL.Path, "/compare/"):
			status := f.Compare
			if status == "" {
				status = "ahead"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": status})
		case strings.Contains(r.URL.Path, "/git/blobs/"):
			sha := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			for _, file := range f.Files {
				if file.SHA == sha {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"encoding": "base64", "size": len(file.Body),
						"content": base64.StdEncoding.EncodeToString([]byte(file.Body)),
					})
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	ts := httptest.NewTLSServer(mux)
	t.Cleanup(ts.Close)
	host, _, err := net.SplitHostPort(strings.TrimPrefix(ts.URL, "https://"))
	if err != nil {
		host = "127.0.0.1"
	}
	c := &Client{
		Token: "fixture-token",
		Base:  ts.URL,
		HTTP:  &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}, //nolint:gosec
		Hosts: regexp.MustCompile(`^` + regexp.QuoteMeta(host) + `$`),
	}
	return ts, c
}

func md(title, body string) string {
	return "---\ntitle: " + title + "\naudience: [all]\n---\n\n" + body + "\n"
}

func newIndexer(t *testing.T, st *store.Store, c *Client, emb embed.Embedder) *Indexer {
	t.Helper()
	return &Indexer{
		Store:          st,
		Client:         c,
		Embed:          emb,
		EmbedModel:     store.HashEmbedModel,
		ChunkerVersion: store.ChunkerVersion,
		Owner:          "example-org",
		Repo:           "ai-context",
		Ref:            "main",
		Metrics:        &Metrics{},
		RSS:            func() int64 { return 1 << 20 },
		Now:            time.Now,
	}
}

func notesRole(t *testing.T) (*store.Store, *store.Store) {
	t.Helper()
	admin := testutil.Store(t)
	notes := testutil.OpenRole(t, "context_notes", store.NotesPoolMaxConns)
	return admin, notes
}

func TestFFVL03_SecondRunIsIdempotent(t *testing.T) {
	admin, st := notesRole(t)
	_ = admin
	fix := &githubFixture{Private: true}
	for i := 0; i < 50; i++ {
		fix.set(fmt.Sprintf("notes/n%02d.md", i), md(fmt.Sprintf("N%d", i), "hello world paragraph"))
	}
	_, c := fix.server(t)
	counter := &CountingEmbedder{Inner: embed.Hash{}}
	idx := newIndexer(t, st, c, counter)
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if idx.Writes == 0 || counter.Calls == 0 {
		t.Fatalf("first run wrote %d embedded %d", idx.Writes, counter.Calls)
	}
	w1, e1 := idx.Writes, counter.Calls
	idx.Writes, counter.Calls = 0, 0
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if idx.Writes != 0 || counter.Calls != 0 {
		t.Fatalf("second run writes=%d embeds=%d (first was %d/%d)", idx.Writes, counter.Calls, w1, e1)
	}
}

func TestFFVL03_RenameDoesNotReembed(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	body := md("Same", "unchanged body")
	fix.set("old.md", body)
	_, c := fix.server(t)
	counter := &CountingEmbedder{Inner: embed.Hash{}}
	idx := newIndexer(t, st, c, counter)
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	counter.Calls = 0
	idx.Writes = 0
	fix.del("old.md")
	fix.set("new.md", body)
	fix.Head = "headsha2"
	fix.ETag = `"etag-2"`
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if counter.Calls != 0 {
		t.Fatalf("rename re-embedded %d times", counter.Calls)
	}
	var presentOld, presentNew bool
	_ = st.Pool.QueryRow(ctx, `SELECT present FROM note_files WHERE path='old.md'`).Scan(&presentOld)
	_ = st.Pool.QueryRow(ctx, `SELECT present FROM note_files WHERE path='new.md'`).Scan(&presentNew)
	if presentOld || !presentNew {
		t.Fatalf("rename index: old present=%v new present=%v", presentOld, presentNew)
	}
}

func TestFFVL17_DeleteAndExcludePurgeSameCycle(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("keep.md", md("Keep", "stay"))
	fix.set("gone.md", md("Gone", "delete me"))
	fix.set("off.md", "---\ntitle: Off\nembed: false\n---\n\nhidden\n")
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	// embed:false is excluded in the same first cycle.
	var offPresent bool
	_ = st.Pool.QueryRow(ctx, `SELECT COALESCE(bool_and(present), false) FROM note_files WHERE path='off.md'`).Scan(&offPresent)
	if offPresent {
		t.Fatal("embed:false file was stored as present")
	}
	fix.del("gone.md")
	fix.set("off.md", "---\ntitle: Off\nembed: false\n---\n\nhidden\n")
	fix.Head = "head2"
	fix.ETag = `"e2"`
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha WHERE f.path='gone.md'`).Scan(&n)
	if n != 0 {
		t.Fatalf("deleted path still has %d chunks", n)
	}
	fix.set("special.md", "---\ntitle: X\nsensitivity: special-category\n---\n\nsecret\n")
	fix.Head = "head3"
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE path='special.md' AND present`).Scan(&n)
	if n != 0 {
		t.Fatal("special-category was stored present")
	}
}

func TestFFVL04_RestoreFromEmptyEquals(t *testing.T) {
	admin, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "alpha"))
	fix.set("b.md", md("B", "beta"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	first, err := st.NoteChunkSet(ctx)
	if err != nil || len(first) == 0 {
		t.Fatalf("first set: %d %v", len(first), err)
	}
	if _, err := admin.Pool.Exec(ctx, `TRUNCATE note_files, note_chunks, notes_checkpoint, notes_pending, notes_audit`); err != nil {
		t.Fatal(err)
	}
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := st.NoteChunkSet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != len(second) {
		t.Fatalf("set size %d vs %d", len(first), len(second))
	}
	for k := range first {
		if _, ok := second[k]; !ok {
			t.Fatalf("missing %q after restore", k)
		}
	}
}

func TestFFVL14_PartialFailureLeavesCheckpoint(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("ok.md", md("OK", "fine"))
	fix.set("bad.md", md("Bad", "will crash"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	idx.CrashAt = CrashFetch
	idx.CrashPath = "bad.md"
	ctx := context.Background()
	if err := idx.Cycle(ctx); err == nil {
		// cycle continues after recording pending; crash returns from indexFile
		// but Cycle itself continues. Checkpoint must not move.
	}
	cp, err := st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if err != nil {
		t.Fatal(err)
	}
	if cp.LastIndexedSHA != nil && *cp.LastIndexedSHA != "" {
		t.Fatalf("checkpoint moved to %s", *cp.LastIndexedSHA)
	}
	pending, err := st.ListNotesPending(ctx)
	if err != nil || len(pending) == 0 {
		t.Fatalf("pending: %v %v", pending, err)
	}
	found := false
	for _, p := range pending {
		if p.Path == "bad.md" {
			found = true
		}
	}
	if !found {
		t.Fatalf("bad.md not in pending: %+v", pending)
	}
}

func TestFFVL13_CrashAtEachStepConverges(t *testing.T) {
	steps := []string{CrashFetch, CrashParse, CrashEmbed, CrashFileTxn, CrashCheckpoint}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			_, st := notesRole(t)
			fix := &githubFixture{Private: true}
			fix.set("a.md", md("A", "body a"))
			_, c := fix.server(t)
			idx := newIndexer(t, st, c, embed.Hash{})
			idx.CrashAt = step
			idx.CrashPath = "a.md"
			if step == CrashCheckpoint {
				idx.CrashPath = ""
			}
			ctx := context.Background()
			_ = idx.Cycle(ctx)
			idx.CrashAt, idx.CrashPath = "", ""
			if err := idx.Cycle(ctx); err != nil {
				t.Fatalf("rerun: %v", err)
			}
			cp, _ := st.GetNotesCheckpoint(ctx, "example-org/ai-context")
			if cp.LastIndexedSHA == nil || *cp.LastIndexedSHA != fix.Head {
				t.Fatalf("checkpoint not at head after rerun: %+v", cp.LastIndexedSHA)
			}
			n, _ := st.PendingNotesCount(ctx)
			if n != 0 {
				t.Fatalf("pending left: %d", n)
			}
			var present int
			_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE path='a.md' AND present`).Scan(&present)
			if present != 1 {
				t.Fatal("file missing after converge")
			}
		})
	}
}

func TestPublicAnd404Halt(t *testing.T) {
	_, st := notesRole(t)
	ctx := context.Background()
	pub := &githubFixture{Private: false, Visibility: "public"}
	pub.set("a.md", md("A", "x"))
	_, c := pub.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	if err := idx.Cycle(ctx); err != ErrNotPrivate {
		t.Fatalf("public: %v", err)
	}
	if idx.LastHalt != "repo_not_private" {
		t.Fatalf("halt: %s", idx.LastHalt)
	}
	var files int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files`).Scan(&files)
	if files != 0 {
		t.Fatal("public repo was indexed")
	}

	missing := &githubFixture{Private: true, Status: http.StatusNotFound}
	_, c2 := missing.server(t)
	idx2 := newIndexer(t, st, c2, embed.Hash{})
	if err := idx2.Cycle(ctx); err != ErrRepoNotFound {
		t.Fatalf("404: %v", err)
	}
	if idx2.LastHalt != "repo_not_private" {
		t.Fatalf("404 halt: %s", idx2.LastHalt)
	}
}

func TestDivergedLogsAnd401RecordOnly(t *testing.T) {
	logs := testutil.CaptureLogs(t)

	_, st := notesRole(t)
	fix := &githubFixture{Private: true, Compare: "diverged"}
	fix.set("a.md", md("A", "x"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	// Seed a checkpoint then compare.
	fix.Head = "head2"
	fix.ETag = `"e2"`
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "notes_history_rewritten") {
		t.Fatalf("diverged log missing: %s", logs.String())
	}

	fix.Status = http.StatusUnauthorized
	if err := idx.Cycle(ctx); err != ErrUnauthorized {
		t.Fatalf("401: %v", err)
	}
	if idx.LastHalt != "unauthorized" {
		t.Fatalf("401 should be record-only halt=%s", idx.LastHalt)
	}
}

func TestUnlabelledSensitivityIsNull(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("u.md", "---\ntitle: U\n---\n\nbody\n")
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	if err := idx.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	n, err := st.UnlabelledNotesCount(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("unlabelled=%d err=%v", n, err)
	}
	var sens *string
	_ = st.Pool.QueryRow(context.Background(), `SELECT sensitivity FROM note_files WHERE path='u.md'`).Scan(&sens)
	if sens != nil {
		t.Fatalf("stored %v, want NULL", *sens)
	}
}

func TestETag304SkipsWorkWhenClean(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "x"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	fix.Commits304 = true
	idx.Writes = 0
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if idx.Writes != 0 {
		t.Fatalf("304 path wrote %d", idx.Writes)
	}
}

func TestFFVL06_LogsOmitTextTokenAndThirdPartyPath(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	secret := "UNIQUE_NOTE_BODY_TOKEN_xyzzy"
	fix.set("10-personal/ok.md", md("OK", "visible"))
	fix.set("80-network/third.md", "---\ntitle: T\nsensitivity: third-party\n---\n\n"+secret+"\n")
	_, c := fix.server(t)
	c.Token = "super-secret-pat-value"
	idx := newIndexer(t, st, c, embed.Hash{})
	if err := idx.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if LogHasForbidden(got, "super-secret-pat-value", "80-network/third.md", secret) {
		t.Fatalf("forbidden content in logs: %s", got)
	}
}

func TestFFVL18_CapHitLosesNoText(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	for i := 0; i < 6; i++ {
		fix.set(fmt.Sprintf("c%d.md", i), md(fmt.Sprintf("C%d", i), "enough text to embed"))
	}
	_, c := fix.server(t)
	lim := store.DefaultLedgerLimits()
	lim.RunEmbedGBP = 0.0001 // tiny: a few reservations trip L2
	lg := &store.Ledger{Store: st, Limits: lim}
	costing := &CostingEmbedder{Mode: "success", Inner: embed.Hash{}}
	wrapped := &LedgerEmbedder{Inner: costing, Ledger: lg, Caller: "notes-sync", Model: "test", RunID: "run-cap", ReserveUSD: 0.001}
	idx := newIndexer(t, st, c, wrapped)
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var files, withVec, without int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE present`).Scan(&files)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NOT NULL`).Scan(&withVec)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NULL`).Scan(&without)
	if files != 6 {
		t.Fatalf("files=%d, cap lost text", files)
	}
	if without == 0 {
		t.Fatal("expected some NULL embeddings after cap hit")
	}
	// Reset: raise the cap and backfill.
	lg.Limits = store.DefaultLedgerLimits()
	wrapped.RunID = "run-cap-2"
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NULL`).Scan(&without)
	if without != 0 {
		t.Fatalf("after reset still %d null embeddings", without)
	}
	clean, err := st.NoteChunkSet(ctx)
	if err != nil || len(clean) == 0 {
		t.Fatalf("clean set: %v", err)
	}
}

func TestRSSPauseSkipsCycle(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "x"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	idx.RSS = func() int64 { return PauseRSS + 1 }
	if err := idx.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM note_files`).Scan(&n)
	if n != 0 {
		t.Fatal("paused indexer still wrote")
	}
}

func TestNotesEnabledDefaultFalse(t *testing.T) {
	if NotesEnabled(func(string) string { return "" }) {
		t.Fatal("default must be false")
	}
	if !NotesEnabled(func(k string) string {
		if k == "NOTES_ENABLED" {
			return "true"
		}
		return ""
	}) {
		t.Fatal("true not honoured")
	}
}

func TestFFVLMemoryBudget5000(t *testing.T) {
	if testing.Short() {
		t.Skip("5000-file RSS test")
	}
	_, st := notesRole(t)
	fix := &githubFixture{Private: true, Head: "bighead"}
	for i := 0; i < 5000; i++ {
		fix.set(fmt.Sprintf("n/%04d.md", i), md("N", "short body"))
	}
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := idx.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	rss := worker.RSSBytes()
	if rss == 0 {
		var heap runtime.MemStats
		runtime.ReadMemStats(&heap)
		if heap.HeapAlloc > 400<<20 {
			t.Fatalf("heap %d MiB", heap.HeapAlloc>>20)
		}
	} else if rss >= 400<<20 {
		t.Fatalf("RSS %d MiB want < 400", rss>>20)
	}
	var n int
	_ = st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM note_files WHERE present`).Scan(&n)
	if n != 5000 {
		t.Fatalf("indexed %d files", n)
	}
}

func TestSpecialCategoryVariantsExcluded(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", "---\ntitle: A\nsensitivity: Special-Category\n---\n\nsecret\n")
	fix.set("b.md", "---\ntitle: B\nsensitivity: special_category\n---\n\nsecret\n")
	fix.set("c.md", "---\ntitle: C\nsensitivity: topsecret\n---\n\nvisible\n")
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE path IN ('a.md','b.md') AND present`).Scan(&n)
	if n != 0 {
		t.Fatalf("special-category variants stored present: %d", n)
	}
	var sens *string
	var present bool
	if err := st.Pool.QueryRow(ctx, `SELECT sensitivity, present FROM note_files WHERE path='c.md'`).Scan(&sens, &present); err != nil {
		t.Fatal(err)
	}
	if !present || sens != nil {
		t.Fatalf("unknown sensitivity: present=%v sens=%v (want present, NULL)", present, sens)
	}
}

func TestPermanentParseFailurePurgesAndAdvancesCheckpoint(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("ok.md", md("OK", "fine"))
	fix.set("bad.md", md("Bad", "will break"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var chunks int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha WHERE f.path='bad.md'`).Scan(&chunks)
	if chunks == 0 {
		t.Fatal("expected chunks before broken edit")
	}
	// Edit to broken YAML (unclosed front matter): must purge stale chunks,
	// leave no pending row, and still advance the checkpoint.
	fix.set("bad.md", "---\ntitle: Broken\nsensitivity: personal\n\nnot closed\n")
	fix.Head = "head2"
	fix.ETag = `"e2"`
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha WHERE f.path='bad.md'`).Scan(&chunks)
	if chunks != 0 {
		t.Fatalf("stale chunks remain after broken YAML: %d", chunks)
	}
	pending, err := st.PendingNotesCount(ctx)
	if err != nil || pending != 0 {
		t.Fatalf("permanent failure held pending: %d %v", pending, err)
	}
	cp, _ := st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if cp.LastIndexedSHA == nil || *cp.LastIndexedSHA != "head2" {
		t.Fatalf("checkpoint did not advance: %+v", cp.LastIndexedSHA)
	}
}

func TestTransientFetchFailureStaysPending(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("ok.md", md("OK", "fine"))
	fix.set("flaky.md", md("Flaky", "will fail fetch"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	idx.CrashAt = CrashFetch
	idx.CrashPath = "flaky.md"
	ctx := context.Background()
	_ = idx.Cycle(ctx)
	pending, err := st.ListNotesPending(ctx)
	if err != nil || len(pending) == 0 {
		t.Fatalf("pending: %v %v", pending, err)
	}
	found := false
	for _, p := range pending {
		if p.Path == "flaky.md" {
			found = true
		}
	}
	if !found {
		t.Fatalf("flaky.md not pending: %+v", pending)
	}
	cp, _ := st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if cp.LastIndexedSHA != nil && *cp.LastIndexedSHA != "" {
		t.Fatalf("checkpoint advanced on transient failure: %s", *cp.LastIndexedSHA)
	}
}

func TestTruncatedTreeHaltsBeforePurgeOrCheckpoint(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("keep.md", md("Keep", "stay"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	// A later cycle with a truncated listing must not drop keep.md or move the SHA.
	fix.del("keep.md")
	fix.set("new.md", md("New", "should not be indexed"))
	fix.Head = "head2"
	fix.ETag = `"e2"`
	fix.Truncated = true
	if err := idx.Cycle(ctx); !errors.Is(err, ErrTruncatedTree) && err != ErrTruncatedTree {
		t.Fatalf("want ErrTruncatedTree, got %v", err)
	}
	var present bool
	if err := st.Pool.QueryRow(ctx, `SELECT present FROM note_files WHERE path='keep.md'`).Scan(&present); err != nil || !present {
		t.Fatalf("truncated listing purged keep.md: present=%v err=%v", present, err)
	}
	var n int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE path='new.md'`).Scan(&n)
	if n != 0 {
		t.Fatal("truncated listing still indexed new.md")
	}
	cp, _ := st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if cp.LastIndexedSHA == nil || *cp.LastIndexedSHA != "headsha" {
		t.Fatalf("checkpoint moved on truncated tree: %+v", cp.LastIndexedSHA)
	}
}

func TestTransitionsExcludeAndPurge(t *testing.T) {
	cases := []struct {
		name string
		edit func(*githubFixture)
		path string
	}{
		{"embed-false", func(f *githubFixture) {
			f.set("note.md", "---\ntitle: Off\nembed: false\n---\n\nhidden\n")
		}, "note.md"},
		{"special-category", func(f *githubFixture) {
			f.set("note.md", "---\ntitle: X\nsensitivity: Special-Category\n---\n\nsecret\n")
		}, "note.md"},
		{"trash", func(f *githubFixture) {
			body := md("Note", "move me")
			f.del("note.md")
			f.set(".trash/note.md", body)
		}, "note.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, st := notesRole(t)
			fix := &githubFixture{Private: true}
			fix.set("note.md", md("Note", "visible"))
			_, c := fix.server(t)
			idx := newIndexer(t, st, c, embed.Hash{})
			ctx := context.Background()
			if err := idx.Cycle(ctx); err != nil {
				t.Fatal(err)
			}
			tc.edit(fix)
			fix.Head = "head2"
			fix.ETag = `"e2"`
			if err := idx.Cycle(ctx); err != nil {
				t.Fatal(err)
			}
			var present bool
			_ = st.Pool.QueryRow(ctx, `SELECT COALESCE(bool_and(present), false) FROM note_files WHERE path=$1`, tc.path).Scan(&present)
			if present {
				t.Fatalf("%s still present", tc.path)
			}
			var chunks int
			_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha WHERE f.path=$1`, tc.path).Scan(&chunks)
			if chunks != 0 {
				t.Fatalf("%s still has %d chunks", tc.path, chunks)
			}
		})
	}
}

func TestCrashThen304IndexesRemaining(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "first"))
	fix.set("b.md", md("B", "first"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	cp, _ := st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	oldETag, oldSHA := "", ""
	if cp.ETag != nil {
		oldETag = *cp.ETag
	}
	if cp.LastIndexedSHA != nil {
		oldSHA = *cp.LastIndexedSHA
	}

	fix.set("a.md", md("A", "second-a"))
	fix.set("b.md", md("B", "second-b"))
	fix.Head = "head2"
	fix.ETag = `"etag-2"`
	idx.CrashAt = CrashFetch
	idx.CrashPath = "b.md"
	_ = idx.Cycle(ctx)

	cp, _ = st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if cp.LastIndexedSHA == nil || *cp.LastIndexedSHA != oldSHA {
		t.Fatalf("checkpoint SHA moved mid-tree: %+v", cp.LastIndexedSHA)
	}
	gotETag := ""
	if cp.ETag != nil {
		gotETag = *cp.ETag
	}
	if gotETag != oldETag {
		t.Fatalf("ETag saved before checkpoint: got %q want %q", gotETag, oldETag)
	}

	idx.CrashAt, idx.CrashPath = "", ""
	fix.Force304 = true
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var bodyB string
	// title/front matter aren't the body; check chunk content
	if err := st.Pool.QueryRow(ctx, `
		SELECT c.content FROM note_chunks c
		JOIN note_files f ON f.blob_sha=c.blob_sha
		WHERE f.path='b.md' AND f.present
		ORDER BY c.ordinal LIMIT 1`).Scan(&bodyB); err != nil {
		t.Fatalf("b.md missing after 304 cycle: %v", err)
	}
	if !strings.Contains(bodyB, "second-b") {
		t.Fatalf("unfinished file not indexed after 304: %q", bodyB)
	}
	cp, _ = st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if cp.LastIndexedSHA == nil || *cp.LastIndexedSHA != "head2" {
		t.Fatalf("checkpoint not at head2: %+v", cp.LastIndexedSHA)
	}
}

func TestEmptyPendingSHAMismatch304DoesNotShortCircuit(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "first"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var pending int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM notes_pending`).Scan(&pending)
	if pending != 0 {
		t.Fatalf("pending after clean cycle: %d", pending)
	}
	cp, _ := st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if cp.LastIndexedSHA == nil || *cp.LastIndexedSHA == "" {
		t.Fatal("expected last_indexed_sha after first cycle")
	}
	oldSHA := *cp.LastIndexedSHA

	fix.set("a.md", md("A", "second-clean"))
	fix.Head = "head2"
	fix.ETag = `"etag-2"`
	fix.Force304 = true
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var body string
	if err := st.Pool.QueryRow(ctx, `
		SELECT c.content FROM note_chunks c
		JOIN note_files f ON f.blob_sha=c.blob_sha
		WHERE f.path='a.md' AND f.present
		ORDER BY c.ordinal LIMIT 1`).Scan(&body); err != nil {
		t.Fatalf("a.md missing after SHA-mismatch 304: %v", err)
	}
	if !strings.Contains(body, "second-clean") {
		t.Fatalf("304 short-circuited despite empty pending and SHA mismatch: %q", body)
	}
	cp, _ = st.GetNotesCheckpoint(ctx, "example-org/ai-context")
	if cp.LastIndexedSHA == nil || *cp.LastIndexedSHA != "head2" {
		t.Fatalf("checkpoint not at head2 (old %s): %+v", oldSHA, cp.LastIndexedSHA)
	}
}

func TestETag304RunsAudit(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "x"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	// First cycle just after 03:30 so it also writes an audit, then a 304
	// the next day at 03:31 must write another.
	idx.Now = func() time.Time { return time.Date(2026, 11, 24, 3, 31, 0, 0, loc) }
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var n1 int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM notes_audit`).Scan(&n1)
	if n1 == 0 {
		t.Fatal("expected an audit on the first 03:31 cycle")
	}
	fix.Commits304 = true
	idx.Now = func() time.Time { return time.Date(2026, 11, 25, 3, 31, 0, 0, loc) }
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var n2 int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM notes_audit`).Scan(&n2)
	if n2 <= n1 {
		t.Fatalf("304 cycle did not run the 03:30 audit: before=%d after=%d", n1, n2)
	}
}

func TestNewEmbedderHashIsNotLedger(t *testing.T) {
	emb, model, err := NewEmbedder(func(string) string { return "hash" }, nil)
	if err != nil || model != store.HashEmbedModel {
		t.Fatalf("hash: %s %v", model, err)
	}
	if _, ok := emb.(*LedgerEmbedder); ok {
		t.Fatal("hash embedder must not be wrapped in LedgerEmbedder")
	}
	if _, ok := emb.(embed.Hash); !ok {
		t.Fatalf("want embed.Hash, got %T", emb)
	}
}

func TestUnsafeAndSymlinkTreeEntriesSkipped(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("ok.md", md("OK", "fine"))
	fix.set("../escape.md", md("X", "no"))
	fix.set("/abs.md", md("X", "no"))
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	if err := idx.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM note_files WHERE path IN ('../escape.md','/abs.md')`).Scan(&n)
	if n != 0 {
		t.Fatalf("unsafe paths indexed: %d", n)
	}
}

func TestAttachMissingChunksFallsBack(t *testing.T) {
	admin, st := notesRole(t)
	ctx := context.Background()
	file := store.NoteFileRow{Path: "a.md", BlobSHA: "dead", CommitSHA: "c1", Status: "active", Audience: []string{"all"}, FrontMatter: []byte("{}")}
	_, err := st.AttachNoteFile(ctx, file, store.HashEmbedModel)
	if !errors.Is(err, store.ErrChunksMissing) {
		t.Fatalf("want ErrChunksMissing, got %v", err)
	}
	_ = admin
}

func TestNewEmbedderVertexWrapsLedgerAndRejectsGlobal(t *testing.T) {
	getenv := func(k string) string {
		switch k {
		case "NOTES_EMBEDDER":
			return "vertex"
		case "NOTES_VERTEX_PROJECT":
			return "proj"
		case "NOTES_VERTEX_LOCATION":
			return "europe-west2"
		default:
			return ""
		}
	}
	if _, _, err := NewEmbedder(getenv, nil); err == nil {
		t.Fatal("vertex without ledger must fail")
	}
	// A ledger pointer is required; the store can be nil because we do not call Embed.
	lg := &store.Ledger{}
	emb, model, err := NewEmbedder(getenv, lg)
	if err != nil {
		t.Fatal(err)
	}
	w, ok := emb.(*LedgerEmbedder)
	if !ok {
		t.Fatalf("vertex must be wrapped in LedgerEmbedder, got %T", emb)
	}
	if model != "vertex:gemini-embedding-001@768" || w.Model != model {
		t.Fatalf("model=%q", model)
	}
	inner, ok := w.Inner.(*embed.Vertex)
	if !ok || inner.Location != "europe-west2" || inner.TaskType != embed.TaskDocument {
		t.Fatalf("inner=%#v", w.Inner)
	}

	getenv = func(k string) string {
		switch k {
		case "NOTES_EMBEDDER":
			return "vertex"
		case "NOTES_VERTEX_PROJECT":
			return "proj"
		case "NOTES_VERTEX_LOCATION":
			return "global"
		default:
			return ""
		}
	}
	emb, _, err = NewEmbedder(getenv, lg)
	if err != nil {
		t.Fatal(err)
	}
	w, ok = emb.(*LedgerEmbedder)
	if !ok {
		t.Fatal("still wrapped")
	}
	_, err = w.Inner.Embed(context.Background(), []string{"x"})
	if !errors.Is(err, embed.ErrNeverSent) {
		t.Fatalf("global location err=%v", err)
	}
}

func TestNewEmbedderReservesFiveTries(t *testing.T) {
	getenv := func(k string) string {
		switch k {
		case "NOTES_EMBEDDER":
			return "vertex"
		case "NOTES_VERTEX_PROJECT":
			return "proj"
		case "NOTES_VERTEX_LOCATION":
			return "europe-west2"
		default:
			return ""
		}
	}
	emb, _, err := NewEmbedder(getenv, &store.Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	w, ok := emb.(*LedgerEmbedder)
	if !ok {
		t.Fatalf("got %T", emb)
	}
	want := DefaultEmbedReserveUSD * float64(embed.VertexMaxTries)
	if w.ReserveUSD != want || want != 0.005 || embed.VertexMaxTries != 5 {
		t.Fatalf("ReserveUSD=%v want %v (tries=%d)", w.ReserveUSD, want, embed.VertexMaxTries)
	}
	if w.Purpose != store.PurposeEmbedDoc {
		t.Fatalf("purpose=%q", w.Purpose)
	}
}

func TestNewQueryEmbedderUsesRetrievalQuery(t *testing.T) {
	getenv := func(k string) string {
		switch k {
		case "NOTES_EMBEDDER":
			return "vertex"
		case "NOTES_VERTEX_PROJECT":
			return "proj"
		case "NOTES_VERTEX_LOCATION":
			return "europe-west2"
		default:
			return ""
		}
	}
	emb, model, err := NewQueryEmbedder(getenv, &store.Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	w, ok := emb.(*LedgerEmbedder)
	if !ok {
		t.Fatalf("got %T", emb)
	}
	if model != "vertex:gemini-embedding-001@768" || w.Model != model || w.Purpose != store.PurposeEmbedQuery {
		t.Fatalf("model=%q purpose=%q", model, w.Purpose)
	}
	inner, ok := w.Inner.(*embed.Vertex)
	if !ok || inner.TaskType != embed.TaskQuery {
		t.Fatalf("inner=%#v", w.Inner)
	}
	if w.Caller != "" {
		t.Fatalf("caller must be empty until ForCaller, got %q", w.Caller)
	}
	got := EmbedModelName(w)
	if got != model {
		t.Fatalf("EmbedModelName=%q", got)
	}
	if !IsCosted(w) {
		t.Fatal("vertex query embedder must be costed")
	}
	if IsCosted(embed.Hash{}) {
		t.Fatal("hash is not costed")
	}
}

func TestCycleSetsRunIDSoRunCapApplies(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", md("A", "enough text to embed"))
	fix.set("b.md", md("B", "enough text to embed too"))
	_, c := fix.server(t)
	lg := store.NewLedger(st)
	// One reservation exceeds the default £0.35 run cap, but only if RunID is set.
	costing := &CostingEmbedder{Mode: "success", Inner: embed.Hash{}}
	wrapped := &LedgerEmbedder{
		Inner:      costing,
		Ledger:     lg,
		Caller:     "notes-sync",
		Model:      "test",
		Purpose:    store.PurposeEmbedDoc,
		ReserveUSD: 0.40 * store.GBPToUSD,
	}
	idx := newIndexer(t, st, c, wrapped)
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if wrapped.RunID == "" {
		t.Fatal("Cycle must set LedgerEmbedder.RunID")
	}
	var files, withVec, without int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE present`).Scan(&files)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NOT NULL`).Scan(&withVec)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NULL`).Scan(&without)
	if files != 2 {
		t.Fatalf("files=%d, cap lost text", files)
	}
	if without == 0 || withVec != 0 {
		t.Fatalf("run cap should leave all embeddings NULL, with=%d without=%d", withVec, without)
	}
}

func TestKillSwitchSecretAndEnv(t *testing.T) {
	run := func(name, env string, secret func(context.Context) ([]byte, error), wantDisabled bool) {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOTES_EMBEDDING_DISABLED", env)
			_, st := notesRole(t)
			fix := &githubFixture{Private: true}
			fix.set("a.md", md("A", "enough text to embed"))
			_, c := fix.server(t)
			lg := store.NewLedger(st)
			wrapped := &LedgerEmbedder{Inner: embed.Hash{}, Ledger: lg, Caller: "notes-sync", Model: "test", Purpose: store.PurposeEmbedDoc, ReserveUSD: 0.001}
			idx := newIndexer(t, st, c, wrapped)
			idx.ReadDisableSecret = secret
			ctx := context.Background()
			if err := idx.Cycle(ctx); err != nil {
				t.Fatal(err)
			}
			var withVec, without int
			_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NOT NULL`).Scan(&withVec)
			_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha AND f.present WHERE c.embedding IS NULL`).Scan(&without)
			if wrapped.Disabled != wantDisabled {
				t.Fatalf("disabled=%v want %v with=%d without=%d", wrapped.Disabled, wantDisabled, withVec, without)
			}
			if wantDisabled && (withVec != 0 || without == 0) {
				t.Fatalf("disabled path should keep text and drop embeddings: with=%d without=%d", withVec, without)
			}
			if !wantDisabled && (withVec == 0 || without != 0) {
				t.Fatalf("enabled path should embed: with=%d without=%d", withVec, without)
			}
		})
	}
	run("secret-true", "", func(context.Context) ([]byte, error) { return []byte("true"), nil }, true)
	run("secret-404", "", func(context.Context) ([]byte, error) {
		return nil, fmt.Errorf("secret manager: status 404")
	}, false)
	run("secret-other-error", "", func(context.Context) ([]byte, error) {
		return nil, fmt.Errorf("connection refused")
	}, true)
	run("env-true", "true", nil, true)
}

func TestCycleReembedsWhenModelChangesEvenOn304(t *testing.T) {
	_, st := notesRole(t)
	fix := &githubFixture{Private: true}
	fix.set("a.md", "---\ntitle: A\nsensitivity: normal\naudience: [all]\n---\n\nhello vertex re-embed\n")
	_, c := fix.server(t)
	idx := newIndexer(t, st, c, embed.Hash{})
	ctx := context.Background()
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	var hashN, vertexN int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks WHERE embed_model = $1`, store.HashEmbedModel).Scan(&hashN)
	if hashN == 0 {
		t.Fatal("expected hash chunks after the first cycle")
	}
	// Same HEAD, 304: a model change must still write the new model's rows.
	// Hash is used only as a stand-in vector source; the stored model key is vertex.
	fix.Commits304 = true
	idx.EmbedModel = "vertex:gemini-embedding-001@768"
	idx.Writes = 0
	idx.EmbedCalls = 0
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks WHERE embed_model = $1`, "vertex:gemini-embedding-001@768").Scan(&vertexN)
	if idx.Writes == 0 || vertexN == 0 || idx.EmbedCalls == 0 {
		t.Fatalf("model change short-circuited: writes=%d vertex_chunks=%d embed_calls=%d", idx.Writes, vertexN, idx.EmbedCalls)
	}
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks WHERE embed_model = $1`, store.HashEmbedModel).Scan(&hashN)
	if hashN == 0 {
		t.Fatal("hash rows must be kept (search is model-scoped; rollback stays possible)")
	}
	vec := make([]float32, embed.Dimensions)
	vec[0] = 1
	hashHits, err := st.SearchNotes(ctx, store.NotesSearchQuery{Text: "hello", EmbedModel: store.HashEmbedModel, Vector: vec, ThirdPartyAllowed: true, IncludeOtherAudiences: true, CallerAudience: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}
	vertexHits, err := st.SearchNotes(ctx, store.NotesSearchQuery{Text: "hello", EmbedModel: "vertex:gemini-embedding-001@768", Vector: vec, ThirdPartyAllowed: true, IncludeOtherAudiences: true, CallerAudience: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hashHits) == 0 || len(vertexHits) == 0 {
		t.Fatalf("expected both models searchable separately, hash=%d vertex=%d", len(hashHits), len(vertexHits))
	}
	// A second 304 with the same (new) model must skip.
	idx.Writes = 0
	idx.EmbedCalls = 0
	if err := idx.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if idx.Writes != 0 {
		t.Fatalf("second 304 after the model change wrote %d", idx.Writes)
	}
}
