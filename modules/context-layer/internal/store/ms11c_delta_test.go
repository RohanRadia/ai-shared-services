package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// referenceFromOutbox makes an outbox item point at a raw row, the way a sent
// draft linked to its Sent-folder copy does (test setup, superuser).
func referenceFromOutbox(t *testing.T, st *store.Store, raw uuid.UUID, key string) {
	t.Helper()
	if _, err := st.Pool.Exec(context.Background(), `
		INSERT INTO outbox.items (channel, kind, created_by, idempotency_key, risk_class, target, payload,
		  content_sha256, provider_id, expires_at, raw_item_id)
		VALUES ('email', 'email_new', 'grokbot-drafter', $1, 'B', '{}', '{}', repeat('a', 64), $1,
		  now() + interval '1 day', $2)`, key, raw); err != nil {
		t.Fatal(err)
	}
}

// deletedMail inserts a mail row with a live location, closes it as deleted at
// the given time and returns the raw id.
func deletedMail(t *testing.T, st *store.Store, id string, deletedAt time.Time) uuid.UUID {
	t.Helper()
	raw := insertMail(t, st, id, "INBOX", time.Hour)
	addLoc(t, st, raw, "INBOX", sp("inbox"), 1, int(raw[0])+int(raw[1])*256, false)
	if _, err := st.Pool.Exec(context.Background(), `UPDATE email_locations SET deleted_at = now() WHERE raw_item_id = $1`, raw); err != nil {
		t.Fatal(err)
	}
	backdate(t, st, raw, deletedAt)
	return raw
}

// Architect 69-r1: an outbox-referenced raw row stays; an identical unreferenced
// one is purged.
func TestMS11cAtlasPurgeSkipsOutboxReferencedRaw(t *testing.T) {
	admin := testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(-2, 0, -1)

	ref := deletedMail(t, admin, "ref", old)
	free := deletedMail(t, admin, "free", old)
	referenceFromOutbox(t, admin, ref, "case-1")
	if _, err := admin.Pool.Exec(ctx, `UPDATE documents SET embedding = array_fill(0.1::real, ARRAY[768])::vector`); err != nil {
		t.Fatal(err)
	}

	dry, err := ret.PurgeDeletedMail(ctx, now, false)
	if err != nil || dry.RawItems != 1 || dry.SkippedOutbox != 1 {
		t.Fatalf("dry run = %+v %v", dry, err)
	}
	got, err := ret.PurgeDeletedMail(ctx, now, true)
	if err != nil || got.RawItems != 1 || got.SkippedOutbox != 1 {
		t.Fatalf("purge = %+v %v", got, err)
	}
	q := func(table string, id uuid.UUID, col string) int {
		return countQ(t, admin, `SELECT count(*) FROM `+table+` WHERE `+col+` = '`+id.String()+`'`)
	}
	if q("raw_items", ref, "id") != 1 || q("documents", ref, "raw_item_id") != 1 || q("email_locations", ref, "raw_item_id") != 1 {
		t.Fatal("referenced raw row, document or location was deleted")
	}
	if n := countQ(t, admin, `SELECT count(*) FROM documents WHERE raw_item_id = '`+ref.String()+`' AND embedding IS NOT NULL`); n != 1 {
		t.Fatal("referenced row lost its embedding")
	}
	if q("raw_items", free, "id") != 0 || q("documents", free, "raw_item_id") != 0 {
		t.Fatal("unreferenced row was not purged")
	}
	if n := countQ(t, admin, `SELECT count(*) FROM outbox.items WHERE raw_item_id = '`+ref.String()+`'`); n != 1 {
		t.Fatal("the outbox item was touched")
	}
}

