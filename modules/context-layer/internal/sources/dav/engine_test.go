package dav_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/sources/carddav"
	"github.com/example-org/ai-context-layer/internal/sources/dav"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// fakeDAV is a one-address-book CardDAV server over TLS.
type fakeDAV struct {
	*httptest.Server
	mu        sync.Mutex
	cards     map[string]string // name -> vCard body
	etags     map[string]string
	ctag      string
	token     int
	changes   map[int][]string // token -> names changed since (for REPORT)
	gone      []string         // names removed since the token (404 in REPORT)
	log       []string
	failGET   map[string]int // name -> status
	bigGET    map[string]bool
	noSync    bool
	staleTok  bool
	evilHref  bool
	rawHref   string // when set, REPORT also lists this href verbatim
	hideBook  bool   // Discover lists no collection
	sawAuthOn []string
}

func newFake(t *testing.T) *fakeDAV {
	f := &fakeDAV{cards: map[string]string{}, etags: map[string]string{}, ctag: "c1", failGET: map[string]int{}, bigGET: map[string]bool{}}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeDAV) put(name, uid, fn string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cards[name] = fmt.Sprintf("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:%s\r\nFN:%s\r\nEMAIL:%s@example.test\r\nTEL:+44 7700 900123\r\nPHOTO;ENCODING=b:AAAA\r\nEND:VCARD\r\n", uid, fn, uid)
	f.etags[name] = fmt.Sprintf("e-%s-%d", fn, len(f.log)+len(f.cards))
	f.token++
	f.ctag = fmt.Sprintf("c%d", f.token+1)
}

func (f *fakeDAV) remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.cards, name)
	delete(f.etags, name)
	f.gone = append(f.gone, name)
	f.token++
	f.ctag = fmt.Sprintf("c%d", f.token+1)
}

