package store_test

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Round 108, migration 057: the merge alias functions. Test names map 1:1 to
// Security Reviewer SA-RPT-108 r108-c acceptance criteria (TestR108AC<n>...).

type r108DB struct {
	t  *testing.T
	st *store.Store
}

func (d r108DB) id(q string, args ...any) uuid.UUID {
	d.t.Helper()
	var id uuid.UUID
	if err := d.st.Pool.QueryRow(context.Background(), q, args...).Scan(&id); err != nil {
		d.t.Fatalf("fixture: %v", err)
	}
	return id
}

func (d r108DB) people(n int) []uuid.UUID {
	d.t.Helper()
	var out []uuid.UUID
	rows, err := d.st.Pool.Query(context.Background(),
		`INSERT INTO people (display_name) SELECT 'Alias Person' FROM generate_series(1, $1) RETURNING id`, n)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

func (d r108DB) merge(from, into uuid.UUID, at time.Time) uuid.UUID {
	d.t.Helper()
	return d.id(`INSERT INTO person_merges (from_person, into_person, reason, origin, created_at)
		VALUES ($1, $2, 'phone_match_docs_deferred', 'ingest', $3) RETURNING id`, from, into, at)
}

func (d r108DB) undo(m uuid.UUID) {
	d.t.Helper()
	if _, err := d.st.Pool.Exec(context.Background(), `UPDATE person_merges SET undone_at = now(), undone_by = 'owner' WHERE id = $1`, m); err != nil {
		d.t.Fatal(err)
	}
}

func (d r108DB) canonE(p *uuid.UUID) (*uuid.UUID, error) {
	var out *uuid.UUID
	err := d.st.Pool.QueryRow(context.Background(), `SELECT person_merge_canonical($1)`, p).Scan(&out)
	return out, err
}

func (d r108DB) canon(p uuid.UUID) uuid.UUID {
	d.t.Helper()
	out, err := d.canonE(&p)
	if err != nil || out == nil {
		d.t.Fatalf("canonical: %v %v", out, err)
	}
	return *out
}

func (d r108DB) aliasesE(p *uuid.UUID) ([]string, error) {
	var out []uuid.UUID
	err := d.st.Pool.QueryRow(context.Background(), `SELECT person_merge_aliases($1)`, p).Scan(&out)
	return sortedIDs(out), err
}

func (d r108DB) aliases(p uuid.UUID) []string {
	d.t.Helper()
	out, err := d.aliasesE(&p)
	if err != nil {
		d.t.Fatalf("aliases: %v", err)
	}
	return out
}

func sortedIDs(ids []uuid.UUID) []string {
	out := []string{}
	for _, id := range ids {
		out = append(out, id.String())
	}
	sort.Strings(out)
	return out
}

func same(a []string, b ...uuid.UUID) bool {
	return strings.Join(a, ",") == strings.Join(sortedIDs(b), ",")
}

// AC1: chained merges, a second parent, an undone merge, two open outgoing
// edges (by created_at and by id), cycles (with and without a tail).
func TestR108AC1ClosureFixtures(t *testing.T) {
	ctx := context.Background()
	d := r108DB{t, testutil.Store(t)}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	if c, err := d.canonE(nil); err != nil || c != nil {
		t.Fatal("NULL must give NULL")
	}
	if a, err := d.aliasesE(nil); err != nil || len(a) != 0 {
		t.Fatal("NULL must give the empty set")
	}
	p := d.people(5)
	a, b, c, dd, e := p[0], p[1], p[2], p[3], p[4]
	if d.canon(a) != a || !same(d.aliases(a), a) {
		t.Fatal("an unmerged person is its own canonical and its only alias")
	}

	d.merge(a, b, base)
	d.merge(b, c, base.Add(time.Minute))
	d.merge(dd, c, base.Add(2*time.Minute))
	d.undo(d.merge(e, c, base.Add(3*time.Minute)))
	for _, q := range []uuid.UUID{a, b, c, dd} {
		if d.canon(q) != c {
			t.Fatal("chain A->B->C and D->C must resolve to C")
		}
	}
	if d.canon(e) != e || !same(d.aliases(e), e) {
		t.Fatal("an undone merge is ignored")
	}
	if !same(d.aliases(c), a, b, c, dd) {
		t.Fatalf("aliases(C) = %v, want A, B, C, D (not E)", d.aliases(c))
	}
	if len(d.aliases(a)) != 0 || len(d.aliases(b)) != 0 || len(d.aliases(dd)) != 0 {
		t.Fatal("a merged-away person holds nothing in the moved world")
	}

	// Two open outgoing merges from one person: the earliest created_at wins,
	// and aliases agrees with canonical.
	m := d.people(3)
	x, y, z := m[0], m[1], m[2]
	d.merge(x, z, base.Add(5*time.Minute))
	d.merge(x, y, base.Add(4*time.Minute))
	if d.canon(x) != y || !same(d.aliases(z), z) || !same(d.aliases(y), x, y) {
		t.Fatal("the earliest open merge must win")
	}
	// Same created_at: the smallest merge id wins.
	m = d.people(3)
	x, y, z = m[0], m[1], m[2]
	at := base.Add(6 * time.Minute)
	m1, m2 := d.merge(x, y, at), d.merge(x, z, at)
	want := y
	if m2.String() < m1.String() {
		want = z
	}
	if d.canon(x) != want || !same(d.aliases(want), x, want) {
		t.Fatal("a created_at tie must go to the smallest merge id")
	}

	// A cycle A->B (earlier), B->A: canonical is the into_person of the
	// earliest edge in the cycle (B), for both, on every call.
	cyc := d.people(3)
	d.merge(cyc[0], cyc[1], base.Add(7*time.Minute))
	d.merge(cyc[1], cyc[0], base.Add(8*time.Minute))
	for i := 0; i < 3; i++ {
		if d.canon(cyc[0]) != cyc[1] || d.canon(cyc[1]) != cyc[1] {
			t.Fatal("cycle: canonical must be B for A and B")
		}
	}
	if !same(d.aliases(cyc[1]), cyc[0], cyc[1]) || len(d.aliases(cyc[0])) != 0 {
		t.Fatalf("cycle: aliases(B) = %v, aliases(A) = %v", d.aliases(cyc[1]), d.aliases(cyc[0]))
	}
	// A tail into the cycle lands on the same canonical person.
	d.merge(cyc[2], cyc[0], base.Add(9*time.Minute))
	if d.canon(cyc[2]) != cyc[1] || !same(d.aliases(cyc[1]), cyc...) {
		t.Fatal("cycle: a tail entering the cycle resolves to the cycle's canonical")
	}
	// The cycle rule is independent of where the walk enters: a 3-cycle whose
	// earliest edge is in the middle.
	tri := d.people(3)
	d.merge(tri[0], tri[1], base.Add(12*time.Minute))
	d.merge(tri[1], tri[2], base.Add(10*time.Minute)) // earliest: canonical is tri[2]
	d.merge(tri[2], tri[0], base.Add(11*time.Minute))
	for _, q := range tri {
		if d.canon(q) != tri[2] {
			t.Fatal("3-cycle: canonical is the into_person of the earliest edge")
		}
	}
	if !same(d.aliases(tri[2]), tri...) {
		t.Fatal("3-cycle: every member is an alias of the canonical member")
	}
	_ = ctx
}

// AC3: Store.PersonAliases is the SQL function.
func TestR108AC3PersonAliasesEqualsTheSQLFunction(t *testing.T) {
	ctx := context.Background()
	d := r108DB{t, testutil.Store(t)}
	base := time.Now().UTC().Add(-time.Hour)
	p := d.people(4)
	d.merge(p[0], p[1], base)
	d.merge(p[1], p[2], base.Add(time.Minute))
	for _, q := range p {
		got, err := d.st.PersonAliases(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(sortedIDs(got), ",") != strings.Join(d.aliases(q), ",") {
			t.Fatalf("PersonAliases(%d) = %v, SQL = %v", len(got), sortedIDs(got), d.aliases(q))
		}
	}
	if got, _ := d.st.PersonAliases(ctx, p[2]); len(got) != 3 {
		t.Fatal("PersonAliases(C) must be A, B, C")
	}
}

// refEdge and refCanon are an independent Go model of the 057 rule.
type refEdge struct {
	id         uuid.UUID
	from, into int
	at         time.Time
	undone     bool
}

func refBest(edges []refEdge, x int) (refEdge, bool) {
	var best refEdge
	ok := false
	for _, e := range edges {
		if e.undone || e.from != x {
			continue
		}
		if !ok || e.at.Before(best.at) || (e.at.Equal(best.at) && e.id.String() < best.id.String()) {
			best, ok = e, true
		}
	}
	return best, ok
}

func refCanon(edges []refEdge, x int) int {
	walk := []int{x}
	pos := map[int]int{x: 0}
	cur := x
	for {
		e, ok := refBest(edges, cur)
		if !ok {
			return cur
		}
		if i, seen := pos[e.into]; seen {
			var min refEdge
			for j, m := range walk[i:] {
				be, _ := refBest(edges, m)
				if j == 0 || be.at.Before(min.at) || (be.at.Equal(min.at) && be.id.String() < min.id.String()) {
					min = be
				}
			}
			return min.into
		}
		pos[e.into] = len(walk)
		walk = append(walk, e.into)
		cur = e.into
	}
}

// AC1 property: over generated graphs (chains, cycles, several open outgoing
// edges, ties, undone edges) the SQL equals the Go model, and every person
// lands in exactly one alias set, aliases(canonical(x)).
func TestR108AC1EveryPersonIsInExactlyOneAliasSet(t *testing.T) {
	d := r108DB{t, testutil.Store(t)}
	base := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	type shape struct {
		name  string
		n     int
		edges [][3]int // from, into, minute
		undo  []int    // edge indexes undone
	}
	shapes := []shape{
		{"chain", 5, [][3]int{{0, 1, 0}, {1, 2, 1}, {2, 3, 2}, {3, 4, 3}}, nil},
		{"two_parents", 4, [][3]int{{0, 2, 0}, {1, 2, 1}, {2, 3, 2}}, nil},
		{"cycle3_tail", 5, [][3]int{{0, 1, 5}, {1, 2, 3}, {2, 0, 4}, {3, 0, 1}, {4, 3, 2}}, nil},
		{"multi_out_into_cycle", 4, [][3]int{{0, 1, 0}, {1, 0, 1}, {2, 0, 2}, {2, 3, 1}, {3, 1, 3}}, nil},
		{"undone_breaks_chain", 4, [][3]int{{0, 1, 0}, {1, 2, 1}, {2, 3, 2}}, []int{1}},
		{"undone_breaks_cycle", 3, [][3]int{{0, 1, 0}, {1, 2, 1}, {2, 0, 2}}, []int{2}},
	}
	rng := rand.New(rand.NewSource(108))
	for g := 0; g < 40; g++ {
		n := 4 + rng.Intn(8)
		s := shape{name: fmt.Sprintf("random_%02d", g), n: n}
		seen := map[[2]int]bool{}
		for k := rng.Intn(2 * n); k > 0; k-- {
			f, i := rng.Intn(n), rng.Intn(n)
			if f == i || seen[[2]int{f, i}] {
				continue
			}
			seen[[2]int{f, i}] = true
			s.edges = append(s.edges, [3]int{f, i, rng.Intn(4)}) // few minutes: many ties
			if rng.Intn(4) == 0 {
				s.undo = append(s.undo, len(s.edges)-1)
			}
		}
		shapes = append(shapes, s)
	}
	for _, s := range shapes {
		p := d.people(s.n)
		var edges []refEdge
		for _, e := range s.edges {
			at := base.Add(time.Duration(e[2]) * time.Minute)
			edges = append(edges, refEdge{id: d.merge(p[e[0]], p[e[1]], at), from: e[0], into: e[1], at: at})
		}
		for _, u := range s.undo {
			edges[u].undone = true
			d.undo(edges[u].id)
		}
		in := map[int]int{}
		for x := 0; x < s.n; x++ {
			want := refCanon(edges, x)
			if got := d.canon(p[x]); got != p[want] {
				t.Fatalf("%s: canonical(%d) = %v, model says %d", s.name, x, got, want)
			}
			var wantAliases []uuid.UUID
			for y := 0; y < s.n; y++ {
				if refCanon(edges, y) == x {
					wantAliases = append(wantAliases, p[y])
				}
			}
			got := d.aliases(p[x])
			if !same(got, wantAliases...) {
				t.Fatalf("%s: aliases(%d) = %v, model %v", s.name, x, got, sortedIDs(wantAliases))
			}
			if (len(got) > 0) != (refCanon(edges, x) == x) {
				t.Fatalf("%s: aliases(%d) non-empty iff %d is canonical", s.name, x, x)
			}
			for _, a := range got {
				for y := range p {
					if p[y].String() == a {
						in[y]++
						if refCanon(edges, y) != x {
							t.Fatalf("%s: %d is in aliases(%d) but canonical is elsewhere", s.name, y, x)
						}
					}
				}
			}
		}
		for x := 0; x < s.n; x++ {
			if in[x] != 1 {
				t.Fatalf("%s: person %d is in %d alias sets, want exactly 1", s.name, x, in[x])
			}
		}
	}
}

// r108Card is a contacts person holding a phone number on a named card.
func r108Card(d r108DB, phone, title string) (person, phoneID uuid.UUID) {
	person = d.people(1)[0]
	phoneID = d.id(`INSERT INTO identities (person_id, kind, value, source) VALUES ($1, 'phone', $2, 'contacts') RETURNING id`, person, phone)
	raw := d.id(`INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('contacts', $1, '{}'::jsonb, $1, now(), 'done') RETURNING id`, "card-"+phone)
	d.id(`INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, person_id, metadata)
		VALUES ($1, 'contacts', $2, 'contact', $3, '', now(), $4, jsonb_build_object('phones', jsonb_build_array($5::text))) RETURNING id`,
		raw, "card-"+phone, title, person, phone)
	return person, phoneID
}

// r108WAPerson is a WhatsApp-only person with one LID and one document.
func r108WAPerson(d r108DB, lid string) uuid.UUID {
	w := d.people(1)[0]
	d.id(`INSERT INTO identities (person_id, kind, value, source) VALUES ($1, 'whatsapp_lid', $2, 'whatsapp') RETURNING id`, w, lid)
	raw := d.id(`INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('whatsapp', $1, '{}'::jsonb, $1, now(), 'done') RETURNING id`, "chat/"+lid)
	d.id(`INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, person_id)
		VALUES ($1, 'whatsapp', $2, 'message', 'm', 'hello', now(), $3) RETURNING id`, raw, "chat/"+lid, w)
	return w
}

// AC1 concurrency: two transactions run the real merge step (tryMerge) for
// the same WhatsApp-only person onto two different contacts persons. The
// identity FOR UPDATE serialises them: exactly one merges, the other is
// refused, and the source has exactly one open outgoing edge, so the rule
// never has an ambiguity to resolve. No document moves (limit 0).
func TestR108AC1ConcurrentMergesOfOneSourceSerialise(t *testing.T) {
	ctx := context.Background()
	d := r108DB{t, testutil.Store(t)}
	if store.MergeDocMoveLimit != 0 {
		t.Fatal("MergeDocMoveLimit must default to 0")
	}
	for round := 0; round < 6; round++ {
		lid := fmt.Sprintf("1000000001%04d@lid", round)
		w := r108WAPerson(d, lid)
		c1, ph1 := r108Card(d, fmt.Sprintf("+4477009%05d", 2*round), "Card One")
		c2, ph2 := r108Card(d, fmt.Sprintf("+4477009%05d", 2*round+1), "Card Two")
		targets := []struct {
			into, phoneID uuid.UUID
			phone         string
		}{{c1, ph1, fmt.Sprintf("+4477009%05d", 2*round)}, {c2, ph2, fmt.Sprintf("+4477009%05d", 2*round+1)}}

		results := make([]store.JoinResult, 2)
		errs := make([]error, 2)
		first := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(first) }) }
		var wg sync.WaitGroup
		for i := range targets {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i == 0 {
					defer release()
				}
				if round%2 == 0 && i == 1 {
					<-first // even rounds: the second starts while the first holds the lock
				}
				tx, err := d.st.Pool.BeginTx(ctx, pgx.TxOptions{})
				if err != nil {
					errs[i] = err
					return
				}
				defer tx.Rollback(ctx)
				results[i], errs[i] = store.TryMergeForTest(ctx, tx, w, targets[i].into, targets[i].phoneID, targets[i].phone)
				if round%2 == 0 && i == 0 {
					release()
					time.Sleep(150 * time.Millisecond)
				}
				if errs[i] == nil {
					errs[i] = tx.Commit(ctx)
				}
			}(i)
		}
		wg.Wait()
		merged := -1
		for i := range results {
			if errs[i] != nil {
				t.Fatalf("round %d merge %d: %v", round, i, errs[i])
			}
			if results[i].Outcome == store.OutcomeMerged {
				if merged >= 0 {
					t.Fatalf("round %d: both merges succeeded", round)
				}
				merged = i
			} else if results[i].Outcome != store.OutcomeRefused {
				t.Fatalf("round %d: unexpected outcome %+v", round, results[i])
			}
		}
		if merged < 0 {
			t.Fatalf("round %d: neither merge succeeded: %+v", round, results)
		}
		var open int
		if err := d.st.Pool.QueryRow(ctx, `SELECT count(*) FROM person_merges WHERE from_person = $1 AND undone_at IS NULL`, w).Scan(&open); err != nil {
			t.Fatal(err)
		}
		if open != 1 {
			t.Fatalf("round %d: %d open outgoing edges from the source, want 1", round, open)
		}
		if d.canon(w) != targets[merged].into || !same(d.aliases(targets[merged].into), w, targets[merged].into) {
			t.Fatalf("round %d: the source does not resolve to the winner", round)
		}
		var moved int
		if err := d.st.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE source = 'whatsapp' AND person_id = $1`, w).Scan(&moved); err != nil || moved != 1 {
			t.Fatalf("round %d: the deferred document moved (%d, %v)", round, moved, err)
		}
	}
}

// AC2: the functions are STABLE (they read in the calling query's snapshot)
// and the open-edge partial indexes exist and serve both walk directions.
func TestR108AC2StableFunctionsAndPartialIndexes(t *testing.T) {
	ctx := context.Background()
	d := r108DB{t, testutil.Store(t)}
	for _, f := range []string{"person_merge_path(uuid)", "person_merge_canonical(uuid)", "person_merge_aliases(uuid)"} {
		var vol string
		if err := d.st.Pool.QueryRow(ctx, `SELECT provolatile::text FROM pg_proc WHERE oid = $1::regprocedure`, f).Scan(&vol); err != nil {
			t.Fatal(err)
		}
		if vol != "s" {
			t.Errorf("%s volatility %q, want STABLE (one snapshot with the read)", f, vol)
		}
		// PARALLEL SAFE: an unmarked plpgsql function makes the whole read
		// parallel-unsafe, which cost ~115 ms on an unfiltered hybrid search
		// over 291k documents (Round 108 bench).
		var par string
		if err := d.st.Pool.QueryRow(ctx, `SELECT proparallel::text FROM pg_proc WHERE oid = $1::regprocedure`, f).Scan(&par); err != nil {
			t.Fatal(err)
		}
		if par != "s" {
			t.Errorf("%s parallel %q, want PARALLEL SAFE", f, par)
		}
	}
	for name, want := range map[string]string{
		"person_merges_open_from_idx": "(from_person, created_at, id) WHERE (undone_at IS NULL)",
		"person_merges_open_into_idx": "(into_person) WHERE (undone_at IS NULL)",
	} {
		var def string
		if err := d.st.Pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = $1`, name).Scan(&def); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.HasSuffix(def, want) {
			t.Errorf("%s = %s", name, def)
		}
	}
	// Enough rows that the planner has a choice; seq scans off to show the
	// index is usable for each lookup the functions make.
	p := d.people(200)
	base := time.Now().UTC().Add(-time.Hour)
	for i := 0; i+1 < len(p); i += 2 {
		m := d.merge(p[i], p[i+1], base.Add(time.Duration(i)*time.Second))
		if i%4 == 0 {
			d.undo(m)
		}
	}
	if _, err := d.st.Pool.Exec(ctx, `ANALYZE person_merges`); err != nil {
		t.Fatal(err)
	}
	tx, err := d.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	explain := func(q string) string {
		rows, err := tx.Query(ctx, "EXPLAIN "+q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var l string
			_ = rows.Scan(&l)
			out = append(out, l)
		}
		return strings.Join(out, "\n")
	}
	from := explain(fmt.Sprintf(`SELECT m.into_person FROM person_merges m
		WHERE m.from_person = '%s' AND m.undone_at IS NULL ORDER BY m.created_at, m.id LIMIT 1`, p[2]))
	if !strings.Contains(from, "person_merges_open_from_idx") {
		t.Errorf("canonical-edge lookup does not use person_merges_open_from_idx:\n%s", from)
	}
	into := explain(fmt.Sprintf(`SELECT m.from_person FROM person_merges m
		WHERE m.into_person = '%s' AND m.undone_at IS NULL`, p[3]))
	if !strings.Contains(into, "person_merges_open_into_idx") {
		t.Errorf("backward lookup does not use person_merges_open_into_idx:\n%s", into)
	}
}