// Fail closed: with the helper unavailable the purge errors and deletes nothing.
func TestMS11cAtlasPurgeFailsClosedWithoutHelper(t *testing.T) {
	admin := testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	raw := deletedMail(t, admin, "fc", now.AddDate(-2, 0, -1))

	const fn = `outbox.outbox_raw_items_referenced(uuid[])`
	if _, err := admin.Pool.Exec(ctx, `REVOKE EXECUTE ON FUNCTION `+fn+` FROM context_retention`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Pool.Exec(context.Background(), `GRANT EXECUTE ON FUNCTION `+fn+` TO context_retention`)
	})
	if _, err := ret.PurgeDeletedMail(ctx, now, true); err == nil {
		t.Fatal("purge succeeded without the outbox reference check")
	}
	if n := countQ(t, admin, `SELECT count(*) FROM raw_items WHERE id = '`+raw.String()+`'`); n != 1 {
		t.Fatal("a row was deleted although the reference check failed")
	}
}

// The retention role asks one question and has no table privilege on outbox.items.
func TestMS11cRetentionHasNoTablePrivilegeOnOutboxItems(t *testing.T) {
	admin := testutil.Store(t)
	var ok bool
	if err := admin.Pool.QueryRow(context.Background(),
		`SELECT has_table_privilege('context_retention', 'outbox.items', 'SELECT,INSERT,UPDATE,DELETE')`).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("context_retention has a table privilege on outbox.items")
	}
}

// Counsel DPIA v3: person erasure hard-deletes at once, inside the 2-year hold,
// and still skips outbox-referenced raw rows.
func TestMS11cPersonErasureOverridesTheTwoYearHold(t *testing.T) {
	admin := testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	now := time.Now()
	const addr = "bob@example.invalid"
	setPayload := func(raw uuid.UUID) {
		if _, err := admin.Pool.Exec(ctx, `UPDATE raw_items SET payload = jsonb_build_object('from', jsonb_build_array(jsonb_build_object('email', $2::text))) WHERE id = $1`, raw, addr); err != nil {
			t.Fatal(err)
		}
	}
	yesterday := deletedMail(t, admin, "yday", now.AddDate(0, 0, -1))
	held := deletedMail(t, admin, "held", now.AddDate(0, 0, -2))
	live := insertMail(t, admin, "live", "INBOX", time.Hour)
	for _, r := range []uuid.UUID{yesterday, held, live} {
		setPayload(r)
	}
	referenceFromOutbox(t, admin, held, "erase-1")
	if _, err := admin.Pool.Exec(ctx, `UPDATE documents SET embedding = array_fill(0.1::real, ARRAY[768])::vector`); err != nil {
		t.Fatal(err)
	}

	// The 2-year job leaves yesterday's deletion alone.
	if c, err := ret.PurgeDeletedMail(ctx, now, true); err != nil || c.RawItems != 0 {
		t.Fatalf("2-year job = %+v %v", c, err)
	}
	c, err := ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorEmail, Email: addr, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.RawItems != 2 || c.SkippedOutbox != 1 {
		t.Fatalf("erasure = %+v, want 2 raw deleted and 1 outbox-referenced skipped", c)
	}
	for _, r := range []uuid.UUID{yesterday, live} {
		if n := countQ(t, admin, `SELECT count(*) FROM raw_items WHERE id = '`+r.String()+`'`); n != 0 {
			t.Fatal("erasure left a row (deleted yesterday or live) for the 2-year job")
		}
	}
	if n := countQ(t, admin, `SELECT count(*) FROM documents WHERE raw_item_id = '`+yesterday.String()+`'`); n != 0 {
		t.Fatal("document of the held mail survived erasure")
	}
	// Skipped: the outbox-referenced row stays, with its document and embedding.
	if n := countQ(t, admin, `SELECT count(*) FROM documents WHERE raw_item_id = '`+held.String()+`' AND embedding IS NOT NULL`); n != 1 {
		t.Fatal("outbox-referenced row was deleted by erasure")
	}
}

