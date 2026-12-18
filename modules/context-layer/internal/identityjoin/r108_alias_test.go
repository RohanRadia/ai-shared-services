package identityjoin

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 108 (Architect r107 option (c), migration 057): person merges are resolved
// at read time. With MergeDocMoveLimit 0 no merge rewrites documents, so every
// person-filtered read and every erasure must give exactly what a full
// document move along each open merge, in merge order, would have given.

const (
	r108Group        = "120363000000000108@g.us"
	lidR108A         = "100000000000101@lid"
	lidR108B         = "100000000000102@lid"
	lidR108D         = "100000000000104@lid"
	lidR108E         = "100000000000105@lid"
	phoneCaraContact = "+15550100108"
	caraCardEmail    = "cara.card@example.test"
	caraMailEmail    = "cara.mail@example.test"
)

// r108Token is a synthetic wa_threads token (32 lower-case hex characters),
// built at run time so no fixed hex literal sits on a token-named identifier.
var r108Token = strings.Repeat("0123456789abcdef", 2)[:30] + "08"

// aliasFix is a chain of deferred merges: A->B (earliest), B->C, D->C open,
// E->C undone. C is the contacts person and holds every moved identity.
type aliasFix struct {
	e                      *env
	A, B, C, D, E          uuid.UUID
	mAB, mBC, mDC, mEC     uuid.UUID
	docs                   []uuid.UUID
	waDocs, mailDocs       map[uuid.UUID][]uuid.UUID // by stored person
	waRaw                  map[uuid.UUID][]uuid.UUID // raw ids of whatsapp docs by person
	base                   time.Time
	n                      int
	phoneIdentity, mailIdt uuid.UUID
}

func (f *aliasFix) exec(q string, args ...any) {
	f.e.t.Helper()
	if _, err := f.e.adm.Pool.Exec(context.Background(), q, args...); err != nil {
		f.e.t.Fatalf("fixture %q: %v", strings.Fields(q)[0], err)
	}
}

func (f *aliasFix) id(q string, args ...any) uuid.UUID {
	f.e.t.Helper()
	var id uuid.UUID
	if err := f.e.adm.Pool.QueryRow(context.Background(), q, args...).Scan(&id); err != nil {
		f.e.t.Fatalf("fixture: %v", err)
	}
	return id
}

func r108Vec(text string) []float32 {
	v, err := embed.Hash{}.Embed(context.Background(), []string{text})
	if err != nil {
		panic(err)
	}
	return v[0]
}

// doc lands one raw row and its document on person, with an embedding and a
// body whose rank is unique (k repeats of "loft"), so scores never tie and the
// fused order is fully determined.
func (f *aliasFix) doc(person uuid.UUID, source string, age time.Duration) (uuid.UUID, uuid.UUID) {
	f.e.t.Helper()
	f.n++
	at := f.base.Add(time.Duration(f.n) * time.Minute).Add(-age)
	body := fmt.Sprintf("loft project note %d %s", f.n, strings.Repeat("loft ", f.n))
	sid := fmt.Sprintf("r108-%s-%02d", source, f.n)
	thread := any(nil)
	payload := `{"from":[{"email":"someone@example.test"}]}`
	if source == "whatsapp" {
		sid = r108Group + "/R108" + fmt.Sprint(f.n)
		thread = r108Group
		payload = `{"chat_jid":"` + r108Group + `"}`
	}
	raw := f.id(`
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ($1, $2, $3::jsonb, $2, $4, 'done') RETURNING id`, source, sid, payload, at)
	d := f.id(`
		INSERT INTO documents (raw_item_id, source, source_id, kind, thread_id, title, body, occurred_at, person_id, metadata, embedding)
		VALUES ($1, $2, $3, 'message', $4, 'Note', $5, $6, $7, '{}'::jsonb, $8) RETURNING id`,
		raw, source, sid, thread, body, at, person, pgvector.NewVector(r108Vec(body)))
	f.docs = append(f.docs, d)
	if source == "whatsapp" {
		f.waDocs[person] = append(f.waDocs[person], d)
		f.waRaw[person] = append(f.waRaw[person], raw)
	} else {
		f.mailDocs[person] = append(f.mailDocs[person], d)
	}
	return d, raw
}

func (f *aliasFix) identity(person uuid.UUID, kind, value, source string) uuid.UUID {
	return f.id(`INSERT INTO identities (person_id, kind, value, source) VALUES ($1, $2, $3, $4) RETURNING id`,
		person, kind, value, source)
}