// AC6: a 40-deep chain and a 600-wide set fail closed with a clear error,
// fast; a chain within the bound resolves.
func TestR108AC6LongChainAndWideSetAreCapped(t *testing.T) {
	ctx := context.Background()
	d := r108DB{t, testutil.Store(t)}
	base := time.Now().UTC().Add(-2 * time.Hour)

	long := d.people(40)
	for i := 0; i+1 < len(long); i++ {
		d.merge(long[i], long[i+1], base.Add(time.Duration(i)*time.Minute))
	}
	timed := func(name string, f func() error) error {
		t.Helper()
		start := time.Now()
		err := f()
		if el := time.Since(start); el > time.Second {
			t.Errorf("%s took %s, want < 1s", name, el)
		}
		return err
	}
	if err := timed("canonical 39 deep", func() error { _, err := d.canonE(&long[0]); return err }); err == nil ||
		!strings.Contains(err.Error(), "person_merge_path: merge chain exceeds depth 32") {
		t.Fatalf("canonical over a 39-edge chain: %v", err)
	}
	if got := d.canon(long[7]); got != long[39] {
		t.Fatal("a 32-edge chain resolves to its root")
	}
	if err := timed("aliases 39 deep", func() error { _, err := d.aliasesE(&long[39]); return err }); err == nil ||
		!strings.Contains(err.Error(), "person_merge_aliases: merge chain exceeds depth 32") {
		t.Fatalf("aliases over a 39-edge chain: %v", err)
	}

	wide := d.people(601)
	root := wide[0]
	if _, err := d.st.Pool.Exec(ctx, `
		INSERT INTO person_merges (from_person, into_person, reason, origin, created_at)
		SELECT f, $1, 'phone_match_docs_deferred', 'ingest', now() - interval '1 hour'
		FROM unnest($2::uuid[]) AS f`, root, wide[1:]); err != nil {
		t.Fatal(err)
	}
	if err := timed("aliases 601 wide", func() error { _, err := d.aliasesE(&root); return err }); err == nil ||
		!strings.Contains(err.Error(), "person_merge_aliases: alias set exceeds cap") {
		t.Fatalf("aliases over 601 people: %v", err)
	}
	// A matching document, so the person filter is evaluated (an init plan
	// runs on first use; with no candidate row there is nothing to filter).
	raw := d.id(`INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('email', 'wide-1', '{}'::jsonb, 'wide-1', now(), 'done') RETURNING id`)
	d.id(`INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, person_id)
		VALUES ($1, 'email', 'wide-1', 'message', 'Wide', 'capword', now(), $2) RETURNING id`, raw, wide[1])
	if err := timed("search 601 wide", func() error {
		_, err := d.st.Search(ctx, store.SearchQuery{Text: "capword", PersonID: &root, Limit: 5})
		return err
	}); err == nil || !strings.Contains(err.Error(), "alias set exceeds cap") {
		t.Fatalf("search over 601 people must fail closed: %v", err)
	}
	if d.canon(wide[300]) != root {
		t.Fatal("canonical is unaffected by the width of the set")
	}
	// Exactly at the cap is allowed: undo 89 of the 600 edges (512 left).
	if _, err := d.st.Pool.Exec(ctx, `
		UPDATE person_merges SET undone_at = now(), undone_by = 'owner'
		WHERE into_person = $1 AND from_person = ANY($2::uuid[])`, root, wide[1:90]); err != nil {
		t.Fatal(err)
	}
	if got := d.aliases(root); len(got) != 512 {
		t.Fatalf("aliases at the cap = %d, want 512", len(got))
	}
}