// Hard delete takes the message, embeddings, derived feed rows and ledger rows
// with it and leaves unrelated data alone.
func TestMS11cHardDeleteCoverage(t *testing.T) {
	admin := testutil.Store(t)
	ret := testutil.OpenRole(t, "context_retention", 2)
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	gone := deletedMail(t, admin, "gone", now.AddDate(-2, 0, -1))
	var doc uuid.UUID
	if err := admin.Pool.QueryRow(ctx, `SELECT id FROM documents WHERE raw_item_id = $1`, gone).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := admin.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE documents SET embedding = array_fill(0.1::real, ARRAY[768])::vector WHERE id = $1`, doc)
	exec(`INSERT INTO change_log (entity, entity_id, source, op, summary) VALUES ('document', $1, 'email', 'upsert', 'subject of the mail')`, doc)
	var task uuid.UUID
	if err := admin.Pool.QueryRow(ctx, `INSERT INTO tasks (title) VALUES ('t') RETURNING id`).Scan(&task); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO task_events (task_id, to_state, document_id) VALUES ($1, 'accepted', $2)`, task, doc)
	// Unrelated notes and an unrelated mail are untouched.
	exec(`INSERT INTO note_chunks (blob_sha, ordinal, embed_model, content, content_sha, tokens_est, embedding)
	      VALUES ('b', 0, 'hash', 'a note', 'c', 1, array_fill(0.1::real, ARRAY[768])::vector)`)
	other := insertMail(t, admin, "other", "INBOX", time.Hour)

	if _, err := ret.PurgeDeletedMail(ctx, now, true); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]string{
		"raw":        `SELECT count(*) FROM raw_items WHERE id = '` + gone.String() + `'`,
		"document":   `SELECT count(*) FROM documents WHERE id = '` + doc.String() + `'`,
		"embeddings": `SELECT count(*) FROM documents WHERE raw_item_id = '` + gone.String() + `' OR embedding IS NOT NULL AND id = '` + doc.String() + `'`,
		"location":   `SELECT count(*) FROM email_locations WHERE raw_item_id = '` + gone.String() + `'`,
		"changelog":  `SELECT count(*) FROM change_log WHERE entity_id = '` + doc.String() + `'`,
		"evidence":   `SELECT count(*) FROM task_events WHERE document_id = '` + doc.String() + `'`,
	} {
		if n := countQ(t, admin, q); n != 0 {
			t.Errorf("%s survived the hard delete (%d)", name, n)
		}
	}
	if n := countQ(t, admin, `SELECT count(*) FROM task_events WHERE task_id = '`+task.String()+`'`); n != 1 {
		t.Error("the task event itself should stay, only its link goes")
	}
	if countQ(t, admin, `SELECT count(*) FROM note_chunks`) != 1 || countQ(t, admin, `SELECT count(*) FROM raw_items WHERE id = '`+other.String()+`'`) != 1 {
		t.Error("unrelated notes or mail were deleted")
	}
}