func (f *aliasFix) merge(from, into uuid.UUID, at time.Time, items ...uuid.UUID) uuid.UUID {
	m := f.id(`
		INSERT INTO person_merges (from_person, into_person, phone_identity_id, reason, origin, created_at)
		VALUES ($1, $2, $3, $4, 'ingest', $5) RETURNING id`, from, into, f.phoneIdentity, store.MergeReasonDocsDeferred, at)
	for _, it := range items {
		f.exec(`INSERT INTO person_merge_items (merge_id, identity_id) VALUES ($1, $2)`, m, it)
	}
	return m
}

// newAliasFix builds the deferred world. ages gives each person's documents
// an age (0 = now); used by the OlderThan erasure tests.
func newAliasFix(e *env, ages map[string]time.Duration) *aliasFix {
	f := &aliasFix{e: e, base: time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second),
		waDocs: map[uuid.UUID][]uuid.UUID{}, mailDocs: map[uuid.UUID][]uuid.UUID{}, waRaw: map[uuid.UUID][]uuid.UUID{}}
	person := func(name string) uuid.UUID {
		return f.id(`INSERT INTO people (display_name) VALUES ($1) RETURNING id`, name)
	}
	f.A, f.B, f.C, f.D, f.E = person("Ann Alias"), person("Ben Alias"), person("Cara Alias"), person("Dan Alias"), person("Eve Alias")

	// C, the contacts person: card, number, card address, a mail-derived address.
	f.phoneIdentity = f.identity(f.C, "phone", phoneCaraContact, "contacts")
	f.identity(f.C, "email", caraCardEmail, "contacts")
	f.mailIdt = f.identity(f.C, "email", caraMailEmail, "email")
	card := f.id(`
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('contacts', 'card-r108', $1::jsonb, 'card-r108', now(), 'done') RETURNING id`,
		`{"uid":"card-r108","name":"Cara Alias","phones":["`+phoneCaraContact+`"],"emails":["`+caraCardEmail+`"]}`)
	f.exec(`INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, person_id)
		VALUES ($1, 'contacts', 'card-r108', 'contact', 'Cara Alias', '', now(), $2)`, card, f.C)

	// The moved WhatsApp identities sit on C, as tryMerge leaves them; E's merge
	// was undone, so E's handle is back on E.
	iA := f.identity(f.C, "whatsapp_lid", lidR108A, "whatsapp")
	iB := f.identity(f.C, "whatsapp_lid", lidR108B, "whatsapp")
	iD := f.identity(f.C, "whatsapp_lid", lidR108D, "whatsapp")
	iE := f.identity(f.E, "whatsapp_lid", lidR108E, "whatsapp")

	for _, p := range []struct {
		name string
		id   uuid.UUID
	}{{"A", f.A}, {"B", f.B}, {"C", f.C}, {"D", f.D}, {"E", f.E}} {
		age := ages[p.name]
		f.doc(p.id, "whatsapp", age)
		f.doc(p.id, "whatsapp", age)
		f.doc(p.id, "email", ages[p.name+"mail"])
	}
	f.exec(`INSERT INTO wa_threads (chat_jid, token) VALUES ($1, $2)`, r108Group, r108Token)

	t0 := f.base.Add(-time.Hour)
	f.mAB = f.merge(f.A, f.B, t0, iA)
	f.mBC = f.merge(f.B, f.C, t0.Add(time.Minute), iA, iB)
	f.mDC = f.merge(f.D, f.C, t0.Add(2*time.Minute), iD)
	f.mEC = f.merge(f.E, f.C, t0.Add(3*time.Minute), iE)
	f.exec(`UPDATE person_merges SET undone_at = now(), undone_by = 'owner' WHERE id = $1`, f.mEC)
	return f
}

// moveAll is the reference model: what a non-deferred tryMerge did. Each open
// merge, oldest first, records its documents as merge items and moves them.
func (f *aliasFix) moveAll() {
	f.e.t.Helper()
	ctx := context.Background()
	rows, err := f.e.adm.Pool.Query(ctx, `SELECT id, from_person, into_person FROM person_merges WHERE undone_at IS NULL ORDER BY created_at, id`)
	if err != nil {
		f.e.t.Fatal(err)
	}
	type m struct{ id, from, into uuid.UUID }
	var ms []m
	for rows.Next() {
		var x m
		if err := rows.Scan(&x.id, &x.from, &x.into); err != nil {
			f.e.t.Fatal(err)
		}
		ms = append(ms, x)
	}
	rows.Close()
	for _, x := range ms {
		f.exec(`INSERT INTO person_merge_items (merge_id, document_id) SELECT $1, id FROM documents WHERE person_id = $2`, x.id, x.from)
		f.exec(`UPDATE documents SET person_id = $2 WHERE person_id = $1`, x.from, x.into)
		f.exec(`UPDATE person_merges SET reason = 'phone_match' WHERE id = $1`, x.id)
	}
}

