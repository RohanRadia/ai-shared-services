package ingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	imap "github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

type scripted struct {
	items      []ingest.Item
	crashAfter int
	emitted    int
}

func (s *scripted) Name() string { return "scripted" }

func (s *scripted) Pull(ctx context.Context, cursor json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	start := 0
	if len(cursor) > 0 {
		if err := json.Unmarshal(cursor, &start); err != nil {
			return nil, err
		}
	}
	for i := start; i < len(s.items); i++ {
		item := s.items[i]
		raw, _ := json.Marshal(i + 1)
		item.Cursor = raw
		if err := emit(ctx, item); err != nil {
			return nil, err
		}
		s.emitted++
		if s.crashAfter > 0 && s.emitted == s.crashAfter {
			return nil, errors.New("simulated crash")
		}
	}
	return nil, nil
}

func TestCheckpointResumesAfterCrash(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	var items []ingest.Item
	for i := 1; i <= 5; i++ {
		body, _ := json.Marshal(map[string]any{"n": i})
		items = append(items, ingest.Item{
			SourceID:   "id-" + string(rune('a'+i-1)),
			ReceivedAt: time.Now().UTC(),
			Payload:    body,
		})
	}
	runner := &ingest.Runner{Store: st}
	src := &scripted{items: items, crashAfter: 3}
	if err := runner.Run(ctx, src); err == nil {
		t.Fatal("expected the simulated crash")
	}
	n, err := st.CountRaw(ctx, "scripted")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("landed %d items before the crash, want 3", n)
	}
	cur, err := st.GetCheckpoint(ctx, "scripted")
	if err != nil {
		t.Fatal(err)
	}
	var at int
	if err := json.Unmarshal(cur, &at); err != nil {
		t.Fatal(err)
	}
	if at != 3 {
		t.Fatalf("checkpoint = %d, want 3", at)
	}

	again := &scripted{items: items}
	if err := runner.Run(ctx, again); err != nil {
		t.Fatal(err)
	}
	n, err = st.CountRaw(ctx, "scripted")
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("after resume, rows = %d, want 5", n)
	}
	if again.emitted != 2 {
		t.Fatalf("resume emitted %d items, want the remaining 2", again.emitted)
	}

	third := &scripted{items: items}
	if err := runner.Run(ctx, third); err != nil {
		t.Fatal(err)
	}
	if third.emitted != 0 {
		t.Fatalf("a finished cursor must not re-emit, emitted %d", third.emitted)
	}
	n, _ = st.CountRaw(ctx, "scripted")
	if n != 5 {
		t.Fatalf("re-ingest created rows: %d", n)
	}
}

type flaky struct {
	fails int
}

func (f *flaky) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	if f.fails > 0 {
		f.fails--
		return store.Document{}, nil, errors.New("temporary failure")
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return store.Document{}, nil, err
	}
	return store.Document{
		Kind: "note", Title: "note", Body: body.Body, OccurredAt: time.Now().UTC(),
	}, nil, nil
}

type holdPuller struct{}

func (holdPuller) Name() string { return "hold" }

func (holdPuller) Pull(context.Context, json.RawMessage, func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	return nil, &ingest.CheckpointError{
		Err:    errors.New("fetch INBOX: uid 50 listed by search but not returned (attempt 1)"),
		Cursor: json.RawMessage(`{"mailboxes":{"INBOX":{"uid_validity":1,"uid":0,"poison":[{"uid":50,"attempts":1}]}}}`),
	}
}