// Inventory: every foreign key into raw_items or documents is known. A new
// table that holds message-derived data must be added here and to the purge, or
// it leaves data behind (attachments are not stored: the raw payload is the only
// holder and goes with raw_items).
func TestMS11cEveryReferenceToMailDataIsAccountedFor(t *testing.T) {
	admin := testutil.Store(t)
	rows, err := admin.Pool.Query(context.Background(), `
		SELECT c.conrelid::regclass::text, c.confrelid::regclass::text, c.confdeltype
		FROM pg_constraint c
		WHERE c.contype = 'f' AND c.confrelid IN ('public.raw_items'::regclass, 'public.documents'::regclass)
		ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	want := map[string]string{
		"documents->raw_items":          "c", // cascade
		"email_locations->raw_items":    "c",
		"person_merge_items->documents": "c",
		"task_events->documents":        "n", // set null; the purge also nulls it in the same transaction
	}
	got := map[string]string{}
	for rows.Next() {
		var from, to, del string
		if err := rows.Scan(&from, &to, &del); err != nil {
			t.Fatal(err)
		}
		got[from+"->"+to] = del
	}
	for k, v := range got {
		if want[k] != v {
			t.Errorf("unreviewed reference %s (on delete %q): add it to the purge and this test", k, v)
		}
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("expected reference %s is gone", k)
		}
	}
}

// Counsel DPIA v3: deleted-but-retained mail is hidden by default from search,
// listing, thread reads, single reads (drafts and prompts) and the change feed.
// Only the explicit legal-hold methods reach it; live mail is unaffected.
func TestMS11cDeletedMailIsHiddenByDefault(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	live := insertMail(t, admin, "live", "INBOX", time.Hour)
	del := insertMail(t, admin, "del", "INBOX", time.Hour)
	for _, r := range []uuid.UUID{live, del} {
		addLoc(t, admin, r, "INBOX", sp("inbox"), 1, int(r[0])+1000*int(r[1]), false)
	}
	if _, err := admin.Pool.Exec(ctx, `
		UPDATE documents SET title = 'quokka', body = 'quokka invoice', thread_id = 't1',
		       embedding = array_fill(0.1::real, ARRAY[768])::vector`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `UPDATE email_locations SET deleted_at = now() WHERE raw_item_id = $1`, del); err != nil {
		t.Fatal(err)
	}
	var liveDoc, delDoc uuid.UUID
	_ = admin.Pool.QueryRow(ctx, `SELECT id FROM documents WHERE raw_item_id = $1`, live).Scan(&liveDoc)
	_ = admin.Pool.QueryRow(ctx, `SELECT id FROM documents WHERE raw_item_id = $1`, del).Scan(&delDoc)
	if _, err := admin.Pool.Exec(ctx, `INSERT INTO change_log (entity, entity_id, source, op, summary) VALUES ('document', $1, 'email', 'upsert', 'quokka subject')`, delDoc); err != nil {
		t.Fatal(err)
	}
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = 0.1
	}
	ids := func(docs []store.Document, err error) map[uuid.UUID]bool {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		m := map[uuid.UUID]bool{}
		for _, d := range docs {
			m[d.ID] = true
		}
		return m
	}
	check := func(surface string, def, hold map[uuid.UUID]bool) {
		t.Helper()
		if !def[liveDoc] || def[delDoc] {
			t.Errorf("%s default: live=%v deleted=%v, want live only", surface, def[liveDoc], def[delDoc])
		}
		if hold != nil && (!hold[liveDoc] || !hold[delDoc]) {
			t.Errorf("%s legal hold: live=%v deleted=%v, want both", surface, hold[liveDoc], hold[delDoc])
		}
	}
	check("fts search", ids(admin.Search(ctx, store.SearchQuery{Text: "quokka"})), ids(admin.LegalHoldSearch(ctx, store.SearchQuery{Text: "quokka"})))
	check("vector search", ids(admin.Search(ctx, store.SearchQuery{Vector: vec})), ids(admin.LegalHoldSearch(ctx, store.SearchQuery{Vector: vec})))
	check("recent", ids(admin.Search(ctx, store.SearchQuery{})), ids(admin.LegalHoldSearch(ctx, store.SearchQuery{})))
	check("thread", ids(admin.GetThread(ctx, "t1")), nil)

	// Single read (draft source, anything that builds a prompt from a document).
	if _, err := admin.GetDocument(ctx, delDoc); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("GetDocument of deleted mail: %v, want ErrNoRows", err)
	}
	if _, err := admin.GetDocument(ctx, liveDoc); err != nil {
		t.Errorf("GetDocument of live mail: %v", err)
	}
	if d, err := admin.LegalHoldGetDocument(ctx, delDoc); err != nil || d.ID != delDoc {
		t.Errorf("LegalHoldGetDocument: %v", err)
	}

	// Change feed: the row stays (the cursor must advance) but loses the subject.
	chs, err := admin.ChangesSince(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range chs {
		if c.EntityID == delDoc && strings.Contains(c.Summary, "quokka") {
			t.Error("changes_since leaked the subject of deleted mail")
		}
	}

	// Restored (a live location again) the document is visible again.
	addLoc(t, admin, del, "Archive", sp("archive"), 1, 77, false)
	if !ids(admin.Search(ctx, store.SearchQuery{Text: "quokka"}))[delDoc] {
		t.Error("a document with a live location again is still hidden")
	}
}