func (f *fakeDAV) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, l := range f.log {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeDAV) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	depth := r.Header.Get("Depth")
	f.log = append(f.log, fmt.Sprintf("%s %s %s", r.Method, r.URL.Path, depth))
	if u, p, ok := r.BasicAuth(); !ok || u != "user@example.test" || p != "app-pass" {
		w.WriteHeader(401)
		return
	}
	ms := func(inner string) {
		w.WriteHeader(207)
		io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:cs="http://calendarserver.org/ns/" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">`+inner+`</d:multistatus>`)
	}
	switch {
	case r.Method == "PROPFIND" && r.URL.Path == "/":
		ms(`<d:response><d:href>/</d:href><d:propstat><d:prop><d:current-user-principal><d:href>/principal/</d:href></d:current-user-principal></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	case r.Method == "PROPFIND" && r.URL.Path == "/principal/":
		ms(`<d:response><d:href>/principal/</d:href><d:propstat><d:prop><card:addressbook-home-set><d:href>/home/</d:href></card:addressbook-home-set></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	case r.Method == "PROPFIND" && r.URL.Path == "/home/":
		tok := ""
		if !f.noSync {
			tok = fmt.Sprintf("<d:sync-token>tok-%d</d:sync-token>", f.token)
		}
		if f.hideBook {
			ms(`<d:response><d:href>/home/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
			return
		}
		ms(`<d:response><d:href>/home/book/</d:href><d:propstat><d:prop><d:displayname>Family</d:displayname><cs:getctag>` + f.ctag + `</cs:getctag>` + tok +
			`<d:resourcetype><d:collection/><card:addressbook/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	case r.Method == "PROPFIND" && r.URL.Path == "/home/book/":
		var names []string
		for n := range f.cards {
			names = append(names, n)
		}
		sort.Strings(names)
		var sb strings.Builder
		sb.WriteString(`<d:response><d:href>/home/book/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><card:addressbook/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		for _, n := range names {
			sb.WriteString(`<d:response><d:href>/home/book/` + n + `</d:href><d:propstat><d:prop><d:getetag>"` + f.etags[n] + `"</d:getetag><d:getcontenttype>text/vcard</d:getcontenttype><d:resourcetype/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat><d:propstat><d:prop><d:sync-token/></d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat></d:response>`)
		}
		ms(sb.String())
	case r.Method == "REPORT":
		if f.staleTok && strings.Contains(string(body), "tok-") {
			w.WriteHeader(410)
			return
		}
		var sb strings.Builder
		for _, n := range f.gone {
			sb.WriteString(`<d:response><d:href>/home/book/` + n + `</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`)
		}
		var names []string
		for n := range f.cards {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			sb.WriteString(`<d:response><d:href>/home/book/` + n + `</d:href><d:propstat><d:prop><d:getetag>"` + f.etags[n] + `"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		}
		if f.evilHref {
			sb.WriteString(`<d:response><d:href>https://evil.example/home/book/x.vcf</d:href><d:propstat><d:prop><d:getetag>"x"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		}
		if f.rawHref != "" {
			sb.WriteString(`<d:response><d:href>` + f.rawHref + `</d:href><d:propstat><d:prop><d:getetag>"r"</d:getetag></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		}
		ms(sb.String() + fmt.Sprintf("<d:sync-token>tok-%d</d:sync-token>", f.token))
	case r.Method == "GET":
		name := strings.TrimPrefix(r.URL.Path, "/home/book/")
		if st := f.failGET[name]; st != 0 {
			w.WriteHeader(st)
			return
		}
		if f.bigGET[name] {
			f.mu.Unlock()
			w.Write(make([]byte, 50<<20))
			f.mu.Lock()
			return
		}
		b, ok := f.cards[name]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", `"`+f.etags[name]+`"`)
		io.WriteString(w, b)
	default:
		w.WriteHeader(405)
	}
}

func (f *fakeDAV) puller(t *testing.T, st *store.Store, now func() time.Time) *dav.Puller {
	host, _, _ := net.SplitHostPort(strings.TrimPrefix(f.URL, "https://"))
	p := carddav.FromConfig(configFor(f.URL))
	p.Username, p.Password = "user@example.test", "app-pass"
	p.Hosts = regexp.MustCompile(`^` + regexp.QuoteMeta(host) + `$`)
	p.HTTP = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec
	p.Deleter = st
	p.Now = now
	return p
}

func TestUnchangedCtagSkipsFetches(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.noSync = true
	f.put("a.vcf", "uid-a", "Ada")
	f.put("b.vcf", "uid-b", "Bob")
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if n, err := r.RunCounted(ctx, p); err != nil || n != 2 {
		t.Fatalf("first pull: n=%d err=%v", n, err)
	}
	before := len(f.log)
	if n, err := r.RunCounted(ctx, p); err != nil || n != 0 {
		t.Fatalf("second pull: n=%d err=%v", n, err)
	}
	for _, l := range f.log[before:] {
		if strings.HasPrefix(l, "GET") || strings.HasPrefix(l, "REPORT") || strings.HasPrefix(l, "PROPFIND /home/book/") {
			t.Fatalf("unchanged ctag still did: %s", l)
		}
	}
}

func TestCtagWithoutTokenFallsBackToEtags(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.noSync = true
	f.put("a.vcf", "uid-a", "Ada")
	f.put("b.vcf", "uid-b", "Bob")
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	f.put("b.vcf", "uid-b", "Bobby") // ctag and etag change for b only
	gets := f.count("GET")
	if n, err := r.RunCounted(ctx, p); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if d := f.count("GET") - gets; d != 1 {
		t.Fatalf("fetched %d objects, want only the changed one", d)
	}
}

func TestSyncTokenDelta(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	f.put("b.vcf", "uid-b", "Bob")
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if n, err := r.RunCounted(ctx, p); err != nil || n != 2 {
		t.Fatalf("first: n=%d err=%v", n, err)
	}
	cp, _ := st.GetCheckpoint(ctx, "contacts")
	if !strings.Contains(string(cp), "tok-2") {
		t.Fatalf("checkpoint has no sync token: %s", cp)
	}
	f.put("c.vcf", "uid-c", "Cy")
	gets := f.count("GET")
	if n, err := r.RunCounted(ctx, p); err != nil || n != 1 {
		t.Fatalf("delta: n=%d err=%v", n, err)
	}
	if f.count("REPORT") != 1 || f.count("GET")-gets != 1 {
		t.Fatalf("expected one REPORT and one GET, log=%v", f.log)
	}
	// 410: token cleared, full listing, still idempotent.
	f.staleTok = true
	f.put("c.vcf", "uid-c", "Cy2")
	if n, err := r.RunCounted(ctx, p); err != nil || n != 1 {
		t.Fatalf("after 410: n=%d err=%v", n, err)
	}
	if n, _ := st.CountRaw(ctx, "contacts"); n != 3 {
		t.Fatalf("raw rows %d", n)
	}
}

func TestFailureDoesNotAdvanceCursorAndRetryIsIdempotent(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	f.put("b.vcf", "uid-b", "Bob")
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	before, _ := st.GetCheckpoint(ctx, "contacts")

	f.put("a.vcf", "uid-a", "Ada2")
	f.put("b.vcf", "uid-b", "Bob2")
	f.failGET["b.vcf"] = 500
	if _, err := r.RunCounted(ctx, p); err == nil {
		t.Fatal("want an error")
	}
	after, _ := st.GetCheckpoint(ctx, "contacts")
	if string(before) != string(after) {
		t.Fatalf("cursor advanced on failure:\nbefore %s\nafter  %s", before, after)
	}
	h, _ := st.ListHealth(ctx)
	for _, x := range h {
		if x.Source == "contacts" && x.Status != "error" {
			t.Fatalf("health %q", x.Status)
		}
	}
	// Recovery: a was already landed (changed), b lands now; a second pull is a no-op.
	delete(f.failGET, "b.vcf")
	if n, err := r.RunCounted(ctx, p); err != nil || n != 1 {
		t.Fatalf("recovery: n=%d err=%v (a was already landed, only b is new)", n, err)
	}
	if n, err := r.RunCounted(ctx, p); err != nil || n != 0 {
		t.Fatalf("repeat: n=%d err=%v", n, err)
	}
	if n, _ := st.CountRaw(ctx, "contacts"); n != 2 {
		t.Fatalf("rows %d", n)
	}
}

func TestDeletedContactLeavesSearchAndTombstones(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Zorblax")
	f.put("b.vcf", "uid-b", "Bob")
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	proc := &ingest.Processor{Store: st, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{"contacts": normalize.Contact{}}}
	if _, err := proc.Once(ctx); err != nil {
		t.Fatal(err)
	}
	search := func() int {
		docs, err := st.Search(ctx, store.SearchQuery{Text: "Zorblax"})
		if err != nil {
			t.Fatal(err)
		}
		return len(docs)
	}
	if search() != 1 {
		t.Fatal("card not searchable before deletion")
	}
	f.remove("a.vcf")
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if search() != 0 {
		t.Fatal("deleted contact is still a search hit")
	}
	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM tombstones WHERE source = 'contacts'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("tombstones=%d err=%v", n, err)
	}
	if _, err := st.RawBySourceID(ctx, "contacts", "uid-a"); err == nil {
		t.Fatal("raw row survived")
	}
	// The tombstone holds an id and a time and nothing else.
	var cols int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'tombstones'`).Scan(&cols)
	if cols != 3 {
		t.Fatalf("tombstones has %d columns", cols)
	}
}

func TestWeeklyListingCatchesMissedDelete(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	f.put("b.vcf", "uid-b", "Bob")
	r := &ingest.Runner{Store: st}
	clock := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	p := f.puller(t, st, func() time.Time { return clock })
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	// The server drops a card without reporting it and without a ctag change.
	f.mu.Lock()
	delete(f.cards, "a.vcf")
	delete(f.etags, "a.vcf")
	f.mu.Unlock()
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountRaw(ctx, "contacts"); n != 2 {
		t.Fatalf("a delete was applied before the weekly listing: %d", n)
	}
	clock = clock.Add(8 * 24 * time.Hour)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountRaw(ctx, "contacts"); n != 1 {
		t.Fatalf("weekly listing did not remove the missed delete: %d", n)
	}
}

func TestOversizeResourceSkippedWithHealthNote(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	f.put("big.vcf", "uid-big", "Big")
	f.bigGET["big.vcf"] = true
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	n, err := r.RunCounted(ctx, p)
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	h, _ := st.ListHealth(ctx)
	for _, x := range h {
		if x.Source == "contacts" {
			if x.Status != "degraded" || !strings.Contains(x.DegradedDetail, "skipped 1") {
				t.Fatalf("health %q %q", x.Status, x.DegradedDetail)
			}
			return
		}
	}
	t.Fatal("no contacts health row")
}

func TestAbsoluteHrefOnOtherHostRejected(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	f.evilHref = true
	f.put("a.vcf", "uid-a", "Ada2")
	before, _ := st.GetCheckpoint(ctx, "contacts")
	gets := f.count("GET")
	_, err := r.RunCounted(ctx, p)
	if err == nil || !strings.Contains(err.Error(), dav.ErrHostNotAllowed.Error()) {
		t.Fatalf("err=%v", err)
	}
	if f.count("GET") != gets {
		t.Fatal("an object was fetched after a bad href")
	}
	after, _ := st.GetCheckpoint(ctx, "contacts")
	if string(before) != string(after) {
		t.Fatal("cursor moved")
	}
}

func TestNotConfigured(t *testing.T) {
	st := testutil.Store(t)
	p := carddav.FromConfig(configFor("https://contacts.icloud.com"))
	p.Username, p.Password = "", "REPLACE_ME"
	p.Deleter = st
	_, err := p.Pull(context.Background(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), ingest.ErrNotConfigured.Error()) {
		t.Fatalf("err=%v", err)
	}
}

func (f *fakeDAV) seed(n int) {
	for i := 0; i < n; i++ {
		f.put(fmt.Sprintf("c%03d.vcf", i), fmt.Sprintf("uid-%03d", i), fmt.Sprintf("Person%03d", i))
	}
}

// wipe makes the server answer a successful listing with no cards and no
// delete report: the wrong-but-successful answer SA-407 guards against.
func (f *fakeDAV) wipe() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cards = map[string]string{}
	f.etags = map[string]string{}
}

func TestVanishedCollectionTombstonedOnlyAfterTwoPassesAnHourApart(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.seed(3)
	r := &ingest.Runner{Store: st}
	clock := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	p := f.puller(t, st, func() time.Time { return clock })
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hideBook = true
	f.mu.Unlock()
	raw := func() int { n, _ := st.CountRaw(ctx, "contacts"); return n }
	// First pass that misses the collection: nothing happens.
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if raw() != 3 {
		t.Fatalf("one absence tombstoned: %d left", raw())
	}
	// A second pass inside the hour does not count either.
	clock = clock.Add(30 * time.Minute)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if raw() != 3 {
		t.Fatalf("absence under an hour tombstoned: %d left", raw())
	}
	// The collection comes back: the clock restarts.
	f.mu.Lock()
	f.hideBook = false
	f.mu.Unlock()
	clock = clock.Add(2 * time.Hour)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hideBook = true
	f.mu.Unlock()
	clock = clock.Add(time.Minute)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(59 * time.Minute)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if raw() != 3 {
		t.Fatalf("a returned collection kept its old clock: %d left", raw())
	}
	// Absent on two passes at least an hour apart.
	clock = clock.Add(time.Minute)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if raw() != 0 {
		t.Fatalf("vanished collection not tombstoned: %d left", raw())
	}
	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM tombstones WHERE source = 'contacts'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("tombstones=%d err=%v", n, err)
	}
	cur, err := st.GetCheckpoint(ctx, "contacts")
	if err != nil {
		t.Fatal(err)
	}
	if got := dav.DecodeCursor(cur); len(got.Collections) != 0 {
		t.Fatalf("state of the vanished collection was kept: %d", len(got.Collections))
	}
}

func TestEmptyListingOf100NeedsConfirmingPass(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.seed(100)
	r := &ingest.Runner{Store: st}
	clock := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	p := f.puller(t, st, func() time.Time { return clock })
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountRaw(ctx, "contacts"); n != 100 {
		t.Fatalf("seeded %d", n)
	}
	f.wipe()
	tombs := func() int {
		var n int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM tombstones WHERE source = 'contacts'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The weekly full listing is the first pass that sees the empty answer.
	clock = clock.Add(8 * 24 * time.Hour)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if tombs() != 0 {
		t.Fatalf("first pass tombstoned %d", tombs())
	}
	// Inside the hour the delete is still held.
	clock = clock.Add(30 * time.Minute)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if tombs() != 0 || func() int { n, _ := st.CountRaw(ctx, "contacts"); return n }() != 100 {
		t.Fatalf("held delete applied early: %d", tombs())
	}
	// A confirming pass an hour after the first applies all 100.
	clock = clock.Add(31 * time.Minute)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if tombs() != 100 {
		t.Fatalf("confirming pass tombstoned %d, want 100", tombs())
	}
}

func TestSmallDeleteIsNotHeld(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.seed(30)
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ { // exactly the floor of max(20, 50%)
		f.remove(fmt.Sprintf("c%03d.vcf", i))
	}
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountRaw(ctx, "contacts"); n != 10 {
		t.Fatalf("20 deletes of 30 were held: %d left", n)
	}
}

// c-13: a collection's first listing is a backfill (claimed behind live items);
// a later change to it is a fresh delta and is live.
func TestFirstListingIsBacklogAndLaterDeltaIsLive(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	f.put("b.vcf", "uid-b", "Bob")
	r := &ingest.Runner{Store: st}
	p := f.puller(t, st, nil)
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	f.put("c.vcf", "uid-c", "Cy")
	if _, err := r.RunCounted(ctx, p); err != nil {
		t.Fatal(err)
	}
	band := func(uid string) store.Priority {
		var b int16
		if err := st.Pool.QueryRow(ctx, `SELECT priority FROM raw_items WHERE source='contacts' AND source_id=$1`, uid).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return store.Priority(b)
	}
	if band("uid-a") != store.PriorityDAV || band("uid-b") != store.PriorityDAV {
		t.Fatalf("first-listing cards in bands %d,%d, want the DAV backlog band %d", band("uid-a"), band("uid-b"), store.PriorityDAV)
	}
	if band("uid-c") != store.PriorityLive {
		t.Fatalf("a later change is in band %d, want live (%d)", band("uid-c"), store.PriorityLive)
	}
}