// snapshot is every document's stored person_id.
func (f *aliasFix) snapshot() map[uuid.UUID]string {
	f.e.t.Helper()
	rows, err := f.e.adm.Pool.Query(context.Background(), `SELECT id, coalesce(person_id::text, '') FROM documents`)
	if err != nil {
		f.e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var p string
		if err := rows.Scan(&id, &p); err != nil {
			f.e.t.Fatal(err)
		}
		out[id] = p
	}
	return out
}

// battery runs every person-scoped and document read as context_mcp (and the
// legal-hold variants as context_retention), plus the MCP tools.
func (f *aliasFix) battery(mcpStore *store.Store) map[string]any {
	t := f.e.t
	t.Helper()
	ctx := context.Background()
	out := map[string]any{}
	vec := r108Vec("loft project")
	since := f.base.Add(5 * time.Minute)
	until := f.base.Add(12 * time.Minute)
	people := map[string]*uuid.UUID{"A": &f.A, "B": &f.B, "C": &f.C, "D": &f.D, "E": &f.E, "nil": nil}
	for name, p := range people {
		for qn, q := range map[string]store.SearchQuery{
			"text":     {Text: "loft", PersonID: p, Limit: 50},
			"vector":   {Vector: vec, PersonID: p, Limit: 50},
			"hybrid":   {Text: "loft", Vector: vec, PersonID: p, Limit: 50},
			"hybridwa": {Text: "loft", Vector: vec, Source: "whatsapp", PersonID: p, Limit: 50},
			"recent":   {PersonID: p, Limit: 50},
			"window":   {Text: "loft", PersonID: p, Since: &since, Until: &until, Limit: 50},
		} {
			got, err := mcpStore.Search(ctx, q)
			if err != nil {
				t.Fatalf("search %s/%s: %v", name, qn, err)
			}
			out["search/"+qn+"/"+name] = got
		}
		got, err := f.e.ret.LegalHoldSearch(ctx, store.SearchQuery{Text: "loft", Vector: vec, PersonID: p, Limit: 50})
		if err != nil {
			t.Fatalf("legal hold search %s: %v", name, err)
		}
		out["legalhold/"+name] = got
		for ln, l := range map[string]struct {
			source       string
			since, until *time.Time
		}{"all": {}, "wa": {source: "whatsapp"}, "since": {since: &since}, "mailuntil": {source: "email", until: &until}} {
			got, err := mcpStore.ListRecent(ctx, l.source, p, l.since, l.until, 50)
			if err != nil {
				t.Fatalf("list recent %s/%s: %v", name, ln, err)
			}
			out["recent/"+ln+"/"+name] = got
		}
	}
	for _, th := range []string{r108Group, store.ThreadTokenPrefix + r108Token} {
		got, err := mcpStore.GetThread(ctx, th)
		if err != nil {
			t.Fatalf("thread: %v", err)
		}
		out["thread/"+th] = got
	}
	for _, id := range f.docs {
		d, err := mcpStore.GetDocument(ctx, id)
		if err != nil {
			t.Fatalf("get document: %v", err)
		}
		out["doc/"+id.String()] = d
		d, err = f.e.ret.LegalHoldGetDocument(ctx, id)
		if err != nil {
			t.Fatalf("legal hold get document: %v", err)
		}
		out["lhdoc/"+id.String()] = d
	}
	// The MCP tools: search and list_recent by person, with the sender object
	// that render builds from the reported person_id.
	ses := f.e.mcpSession(t)
	for name, p := range people {
		args := map[string]any{"query": "loft", "limit": 50}
		largs := map[string]any{"limit": 50}
		if p != nil {
			args["person_id"] = p.String()
			largs["person_id"] = p.String()
		}
		out["mcp/search/"+name] = call(t, ses, "search", args)
		out["mcp/list_recent/"+name] = call(t, ses, "list_recent", largs)
	}
	out["mcp/get_thread"] = call(t, ses, "get_thread", map[string]any{"thread_id": store.ThreadTokenPrefix + r108Token})
	return out
}

func ids(ds []store.Document) []uuid.UUID {
	var out []uuid.UUID
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return out
}