func TestFailedPullSavesPoisonCheckpoint(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	err := (&ingest.Runner{Store: st}).Run(ctx, holdPuller{})
	if err == nil {
		t.Fatal("expected the pull to fail")
	}
	cur, err := st.GetCheckpoint(ctx, "hold")
	if err != nil {
		t.Fatal(err)
	}
	// checkpoints.cursor is jsonb, so the stored text is re-serialised with
	// spaces. Decode it instead of matching substrings.
	var decoded imap.Cursor
	if err := json.Unmarshal(cur, &decoded); err != nil {
		t.Fatalf("checkpoint %s: %v", cur, err)
	}
	inbox, ok := decoded.Mailboxes["INBOX"]
	if !ok {
		t.Fatalf("checkpoint has no INBOX: %s", cur)
	}
	if inbox.UID != 0 {
		t.Fatalf("INBOX.UID = %d, want 0 (the cursor must not pass the held UID)", inbox.UID)
	}
	if len(inbox.Poison) != 1 || inbox.Poison[0].UID != 50 || inbox.Poison[0].Attempts != 1 {
		t.Fatalf("INBOX.Poison = %+v, want one entry {UID 50, Attempts 1}", inbox.Poison)
	}
	for box, mc := range decoded.Mailboxes {
		if mc.UID == 900 {
			t.Fatalf("mailbox %s cursor passed to uid 900", box)
		}
		for _, p := range mc.Poison {
			if p.UID == 900 {
				t.Fatalf("mailbox %s marked uid 900 poison", box)
			}
		}
	}
	rows, err := st.ListHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var status string
	for _, row := range rows {
		if row.Source == "hold" {
			status = row.Status
		}
	}
	if status != "error" {
		t.Fatalf("source_health = %s, want error", status)
	}
	n, err := st.CountRaw(ctx, "hold")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("landed %d rows, want 0", n)
	}
}

func TestFailedProcessingIsRetried(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if _, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"remember the milk"}`), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	norm := &flaky{fails: 1}
	proc := &ingest.Processor{
		Store:       st,
		Embedder:    embed.Hash{},
		Normalizers: map[string]ingest.Normalizer{"notes": norm},
		Lease:       time.Minute,
		MaxAttempts: 5,
	}
	done, err := proc.Once(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if done != 1 {
		t.Fatalf("finished %d, want 1 (the retry should succeed inside the drain)", done)
	}
	got, err := st.RawBySourceID(ctx, "notes", "n1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "done" || got.Attempts < 2 {
		t.Fatalf("status=%s attempts=%d, want done after at least 2 attempts", got.Status, got.Attempts)
	}
	docs, err := st.Search(ctx, store.SearchQuery{Text: "milk"})
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[0].Body != "remember the milk" {
		t.Fatalf("search = %+v", docs)
	}
}

func TestProcessingClaimIsReclaimedAfterCrash(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if _, err := st.Land(ctx, "notes", "n1", []byte(`{"body":"half done"}`), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	first, err := st.Claim(ctx, 10, time.Hour, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 {
		t.Fatalf("claimed %d", len(first))
	}
	second, err := st.Claim(ctx, 10, time.Hour, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 0 {
		t.Fatal("a live claim must not be taken by a second worker")
	}
	// The worker died without finishing. The lease expires.
	if err := st.ForceClaimedAt(ctx, first[0].ID, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	third, err := st.Claim(ctx, 10, time.Hour, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(third) != 1 || third[0].ID != first[0].ID {
		t.Fatalf("reclaimed %+v, want the same row", third)
	}
	if third[0].Attempts < 2 {
		t.Fatalf("attempts = %d, want the crash to count", third[0].Attempts)
	}
	err = st.Finish(ctx, third[0], store.Document{
		Kind: "note", Title: "note", Body: "half done", OccurredAt: time.Now().UTC(),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Finish(ctx, first[0], store.Document{Kind: "note", Title: "stale", Body: "nope", OccurredAt: time.Now()}, nil); !errors.Is(err, store.ErrLostClaim) {
		t.Fatalf("original worker finish err = %v, want ErrLostClaim", err)
	}
	got, err := st.RawBySourceID(ctx, "notes", "n1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "done" {
		t.Fatalf("status = %s, want done", got.Status)
	}
	docs, err := st.ListRecent(ctx, "notes", nil, nil, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[0].Body != "half done" {
		t.Fatalf("the crashed worker must not have published its write: %+v", docs)
	}
}

func TestOnLandRunsAfterEachDurableLand(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	p := &scripted{items: []ingest.Item{
		{SourceID: "a", Payload: []byte(`{"n":1}`), ReceivedAt: time.Now()},
		{SourceID: "b", Payload: []byte(`{"n":2}`), ReceivedAt: time.Now()},
	}}
	var calls []string
	r := &ingest.Runner{Store: st, OnLand: func(source string) { calls = append(calls, source) }}
	if err := r.Run(ctx, p); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "scripted" {
		t.Fatalf("OnLand calls = %v, want one per landed item, carrying the source name only", calls)
	}
}
