package identityjoin

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Obviously fake numbers only (UK drama range, Ofcom +15550100xxx).
const (
	phoneAlice = "+15550100001"
	jidAlice   = "15550100001@s.whatsapp.net"
	phoneBob   = "+15550100002"
	jidBob     = "15550100002@s.whatsapp.net"
	phoneCara  = "+15550100003"
	jidCara    = "15550100003@s.whatsapp.net"
	lidA       = "100000000000001@lid"
	lidB       = "100000000000002@lid"
	lidUnknown = "100000000000009@lid"
	group      = "120363000000000001@g.us"
)

type env struct {
	t    *testing.T
	adm  *store.Store // superuser: setup and assertions
	proc *store.Store // context_processor: what production runs Finish as
	ret  *store.Store // context_retention: purge and retention
	own  *store.Store // context_owner: confirm, un-merge, list
	p    *ingest.Processor
	n    int
}

// noJoin is the pre-MS-00a normaliser: it never asks Finish to join.
type noJoin struct{ normalize.WhatsApp }

func (w noJoin) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	d, ids, err := w.WhatsApp.Normalize(raw)
	d.Join = nil
	return d, ids, err
}

func newEnv(t *testing.T) *env {
	t.Helper()
	adm := testutil.Store(t)
	e := &env{t: t, adm: adm,
		proc: testutil.OpenRole(t, "context_processor", 2),
		ret:  testutil.OpenRole(t, "context_retention", 2),
		own:  testutil.OpenRole(t, "context_owner", 2)}
	e.p = e.processor(normalize.WhatsApp{})
	return e
}

func (e *env) processor(wa ingest.Normalizer) *ingest.Processor {
	return &ingest.Processor{Store: e.proc, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{
		"whatsapp": wa,
		"contacts": normalize.Contact{},
	}}
}

func (e *env) drain(p *ingest.Processor) {
	e.t.Helper()
	if _, err := p.Once(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) wa(m payload.WhatsApp) {
	e.t.Helper()
	e.n++
	if m.MessageID == "" {
		m.MessageID = fmt.Sprintf("M%04d", e.n)
	}
	if m.ChatJID == "" {
		m.ChatJID = group
		m.IsGroup = true
		m.ChatName = "Test group"
	}
	if m.Timestamp.IsZero() {
		m.Timestamp = time.Now().UTC().Add(time.Duration(e.n) * time.Second)
	}
	if m.Text == "" {
		m.Text = "hello"
	}
	raw, _ := json.Marshal(m)
	if _, err := e.adm.Land(context.Background(), "whatsapp", m.SourceID(), raw, "", m.Timestamp); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) contact(uid, name string, phones, emails []string) {
	e.t.Helper()
	raw, _ := json.Marshal(payload.Contact{UID: uid, Name: name, Phones: phones, Emails: emails})
	if _, err := e.adm.Land(context.Background(), "contacts", uid, raw, "", time.Now().UTC()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) personOf(kind, value string) uuid.UUID {
	e.t.Helper()
	var id uuid.UUID
	if err := e.adm.Pool.QueryRow(context.Background(),
		`SELECT person_id FROM identities WHERE kind=$1 AND value=$2`, kind, value).Scan(&id); err != nil {
		e.t.Fatalf("identity %s: %v", kind, err)
	}
	return id
}

func (e *env) hasIdentity(kind, value string) bool {
	e.t.Helper()
	var n int
	_ = e.adm.Pool.QueryRow(context.Background(), `SELECT count(*) FROM identities WHERE kind=$1 AND value=$2`, kind, value).Scan(&n)
	return n > 0
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.adm.Pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) docPerson(sourceID string) uuid.UUID {
	e.t.Helper()
	var id *uuid.UUID
	if err := e.adm.Pool.QueryRow(context.Background(),
		`SELECT person_id FROM documents WHERE source='whatsapp' AND source_id=$1`, sourceID).Scan(&id); err != nil || id == nil {
		e.t.Fatalf("doc person %v", err)
	}
	return *id
}

func (e *env) confirmed(kind, value string) bool {
	e.t.Helper()
	var c bool
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT confirmed FROM identities WHERE kind=$1 AND value=$2`, kind, value).Scan(&c); err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) merges() int {
	return e.count(`SELECT count(*) FROM person_merges WHERE undone_at IS NULL`)
}

// aliceContact lands and processes Alice's card (phone and e-mail).
func (e *env) aliceContact() uuid.UUID {
	e.contact("card-alice", "Alice Example", []string{"+1 555 010 0001"}, []string{"alice@example.test"})
	e.drain(e.p)
	return e.personOf("phone", phoneAlice)
}

var wan = normalize.WhatsApp{}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func mustUUID(t *testing.T, s string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func withMergeDocMoveLimit(t *testing.T, limit int) {
	t.Helper()
	prev := store.MergeDocMoveLimit
	if err := store.SetMergeDocMoveLimit(limit); err != nil {
		t.Fatalf("SetMergeDocMoveLimit(%d): %v", limit, err)
	}
	t.Cleanup(func() {
		if err := store.SetMergeDocMoveLimit(prev); err != nil {
			t.Fatalf("restore SetMergeDocMoveLimit(%d): %v", prev, err)
		}
	})
}

func (e *env) bulkWhatsAppDocs(person uuid.UUID, prefix string, count int) {
	e.t.Helper()
	if count <= 0 {
		return
	}
	if _, err := e.adm.Pool.Exec(context.Background(), `
		WITH ins AS (
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			SELECT 'whatsapp', $1 || '/' || $3 || g, '{}'::jsonb, $3 || '-' || g, now(), 'done'
			FROM generate_series(1, $4::int) g
			RETURNING id, source_id, received_at
		)
		INSERT INTO documents (raw_item_id, source, source_id, kind, thread_id, title, body, occurred_at, person_id, metadata)
		SELECT id, 'whatsapp', source_id, 'message', $1, 'Test group', 'hi', received_at, $2, '{}'::jsonb
		FROM ins`, group, person, prefix, count); err != nil {
		e.t.Fatal(err)
	}
}