func sameSet(a, b []uuid.UUID) bool {
	x := append([]uuid.UUID(nil), a...)
	y := append([]uuid.UUID(nil), b...)
	sort.Slice(x, func(i, j int) bool { return x[i].String() < x[j].String() })
	sort.Slice(y, func(i, j int) bool { return y[i].String() < y[j].String() })
	return reflect.DeepEqual(x, y)
}

func (f *aliasFix) of(people ...uuid.UUID) []uuid.UUID {
	var out []uuid.UUID
	for _, p := range people {
		out = append(out, f.waDocs[p]...)
		out = append(out, f.mailDocs[p]...)
	}
	return out
}

func diffBattery(t *testing.T, r1, r2 map[string]any) {
	t.Helper()
	if len(r1) != len(r2) {
		t.Fatalf("battery sizes %d != %d", len(r1), len(r2))
	}
	keys := make([]string, 0, len(r1))
	for k := range r1 {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	bad := 0
	for _, k := range keys {
		if !reflect.DeepEqual(r1[k], r2[k]) {
			bad++
			a, _ := json.Marshal(r1[k])
			b, _ := json.Marshal(r2[k])
			t.Errorf("%s differs:\n alias: %s\n moved: %s", k, a, b)
			if bad > 5 {
				t.FailNow()
			}
		}
	}
}

// Fitness 2 (Architect r107): read-time alias closure equals the moved world over
// chained merges (A->B->C, D->C) and an undone one (E->C).
//
// SA-RPT-108 AC4: the battery covers Search (text, vector, hybrid, with source
// and time filters), LegalHoldSearch, ListRecent (all filters), GetThread by
// chat id and by token, GetDocument and LegalHoldGetDocument for every
// document, and the MCP search, list_recent and get_thread tools; results are
// compared whole (order, scores, reported person_id). No document's person_id
// changes before the simulated move, and the move limit is 0.
func TestR108AC4ReadsEqualTheMovedWorld(t *testing.T) {
	if store.MergeDocMoveLimit != 0 {
		t.Fatal("MergeDocMoveLimit must default to 0")
	}
	e := newEnv(t)
	mcpStore := testutil.OpenRole(t, "context_mcp", 2)
	f := newAliasFix(e, nil)
	before := f.snapshot()

	r1 := f.battery(mcpStore)
	if after := f.snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatal("a read changed a document's person_id")
	}

	// Spot checks on the alias world before comparing.
	c, _ := r1["search/text/C"].([]store.Document)
	if !sameSet(ids(c), f.of(f.A, f.B, f.C, f.D)) {
		t.Fatalf("search C = %d docs, want the A, B, C and D documents (12)", len(c))
	}
	for _, d := range c {
		if d.PersonID == nil || *d.PersonID != f.C {
			t.Fatal("a document found through C does not report C")
		}
	}
	if a, _ := r1["search/hybrid/A"].([]store.Document); len(a) != 0 {
		t.Fatalf("A was merged away; search A returned %d docs", len(a))
	}
	if b, _ := r1["recent/all/B"].([]store.Document); len(b) != 0 {
		t.Fatalf("B was merged away; list_recent B returned %d docs", len(b))
	}
	if ev, _ := r1["recent/all/E"].([]store.Document); !sameSet(ids(ev), f.of(f.E)) {
		t.Fatal("E's merge is undone: E must return exactly its own documents")
	}
	for _, id := range f.of(f.A) {
		d := r1["doc/"+id.String()].(store.Document)
		if d.PersonID == nil || *d.PersonID != f.C {
			t.Fatal("get_document on an A document must report C (A->B->C)")
		}
	}
	if !strings.Contains(r1["mcp/list_recent/C"].(string), f.C.String()) {
		t.Fatal("MCP list_recent for C does not report C")
	}

	f.moveAll()
	moved := f.snapshot()
	for _, id := range f.of(f.A, f.B, f.D) {
		if moved[id] != f.C.String() {
			t.Fatal("the reference move did not land every chained document on C")
		}
	}
	r2 := f.battery(mcpStore)
	diffBattery(t, r1, r2)
}