// AC6: ids-only SECURITY DEFINER functions owned by context_migrator; the
// document readers may execute them, PUBLIC and the other roles may not, and
// no table privilege on the ledger was granted.
func TestR108AC6GrantsAndIdsOnly(t *testing.T) {
	ctx := context.Background()
	st := testutil.Store(t)
	type fn struct{ sig, result string }
	fns := []fn{{"person_merge_canonical(uuid)", "uuid"}, {"person_merge_aliases(uuid)", "uuid[]"}, {"person_merge_path(uuid)", "uuid[]"}}
	readers := map[string]bool{"context_mcp": true, "context_processor": true, "context_retention": true, "context_owner": true}
	others := []string{"context_writer", "context_notes", "context_dispatcher", "context_approval", "context_ops", "context_r_gate"}
	for _, f := range fns {
		var owner, result string
		var secdef, public bool
		var config []string
		if err := st.Pool.QueryRow(ctx, `
			SELECT pg_get_userbyid(p.proowner), pg_get_function_result(p.oid), p.prosecdef, COALESCE(p.proconfig, '{}'),
			       EXISTS (SELECT 1 FROM aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a
			               WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE')
			FROM pg_proc p WHERE p.oid = $1::regprocedure`, f.sig).Scan(&owner, &result, &secdef, &config, &public); err != nil {
			t.Fatalf("%s: %v", f.sig, err)
		}
		if owner != "context_migrator" || !secdef || result != f.result || public {
			t.Errorf("%s: owner=%s secdef=%v result=%s public=%v", f.sig, owner, secdef, result, public)
		}
		if strings.Join(config, ",") != "search_path=pg_catalog, public, pg_temp" {
			t.Errorf("%s: config %v", f.sig, config)
		}
		roles := append([]string{}, others...)
		for r := range readers {
			roles = append(roles, r)
		}
		for _, r := range roles {
			var ok bool
			if err := st.Pool.QueryRow(ctx, `SELECT has_function_privilege($1, $2, 'EXECUTE')`, r, f.sig).Scan(&ok); err != nil {
				t.Fatal(err)
			}
			want := readers[r]
			if f.sig == "person_merge_path(uuid)" {
				want = r == "context_retention"
			}
			if ok != want {
				t.Errorf("%s EXECUTE for %s = %v, want %v", f.sig, r, ok, want)
			}
		}
	}
	for r := range readers {
		s := testutil.OpenRole(t, r, 1)
		var aliases []uuid.UUID
		var canon *uuid.UUID
		if err := s.Pool.QueryRow(ctx, `SELECT person_merge_aliases(gen_random_uuid()), person_merge_canonical(gen_random_uuid())`).Scan(&aliases, &canon); err != nil || len(aliases) != 1 || canon == nil {
			t.Fatalf("%s cannot run the alias functions: %v", r, err)
		}
	}
	mcp := testutil.OpenRole(t, "context_mcp", 1)
	if _, err := mcp.Pool.Exec(ctx, `SELECT 1 FROM person_merges LIMIT 1`); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("context_mcp must still have no privilege on person_merges: %v", err)
	}
	writer := testutil.OpenRole(t, "context_writer", 1)
	if _, err := writer.Pool.Exec(ctx, `SELECT person_merge_canonical(gen_random_uuid())`); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("context_writer must not execute person_merge_canonical: %v", err)
	}
}

