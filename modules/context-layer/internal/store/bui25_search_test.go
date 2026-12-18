package store_test

import (
	"context"
	"fmt"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-25 (Security Reviewer SA-RPT-114): the person-filtered search shape. Test names
// map to the AC ids (TestBUI25AC<id>...).

// bui25OldPersonSQL is the R108 search statement (da58774) with an id
// tie-break added to every ordering, so "the old exact ranking" is
// deterministic. It is the reference the new SQL must equal.
const bui25OldPersonSQL = `
	WITH al AS (
		SELECT person_merge_aliases($3::uuid) AS ids
	),
	fts AS (
		SELECT d.id,
		       row_number() OVER (ORDER BY ts_rank_cd(d.search_vector, websearch_to_tsquery('english', $1)) DESC, d.id) AS rnk
		FROM documents d
		WHERE $1 <> ''
		  AND d.search_vector @@ websearch_to_tsquery('english', $1)
		  AND ($9 OR d.deleted_at IS NULL)
		  AND ($2 = '' OR d.source = $2)
		  AND ($3::uuid IS NULL OR d.person_id = ANY ((SELECT ids FROM al)::uuid[]))
		  AND ($4::timestamptz IS NULL OR d.occurred_at >= $4)
		  AND ($5::timestamptz IS NULL OR d.occurred_at <= $5)
		ORDER BY 2
		LIMIT 50
	),
	sem AS (
		SELECT d.id,
		       row_number() OVER (ORDER BY d.embedding <=> $6::vector, d.id) AS rnk
		FROM documents d
		WHERE $8
		  AND d.embedding IS NOT NULL
		  AND ($9 OR d.deleted_at IS NULL)
		  AND ($2 = '' OR d.source = $2)
		  AND ($3::uuid IS NULL OR d.person_id = ANY ((SELECT ids FROM al)::uuid[]))
		  AND ($4::timestamptz IS NULL OR d.occurred_at >= $4)
		  AND ($5::timestamptz IS NULL OR d.occurred_at <= $5)
		ORDER BY d.embedding <=> $6::vector, d.id
		LIMIT 50
	),
	fused AS (
		SELECT id, sum(score) AS score
		FROM (
			SELECT id, 1.0 / (60 + rnk) AS score FROM fts
			UNION ALL
			SELECT id, 1.0 / (60 + rnk) AS score FROM sem
		) parts
		GROUP BY id
	)
	SELECT d.id, f.score
	FROM fused f
	JOIN documents d ON d.id = f.id
	ORDER BY f.score DESC, d.occurred_at DESC, d.id
	LIMIT $7
`

const bui25Dim = 768

var bui25Words = []string{"loft", "project", "hotel", "refund", "points", "garden", "invoice", "dinner", "train", "budget", "roof", "meeting"}

type bui25Doc struct {
	source   string
	person   *uuid.UUID
	text     string
	occurred time.Time
	vec      []float32
	deleted  bool
}

func bui25Vec(rng *rand.Rand, base []float32, noise float32) []float32 {
	v := make([]float32, bui25Dim)
	for i := range v {
		b := float32(0)
		if base != nil {
			b = base[i]
		}
		v[i] = b + noise*(rng.Float32()*2-1)
	}
	return v
}

func bui25Text(rng *rand.Rand, n int) string {
	w := make([]string, n)
	for i := range w {
		w[i] = bui25Words[rng.Intn(len(bui25Words))]
	}
	return strings.Join(w, " ")
}

// bui25Insert lands docs (raw item plus document) in batches.
func bui25Insert(t *testing.T, st *store.Store, docs []bui25Doc, tag string) {
	t.Helper()
	ctx := context.Background()
	for start := 0; start < len(docs); start += 500 {
		end := min(start+500, len(docs))
		b := &pgx.Batch{}
		for i := start; i < end; i++ {
			d := docs[i]
			var vec any
			if d.vec != nil {
				vec = pgvector.NewVector(d.vec).String()
			}
			var del *time.Time
			if d.deleted {
				tm := d.occurred.Add(time.Hour)
				del = &tm
			}
			sid := fmt.Sprintf("%s-%d", tag, i)
			b.Queue(`WITH r AS (
				INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
				VALUES ($1, $2, '{}', 'h', now(), 'done') RETURNING id)
				INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, person_id, embedding, deleted_at)
				SELECT r.id, $1, $2, 'message', $3, $4, $5, $6, $7::vector, $8 FROM r`,
				d.source, sid, d.text[:min(len(d.text), 12)], d.text, d.occurred, d.person, vec, del)
		}
		if err := st.Pool.SendBatch(ctx, b).Close(); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
}

type bui25Fixture struct {
	chain     []uuid.UUID // chain[0] is canonical; chain[i] merged into chain[i-1]
	unrelated uuid.UUID
	query     []float32
	t0        time.Time
}

// bui25Seed builds a 6-person, 5-deep merge chain whose root holds the
// largest synthetic person, an unrelated person whose vectors sit on top of
// the query vector, and filler people. Some vectors are exact duplicates so
// the id tie-break matters.
func bui25Seed(t *testing.T, st *store.Store, rootDocs int) bui25Fixture {
	t.Helper()
	d := r108DB{t: t, st: st}
	rng := rand.New(rand.NewSource(25))
	ppl := d.people(6 + 1 + 10)
	f := bui25Fixture{chain: ppl[:6], unrelated: ppl[6], t0: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
	at := time.Now().Add(-time.Hour)
	for i := 1; i < 6; i++ {
		d.merge(f.chain[i], f.chain[i-1], at.Add(time.Duration(i)*time.Minute))
	}
	center := bui25Vec(rng, nil, 1)
	f.query = bui25Vec(rng, center, 0.05)
	sources := []string{"email", "whatsapp", "calendar"}
	var docs []bui25Doc
	var dup []float32
	add := func(p uuid.UUID, n int, near bool) {
		for i := 0; i < n; i++ {
			pp := p
			doc := bui25Doc{
				source:   sources[rng.Intn(len(sources))],
				person:   &pp,
				text:     bui25Text(rng, 6),
				occurred: f.t0.Add(time.Duration(rng.Intn(730*24)) * time.Hour),
				deleted:  rng.Intn(10) == 0,
			}
			switch r := rng.Intn(20); {
			case r < 3: // no embedding
			case r < 5 && dup != nil: // exact duplicate vector: a distance tie
				doc.vec = dup
			default:
				noise := float32(0.6)
				if near {
					noise = 0.001
				}
				doc.vec = bui25Vec(rng, center, noise)
				if dup == nil {
					dup = doc.vec
				}
			}
			docs = append(docs, doc)
		}
	}
	add(f.chain[0], rootDocs, false)
	for _, p := range f.chain[1:] {
		add(p, 60, false)
	}
	add(f.unrelated, 200, true)
	for _, p := range ppl[7:] {
		add(p, 40, false)
	}
	bui25Insert(t, st, docs, "q")
	if _, err := st.Pool.Exec(context.Background(), `ANALYZE documents`); err != nil {
		t.Fatal(err)
	}
	return f
}

type bui25Hit struct {
	id    uuid.UUID
	score float64
}

func bui25Old(t *testing.T, st *store.Store, q store.SearchQuery, includeDeleted bool) []bui25Hit {
	t.Helper()
	ctx := context.Background()
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Exact reference: no HNSW (approximate) path for the old statement.
	if _, err := tx.Exec(ctx, `SET LOCAL enable_indexscan = off`); err != nil {
		t.Fatal(err)
	}
	var vec any
	if len(q.Vector) > 0 {
		vec = pgvector.NewVector(q.Vector).String()
	}
	limit := q.Limit
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := tx.Query(ctx, bui25OldPersonSQL, q.Text, q.Source, q.PersonID, q.Since, q.Until, vec, limit, len(q.Vector) > 0, includeDeleted)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []bui25Hit
	for rows.Next() {
		var h bui25Hit
		if err := rows.Scan(&h.id, &h.score); err != nil {
			t.Fatal(err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBUI25ACQ2PersonSearchEqualsOldExactRanking(t *testing.T) {
	st := testutil.Store(t)
	f := bui25Seed(t, st, 1200)
	ctx := context.Background()
	mid := f.t0.Add(365 * 24 * time.Hour)
	type filt struct {
		name         string
		source       string
		since, until *time.Time
	}
	filters := []filt{{name: "none"}, {name: "source", source: "whatsapp"}, {name: "since", since: &mid}, {name: "until", until: &mid}}
	shapes := []struct {
		name string
		text string
		vec  bool
	}{{"text", "loft project", false}, {"vector", "", true}, {"text+vector", "refund", true}}
	persons := map[string]uuid.UUID{"root(largest)": f.chain[0], "mid-chain": f.chain[3], "leaf": f.chain[5], "unrelated": f.unrelated}
	checked, nonEmpty := 0, 0
	for pname, p := range persons {
		for _, sh := range shapes {
			for _, fl := range filters {
				for _, del := range []bool{false, true} {
					for _, limit := range []int{50, 20} {
						pid := p
						q := store.SearchQuery{Text: sh.text, Source: fl.source, PersonID: &pid, Since: fl.since, Until: fl.until, Limit: limit}
						if sh.vec {
							q.Vector = f.query
						}
						want := bui25Old(t, st, q, del)
						var got []store.Document
						var err error
						if del {
							got, err = st.LegalHoldSearch(ctx, q)
						} else {
							got, err = st.Search(ctx, q)
						}
						if err != nil {
							t.Fatalf("%s/%s/%s/del=%v: %v", pname, sh.name, fl.name, del, err)
						}
						name := fmt.Sprintf("%s/%s/%s/del=%v/limit=%d", pname, sh.name, fl.name, del, limit)
						if len(got) != len(want) {
							t.Fatalf("%s: new returned %d rows, old %d", name, len(got), len(want))
						}
						for i := range want {
							if got[i].ID != want[i].id || got[i].Score != want[i].score {
								t.Fatalf("%s: row %d differs: new %s %.6f, old %s %.6f", name, i, got[i].ID, got[i].Score, want[i].id, want[i].score)
							}
						}
						checked++
						if len(want) > 0 {
							nonEmpty++
						}
					}
				}
			}
		}
	}
	if nonEmpty < checked/2 {
		t.Fatalf("fixture too thin: %d of %d cases returned rows", nonEmpty, checked)
	}
	t.Logf("AC-Q2: %d cases identical (%d non-empty)", checked, nonEmpty)
}

func TestBUI25ACQ3UnrelatedNearIdenticalPersonNeverAppears(t *testing.T) {
	st := testutil.Store(t)
	f := bui25Seed(t, st, 300)
	ctx := context.Background()
	// chain[1..5] are merged away (empty alias set); chain[0] resolves all six.
	var filler uuid.UUID
	if err := st.Pool.QueryRow(ctx, `SELECT person_id FROM documents WHERE person_id <> ALL($1::uuid[]) AND person_id <> $2 LIMIT 1`, f.chain, f.unrelated).Scan(&filler); err != nil {
		t.Fatal(err)
	}
	for _, p := range []uuid.UUID{f.chain[0], filler} {
		aliases, err := st.PersonAliases(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		in := map[uuid.UUID]bool{}
		for _, a := range aliases {
			in[a] = true
		}
		for _, text := range []string{"", "loft"} {
			pid := p
			docs, err := st.Search(ctx, store.SearchQuery{Text: text, PersonID: &pid, Vector: f.query, Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if len(docs) == 0 {
				t.Fatalf("person %s: no results", p)
			}
			for _, d := range docs {
				var stored *uuid.UUID
				if err := st.Pool.QueryRow(ctx, `SELECT person_id FROM documents WHERE id = $1`, d.ID).Scan(&stored); err != nil {
					t.Fatal(err)
				}
				if stored == nil || !in[*stored] {
					t.Fatalf("person %s: document %s stored on %v, not in person_merge_aliases", p, d.ID, stored)
				}
				if *stored == f.unrelated {
					t.Fatalf("unrelated person leaked into a person-filtered search")
				}
			}
		}
	}
	// Sanity: without the filter the unrelated person's near-identical
	// vectors do rank first, so the negative test is meaningful.
	docs, err := st.Search(ctx, store.SearchQuery{Vector: f.query, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	var top *uuid.UUID
	if len(docs) > 0 {
		_ = st.Pool.QueryRow(ctx, `SELECT person_id FROM documents WHERE id = $1`, docs[0].ID).Scan(&top)
	}
	if top == nil || *top != f.unrelated {
		t.Fatalf("fixture: the unrelated person should top an unfiltered search")
	}
}

var bui25VecLit = regexp.MustCompile(`'\[[-0-9.,e]+\]'::vector`)

var bui25Buffers = regexp.MustCompile(`Buffers: shared(?: hit=(\d+))?(?: read=(\d+))?`)

// bui25Explain runs `sql` six times as a named prepared statement on one
// connection (so the plan cache has decided), then EXPLAIN (ANALYZE, BUFFERS)
// EXECUTE of it, inside one transaction with the given settings.
func bui25Explain(t *testing.T, conn *pgx.Conn, name, sql, settings string, args []any) (string, int) {
	t.Helper()
	ctx := context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if settings != "" {
		if _, err := tx.Exec(ctx, settings); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, "PREPARE "+name+" AS "+sql); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	lits := make([]string, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case nil:
			lits[i] = "NULL"
		case string:
			lits[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
		case bool:
			lits[i] = strconv.FormatBool(v)
		case int:
			lits[i] = strconv.Itoa(v)
		default:
			t.Fatalf("arg %T", a)
		}
	}
	exec := "EXECUTE " + name + "(" + strings.Join(lits, ", ") + ")"
	for i := 0; i < 6; i++ {
		if _, err := tx.Exec(ctx, exec); err != nil {
			t.Fatalf("execute %d: %v", i, err)
		}
	}
	rows, err := tx.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+exec)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	rows.Close()
	if _, err := tx.Exec(ctx, "DEALLOCATE "+name); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	total := -1
	for _, l := range lines {
		if m := bui25Buffers.FindStringSubmatch(l); m != nil {
			h, _ := strconv.Atoi(m[1])
			r, _ := strconv.Atoi(m[2])
			total = h + r
			break // the first Buffers line is the top node's total
		}
	}
	if total < 0 {
		t.Fatalf("no Buffers line in plan:\n%s", plan)
	}
	return plan, total
}

func TestBUI25ACQ4PersonPlanUsesPersonIndexAndFewerBuffers(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	d := r108DB{t: t, st: st}
	rng := rand.New(rand.NewSource(114))
	ppl := d.people(6 + 1 + 400)
	chain := ppl[:6]
	at := time.Now().Add(-time.Hour)
	for i := 1; i < 6; i++ {
		d.merge(chain[i], chain[i-1], at.Add(time.Duration(i)*time.Minute))
	}
	large := ppl[6]
	center := bui25Vec(rng, nil, 1)
	query := bui25Vec(rng, center, 0.05)
	t0 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	var docs []bui25Doc
	add := func(p uuid.UUID, n int, embedded bool) {
		for i := 0; i < n; i++ {
			pp := p
			doc := bui25Doc{source: "email", person: &pp, text: bui25Text(rng, 6), occurred: t0.Add(time.Duration(rng.Intn(700*24)) * time.Hour)}
			if embedded {
				doc.vec = bui25Vec(rng, center, 0.6)
			}
			docs = append(docs, doc)
		}
	}
	for _, p := range chain {
		add(p, 30, true) // the 5-deep chain: 180 embedded documents
	}
	add(large, 1000, true) // the largest synthetic person
	bui25Insert(t, st, docs, "e")
	// Filler: 150,000 documents on 400 other people, bodies of realistic
	// size, embeddings NULL (an HNSW insert costs ~3 ms per row locally; the
	// seq scan the old plan does reads every heap page either way).
	if _, err := st.Pool.Exec(ctx, `
		WITH r AS (
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			SELECT 'email', 'fill-' || g, '{}', 'h', now(), 'done' FROM generate_series(1, 150000) g
			RETURNING id, source_id)
		INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, person_id)
		SELECT r.id, 'email', r.source_id, 'message', 'filler',
		       repeat('garden budget invoice meeting train ', 16),
		       $1::timestamptz + (random() * interval '700 days'),
		       ($2::uuid[])[1 + (abs(hashtext(r.source_id)) % 400)]
		FROM r`, t0, ppl[7:]); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `VACUUM ANALYZE documents`); err != nil {
		t.Fatal(err)
	}
	conn, err := st.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	vec := pgvector.NewVector(query).String()
	var report strings.Builder
	for _, c := range []struct {
		label  string
		person uuid.UUID
		assert bool
	}{{"5-deep chain (180 docs)", chain[0], true}, {"largest synthetic person (1000 docs)", large, false}} {
		args := []any{"loft project", "", c.person.String(), nil, nil, vec, 20, true, false}
		newPlan, newBuf := bui25Explain(t, conn.Conn(), "bui25_new", store.SearchByPersonSQL,
			store.SearchTxSettingsSQL, args)
		oldGeneric, oldGenBuf := bui25Explain(t, conn.Conn(), "bui25_old_generic", bui25OldPersonSQL,
			`SET LOCAL plan_cache_mode = force_generic_plan`, args)
		oldAuto, oldAutoBuf := bui25Explain(t, conn.Conn(), "bui25_old_auto", bui25OldPersonSQL, "", args)
		newPlan, oldGeneric, oldAuto = bui25VecLit.ReplaceAllString(newPlan, "'[768 dims]'::vector"),
			bui25VecLit.ReplaceAllString(oldGeneric, "'[768 dims]'::vector"), bui25VecLit.ReplaceAllString(oldAuto, "'[768 dims]'::vector")
		fmt.Fprintf(&report, "==== %s: NEW person SQL (force_custom_plan, after 6 executions) buffers=%d\n%s\n\n", c.label, newBuf, newPlan)
		fmt.Fprintf(&report, "==== %s: OLD person SQL, generic plan (the outage plan) buffers=%d\n%s\n\n", c.label, oldGenBuf, oldGeneric)
		fmt.Fprintf(&report, "==== %s: OLD person SQL, plan_cache_mode auto after 6 executions buffers=%d\n%s\n\n", c.label, oldAutoBuf, oldAuto)
		if strings.Contains(newPlan, "Seq Scan on documents") {
			t.Errorf("%s: new plan seq-scans documents:\n%s", c.label, newPlan)
		}
		if !strings.Contains(newPlan, "documents_person_idx") {
			t.Errorf("%s: new plan does not use documents_person_idx:\n%s", c.label, newPlan)
		}
		if strings.Contains(newPlan, "documents_embedding_idx") {
			t.Errorf("%s: new plan uses the HNSW index (post-filter would drop matches):\n%s", c.label, newPlan)
		}
		if c.assert && newBuf*10 >= oldGenBuf {
			t.Errorf("%s: buffers new=%d, old generic=%d: want more than 10x fewer", c.label, newBuf, oldGenBuf)
		}
		t.Logf("AC-Q4 %s: buffers new=%d old(generic)=%d old(auto)=%d", c.label, newBuf, oldGenBuf, oldAutoBuf)
	}
	t.Logf("BUI25-EXPLAIN-BEGIN\n%sBUI25-EXPLAIN-END", report.String())
}