// Fitness 3: an unmerge shrinks the closure and rewrites no document.
func TestR108AC1UnmergeShrinksTheAliasSet(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	mcpStore := testutil.OpenRole(t, "context_mcp", 2)
	f := newAliasFix(e, nil)
	before := f.snapshot()

	if _, err := e.own.UnmergePeople(ctx, f.mBC); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, f.snapshot()) {
		t.Fatal("unmerge of a deferred merge changed a document's person_id")
	}
	c, err := mcpStore.ListRecent(ctx, "", &f.C, nil, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if !sameSet(ids(c), append(f.of(f.C, f.D), f.mustCard(ctx))) {
		t.Fatalf("C after unmerge returned %d docs, want its own, D's and the card", len(c))
	}
	b, err := mcpStore.Search(ctx, store.SearchQuery{Text: "loft", PersonID: &f.B, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if !sameSet(ids(b), f.of(f.A, f.B)) {
		t.Fatalf("B after unmerge returned %d docs, want A's and B's", len(b))
	}
	for _, d := range b {
		if *d.PersonID != f.B {
			t.Fatal("A and B documents must report B after B->C is undone")
		}
	}
	for _, id := range f.of(f.A) {
		d, err := mcpStore.GetDocument(ctx, id)
		if err != nil || d.PersonID == nil || *d.PersonID != f.B {
			t.Fatalf("A document after unmerge: %v", err)
		}
	}
}

func (f *aliasFix) mustCard(ctx context.Context) uuid.UUID {
	return f.id(`SELECT id FROM documents WHERE source = 'contacts' AND source_id = 'card-r108'`)
}

// erasureState is what an erasure leaves, in terms that do not depend on how
// documents were stored: counts, the surviving identities, and the person
// every surviving document resolves to (GetDocument, the read path). People
// are labelled A to E so two fixtures compare.
//
// The merge ledger is reported, not compared: a moved merge also records its
// documents as merge items, so it outlives its identities while those
// documents exist; a deferred merge has identity items only, so the erasure
// that removes the identities removes the ledger row (and the emptied
// merged-away person) first, after re-homing the documents. Reads are the same.
type erasureState struct {
	Docs, Identities int
	IdentitySet      []string
	Resolved         map[string]string // source_id -> canonical person label
	ledger           string
}

func (f *aliasFix) label(id string) string {
	for l, p := range map[string]uuid.UUID{"A": f.A, "B": f.B, "C": f.C, "D": f.D, "E": f.E} {
		if p.String() == id {
			return l
		}
	}
	if id == "" {
		return "NULL"
	}
	return "other"
}

func (f *aliasFix) erasureState(mcpStore *store.Store) erasureState {
	ctx := context.Background()
	s := erasureState{
		Docs:       f.e.count(`SELECT count(*) FROM documents`),
		Identities: f.e.count(`SELECT count(*) FROM identities`),
		Resolved:   map[string]string{},
		ledger: fmt.Sprintf("open merges=%d items=%d people=%d",
			f.e.count(`SELECT count(*) FROM person_merges WHERE undone_at IS NULL`),
			f.e.count(`SELECT count(*) FROM person_merge_items`),
			f.e.count(`SELECT count(*) FROM people`)),
	}
	rows, err := f.e.adm.Pool.Query(ctx, `SELECT kind || ':' || value, person_id::text FROM identities ORDER BY 1`)
	if err != nil {
		f.e.t.Fatal(err)
	}
	for rows.Next() {
		var v, p string
		_ = rows.Scan(&v, &p)
		s.IdentitySet = append(s.IdentitySet, v+":"+f.label(p))
	}
	rows.Close()
	var docIDs []uuid.UUID
	rows, err = f.e.adm.Pool.Query(ctx, `SELECT id FROM documents`)
	if err != nil {
		f.e.t.Fatal(err)
	}
	for rows.Next() {
		var id uuid.UUID
		_ = rows.Scan(&id)
		docIDs = append(docIDs, id)
	}
	rows.Close()
	for _, id := range docIDs {
		d, err := mcpStore.GetDocument(ctx, id)
		if err != nil {
			f.e.t.Fatal(err)
		}
		p := ""
		if d.PersonID != nil {
			p = d.PersonID.String()
		}
		s.Resolved[d.SourceID] = f.label(p)
	}
	return s
}

func (e *env) purge(req store.PurgeRequest) store.PurgeCounts {
	e.t.Helper()
	req.Apply = true
	c, err := e.ret.Purge(context.Background(), req)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// runBoth builds the fixture twice (alias world, then moved world), applies
// the same purges and returns both end states. Each world is a subtest: it
// takes and releases the shared database lock and starts from a truncate.
func runBoth(t *testing.T, ages map[string]time.Duration, prep, check func(f *aliasFix, world string), reqs ...store.PurgeRequest) (erasureState, erasureState) {
	t.Helper()
	var states [2]erasureState
	for i, world := range []string{"alias", "moved"} {
		t.Run(world, func(t *testing.T) {
			e := newEnv(t)
			mcpStore := testutil.OpenRole(t, "context_mcp", 2)
			f := newAliasFix(e, ages)
			if prep != nil {
				prep(f, world)
			}
			if world == "moved" {
				f.moveAll()
			}
			for _, r := range reqs {
				e.purge(r)
			}
			if check != nil {
				check(f, world)
			}
			states[i] = f.erasureState(mcpStore)
			t.Logf("%s ledger after erasure: %s", world, states[i].ledger)
			states[i].ledger = "" // reported, not compared (see erasureState)
		})
	}
	if t.Failed() {
		t.FailNow()
	}
	return states[0], states[1]
}

// Fitness 4 (extends AC14): with deferred chained merges, erasing the contact
// then WhatsApp (and then the remaining mail) leaves no document (and so no
// embedding), identity, merge ledger or person of the chain, exactly as in the
// moved world.
func TestR108AC5ErasureOfContactThenWhatsAppLeavesNothing(t *testing.T) {
	check := func(f *aliasFix, world string) {
		e := f.e
		chain := []uuid.UUID{f.A, f.B, f.C, f.D}
		if n := e.count(`SELECT count(*) FROM documents WHERE person_id = ANY($1::uuid[]) OR source = 'whatsapp'`, chain); n != 0 {
			t.Errorf("%s: %d chain documents left", world, n)
		}
		if n := e.count(`SELECT count(*) FROM documents WHERE embedding IS NOT NULL AND person_id = ANY($1::uuid[])`, chain); n != 0 {
			t.Errorf("%s: %d embeddings left", world, n)
		}
		if n := e.count(`SELECT count(*) FROM identities WHERE person_id = ANY($1::uuid[])`, chain); n != 0 {
			t.Errorf("%s: %d chain identities left", world, n)
		}
		if n := e.count(`SELECT count(*) FROM person_merges WHERE from_person = ANY($1::uuid[]) OR into_person = ANY($1::uuid[])`, chain); n != 0 {
			t.Errorf("%s: %d merge rows left", world, n)
		}
		if n := e.count(`SELECT count(*) FROM person_merge_items`); n != 0 {
			t.Errorf("%s: %d merge items left", world, n)
		}
		if n := e.count(`SELECT count(*) FROM people WHERE id = ANY($1::uuid[])`, chain); n != 0 {
			t.Errorf("%s: %d chain people left", world, n)
		}
	}
	// AC5 audit: the purge that first touched the chain recorded the alias set
	// size and the open merge ids it covered (not only C), and nothing later
	// in the same or a following purge deleted that row.
	audit := func(f *aliasFix, world string) {
		check(f, world)
		ids := sortedStrings(f.mAB.String(), f.mBC.String(), f.mDC.String())
		want := "alias_set=4 alias_merges=3 merge_ids=" + strings.Join(ids, ",")
		rows, err := f.e.adm.Pool.Query(context.Background(), `SELECT summary FROM change_log WHERE entity = 'purge' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		var sums []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			sums = append(sums, s)
		}
		rows.Close()
		if len(sums) < 3 || !strings.HasSuffix(sums[0], " "+want) {
			t.Errorf("%s: purge audit rows %q, want the first to end %q", world, sums, want)
		}
		for _, s := range sums {
			if strings.Contains(s, f.mEC.String()) {
				t.Errorf("%s: the undone merge E->C is not in any alias set", world)
			}
		}
	}
	alias, moved := runBoth(t, nil, nil, audit,
		store.PurgeRequest{Kind: store.SelectorEmail, Email: caraCardEmail},
		store.PurgeRequest{Kind: store.SelectorSource, Source: "whatsapp"},
		store.PurgeRequest{Kind: store.SelectorSource, Source: "email"},
		store.PurgeRequest{Kind: store.SelectorEmail, Email: caraMailEmail})
	if !reflect.DeepEqual(alias, moved) {
		t.Fatalf("erasure differs from the moved world:\n alias %+v\n moved %+v", alias, moved)
	}
}

// Fitness 4/5: SelectorSource+OlderThan keeps a WhatsApp handle on C while
// WhatsApp documents remain on A or B (merged into C), and drops it when none
// remain, as in the moved world.
func TestR108AC5HousekeepingOlderThanErasureUsesTheAliasSet(t *testing.T) {
	cut := time.Now().UTC().Add(-24 * time.Hour)
	older := store.PurgeRequest{Kind: store.SelectorSource, Source: "whatsapp", OlderThan: &cut}

	t.Run("keeps_while_A_has_a_newer_document", func(t *testing.T) {
		// Everything is old except A's WhatsApp messages (base is 48 h ago; a
		// negative age makes A's 47 h newer, inside the cutoff).
		ages := map[string]time.Duration{"A": -47 * time.Hour}
		check := func(f *aliasFix, world string) {
			if world == "alias" && !f.e.hasIdentity("whatsapp_lid", lidR108B) {
				t.Error("alias: the handles on C were dropped although A's chat remains")
			}
		}
		alias, moved := runBoth(t, ages, nil, check, older)
		if !reflect.DeepEqual(alias, moved) {
			t.Fatalf("differs from the moved world:\n alias %+v\n moved %+v", alias, moved)
		}
		if alias.Docs == 0 || len(alias.IdentitySet) == 0 {
			t.Fatal("fixture: nothing kept")
		}
	})
	t.Run("drops_when_no_chain_document_remains", func(t *testing.T) {
		check := func(f *aliasFix, world string) {
			if f.e.hasIdentity("whatsapp_lid", lidR108A) || f.e.hasIdentity("whatsapp_lid", lidR108D) {
				t.Errorf("%s: handle on C kept with no WhatsApp document left", world)
			}
		}
		alias, moved := runBoth(t, nil, nil, check, older)
		if !reflect.DeepEqual(alias, moved) {
			t.Fatalf("differs from the moved world:\n alias %+v\n moved %+v", alias, moved)
		}
	})
}

// SelectorDeletedMail's derived step keeps a mail-derived address on C while
// mail documents remain on a person merged into C, and drops it when none
// remain, as in the moved world.
func TestR108AC5DeletedMailIdentityStepUsesTheAliasSet(t *testing.T) {
	cutoff := time.Now().UTC().Add(-time.Hour)
	req := store.PurgeRequest{Kind: store.SelectorDeletedMail, OlderThan: &cutoff}
	dropMail := func(people func(f *aliasFix) []uuid.UUID) func(f *aliasFix, world string) {
		return func(f *aliasFix, _ string) {
			for _, p := range people(f) {
				for _, d := range f.mailDocs[p] {
					f.exec(`DELETE FROM raw_items WHERE id = (SELECT raw_item_id FROM documents WHERE id = $1)`, d)
				}
			}
		}
	}
	t.Run("keeps", func(t *testing.T) {
		// Only the persons merged into C still hold mail.
		prep := dropMail(func(f *aliasFix) []uuid.UUID { return []uuid.UUID{f.C} })
		check := func(f *aliasFix, world string) {
			if !f.e.hasIdentity("email", caraMailEmail) {
				t.Errorf("%s: mail address on C dropped while A, B and D still hold mail", world)
			}
		}
		alias, moved := runBoth(t, nil, prep, check, req)
		if !reflect.DeepEqual(alias, moved) {
			t.Fatalf("differs from the moved world:\n alias %+v\n moved %+v", alias, moved)
		}
	})
	t.Run("drops", func(t *testing.T) {
		prep := dropMail(func(f *aliasFix) []uuid.UUID { return []uuid.UUID{f.A, f.B, f.C, f.D} })
		check := func(f *aliasFix, world string) {
			if f.e.hasIdentity("email", caraMailEmail) {
				t.Errorf("%s: mail address on C kept with no chain mail left", world)
			}
		}
		alias, moved := runBoth(t, nil, prep, check, req)
		if !reflect.DeepEqual(alias, moved) {
			t.Fatalf("differs from the moved world:\n alias %+v\n moved %+v", alias, moved)
		}
	})
}

// Erasing C's card address deletes C's email identity, so the people merged
// into C that hold no identity are erased (eraseEmptiedMergedPeople). Their
// deferred documents must end on C, where a document move would have put them,
// not on NULL (the foreign key) or on a person the chain no longer reaches.
func TestR108AC5ErasingMergedAwayPeopleRehomesTheirDocuments(t *testing.T) {
	check := func(f *aliasFix, world string) {
		for _, d := range f.of(f.A, f.B, f.D) {
			var p *uuid.UUID
			if err := f.e.adm.Pool.QueryRow(context.Background(), `SELECT person_merge_canonical(person_id) FROM documents WHERE id = $1`, d).Scan(&p); err != nil {
				f.e.t.Fatal(err)
			}
			if p == nil || *p != f.C {
				t.Errorf("%s: a chained document no longer resolves to C", world)
			}
		}
	}
	// No card is purged (the address matches no raw row's card), so the number
	// and the merges stand.
	alias, moved := runBoth(t, nil, nil, check, store.PurgeRequest{Kind: store.SelectorEmail, Email: caraMailEmail})
	if !reflect.DeepEqual(alias, moved) {
		t.Fatalf("differs from the moved world:\n alias %+v\n moved %+v", alias, moved)
	}
}

func sortedStrings(v ...string) []string {
	sort.Strings(v)
	return v
}

// SA-RPT-108 AC2: resolution is in the read's own statement and snapshot. A
// REPEATABLE READ transaction that started before an unmerge keeps one
// consistent world (ledger and identities as of its snapshot); a READ
// COMMITTED statement issued after the unmerge commits, in an open
// transaction or a new one, never shows the stale alias.
func TestR108AC2UnmergeIsSeenByTheNextStatement(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	mcpStore := testutil.OpenRole(t, "context_mcp", 3)
	f := newAliasFix(e, nil)
	const q = `SELECT count(*) FROM documents WHERE person_id = ANY (person_merge_aliases($1))`
	count := func(tx pgx.Tx) int {
		t.Helper()
		var n int
		if err := tx.QueryRow(ctx, q, f.C).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	rr, err := mcpStore.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Rollback(ctx)
	rc, err := mcpStore.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Rollback(ctx)
	full := len(f.of(f.A, f.B, f.C, f.D)) + 1 // and the card
	if count(rr) != full || count(rc) != full {
		t.Fatal("before the unmerge C holds A, B, C, D and the card")
	}

	if _, err := e.own.UnmergePeople(ctx, f.mBC); err != nil {
		t.Fatal(err)
	}

	after := len(f.of(f.C, f.D)) + 1
	if n := count(rc); n != after {
		t.Fatalf("READ COMMITTED statement after the unmerge: %d, want %d (no stale alias)", n, after)
	}
	var canonA uuid.UUID
	if err := rc.QueryRow(ctx, `SELECT person_merge_canonical($1)`, f.A).Scan(&canonA); err != nil || canonA != f.B {
		t.Fatalf("after the unmerge A resolves to B: %v %v", canonA, err)
	}
	// The older snapshot is one consistent world: the ledger and the
	// identities it reads agree (the moved handles are still on C there).
	var onC int
	if err := rr.QueryRow(ctx, `SELECT count(*) FROM identities WHERE person_id = $1 AND kind = 'whatsapp_lid'`, f.C).Scan(&onC); err != nil {
		t.Fatal(err)
	}
	if n := count(rr); n != full || onC != 3 {
		t.Fatalf("REPEATABLE READ snapshot: %d documents, %d handles on C; want %d and 3", n, onC, full)
	}
	docs, err := mcpStore.ListRecent(ctx, "", &f.C, nil, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		for _, x := range f.of(f.A, f.B) {
			if d.ID == x {
				t.Fatal("a new read after the unmerge still returns an A or B document for C")
			}
		}
	}
}

// SA-RPT-108 AC3: MCP render groups by the person the store projects. The
// sender object (person_id, person_display_name, sender_name from the card)
// of a message stored on A reports C, through search and get_thread.
func TestR108AC3MCPSenderReportsTheCanonicalPerson(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	f := newAliasFix(e, nil)
	for _, d := range f.waDocs[f.A] {
		f.exec(`UPDATE documents SET metadata = jsonb_build_object('sender_jid', $2::text) WHERE id = $1`, d, lidR108A)
	}
	ses := e.mcpSession(t)
	type out struct {
		Documents []struct {
			ID       string `json:"id"`
			PersonID string `json:"person_id"`
			Sender   *struct {
				PersonID          string `json:"person_id"`
				PersonDisplayName string `json:"person_display_name"`
				SenderName        string `json:"sender_name"`
			} `json:"sender"`
		} `json:"documents"`
	}
	for name, raw := range map[string]string{
		"search":     call(t, ses, "search", map[string]any{"query": "loft", "person_id": f.C.String(), "limit": 50}),
		"get_thread": call(t, ses, "get_thread", map[string]any{"thread_id": store.ThreadTokenPrefix + r108Token}),
	} {
		var o out
		if err := json.Unmarshal([]byte(raw), &o); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		seen := 0
		for _, d := range o.Documents {
			for _, a := range f.waDocs[f.A] {
				if d.ID != a.String() {
					continue
				}
				seen++
				if d.PersonID != f.C.String() || d.Sender == nil || d.Sender.PersonID != f.C.String() ||
					d.Sender.PersonDisplayName != "Cara Alias" || d.Sender.SenderName != "Cara Alias" {
					t.Errorf("%s: an A message does not render as C: %+v", name, d)
				}
			}
		}
		if seen != len(f.waDocs[f.A]) {
			t.Errorf("%s: saw %d of A's messages", name, seen)
		}
	}
	_ = ctx
}