// AC4: the vector and text indexes do not include person_id, and the inline
// document move stays off by default.
func TestR108AC4IndexesExcludePersonIDAndMoveLimitIsZero(t *testing.T) {
	ctx := context.Background()
	st := testutil.Store(t)
	if store.DefaultMergeDocMoveLimit != 0 || store.MergeDocMoveLimit != 0 {
		t.Fatalf("MergeDocMoveLimit default = %d (current %d), want 0", store.DefaultMergeDocMoveLimit, store.MergeDocMoveLimit)
	}
	rows, err := st.Pool.Query(ctx, `
		SELECT indexname, indexdef FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'documents'
		  AND (indexdef ILIKE '%USING hnsw%' OR indexdef ILIKE '%USING gin%')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		seen[name] = true
		if strings.Contains(def, "person_id") {
			t.Errorf("%s includes person_id: %s", name, def)
		}
	}
	if !seen["documents_embedding_idx"] || !seen["documents_search_idx"] {
		t.Fatalf("expected the HNSW and GIN indexes, saw %v", seen)
	}
}

// Round 108 pass 3 (bench regression): the person-filtered ListRecent plan
// must drive documents_person_idx (person_id, occurred_at DESC) per alias
// rather than walk documents_occurred_idx and filter. EXPLAIN only, no
// ANALYZE: the plan is the claim, not the timing.
func TestR108ListRecentByPersonUsesPersonIndex(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	d := r108DB{t, st}
	ps := d.people(200)
	target, alias := ps[0], ps[1]
	d.merge(alias, target, time.Now().Add(-time.Hour))
	// 200 people x 100 documents spread over two years, so one person's rows
	// are a thin slice of the time index.
	if _, err := st.Pool.Exec(ctx, `
		WITH src AS (
			SELECT p.id AS person, p.ord, g AS n
			FROM unnest($1::uuid[]) WITH ORDINALITY AS p(id, ord)
			CROSS JOIN generate_series(1, 100) AS g
		), raw AS (
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			SELECT 'email', 'r108plan-' || ord || '-' || n, '{}'::jsonb, 'r108plan-' || ord || '-' || n, now(), 'done'
			FROM src
			RETURNING id, source_id
		)
		INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, person_id)
		SELECT raw.id, 'email', raw.source_id, 'message', 't', 'b',
		       now() - ((src.n * 200 + src.ord) * interval '1 hour'), src.person
		FROM src JOIN raw ON raw.source_id = 'r108plan-' || src.ord || '-' || src.n`, ps); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `ANALYZE documents`); err != nil {
		t.Fatal(err)
	}
	rows, err := st.Pool.Query(ctx, "EXPLAIN "+store.ListRecentByPersonSQL, "", target, nil, nil, 20, false)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	p := strings.Join(plan, "\n")
	if !strings.Contains(p, "documents_person_idx") {
		t.Errorf("person-filtered ListRecent does not use documents_person_idx:\n%s", p)
	}
	if strings.Contains(p, "documents_occurred_idx") || strings.Contains(p, "Seq Scan on documents") {
		t.Errorf("person-filtered ListRecent scans documents by time or sequentially:\n%s", p)
	}
	// And it still returns the merged person's documents, newest first.
	docs, err := st.ListRecent(ctx, "", &target, nil, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 50 {
		t.Fatalf("got %d documents, want 50", len(docs))
	}
	seen := map[uuid.UUID]bool{}
	for i, doc := range docs {
		if doc.PersonID == nil || *doc.PersonID != target {
			t.Fatalf("document %d reports person %v, want canonical %v", i, doc.PersonID, target)
		}
		if i > 0 && doc.OccurredAt.After(docs[i-1].OccurredAt) {
			t.Fatalf("document %d is newer than %d", i, i-1)
		}
		seen[doc.ID] = true
	}
	var fromAlias int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE id = ANY($1) AND person_id = $2`,
		mapKeys(seen), alias).Scan(&fromAlias); err != nil {
		t.Fatal(err)
	}
	if fromAlias == 0 || fromAlias == 50 {
		t.Errorf("expected documents interleaved from both aliases, alias had %d of 50", fromAlias)
	}
}

func mapKeys(m map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
