package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// skipPuller hands the runner one good mail and then a skipped (poison) UID,
// the way the IMAP puller does once its 60 minute confirmation is complete.
type skipPuller struct{ parseFailure bool }

func (skipPuller) Name() string { return "email" }
func (p skipPuller) Pull(ctx context.Context, _ json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	parseFailure := p.parseFailure
	if err := emit(ctx, ingest.Item{SourceID: "mid:a", ReceivedAt: time.Now(), Payload: []byte(`{"n":1}`), Cursor: json.RawMessage(`1`)}); err != nil {
		return nil, err
	}
	skip := ingest.Item{Poison: true, QuarantineKey: "INBOX/7/2", Mailbox: "INBOX", UID: 2, Cursor: json.RawMessage(`2`)}
	if parseFailure {
		skip = ingest.Item{QuarantineCode: ingest.ParseSQLState, QuarantineKey: "INBOX/7/2", Mailbox: "INBOX", UID: 2, Cursor: json.RawMessage(`2`)}
	}
	if err := emit(ctx, skip); err != nil {
		return nil, err
	}
	return json.RawMessage(`2`), nil
}

// SA-448 / c-16b: after a UID is skipped, housekeeping observe shows
// quarantined=1 for the source and fails until that row is acknowledged.
func TestObserveShowsASkippedUIDAsQuarantined(t *testing.T) {
	for _, parse := range []bool{false, true} {
		for _, existing := range []bool{false, true} {
			name := "poison, first health row"
			if existing {
				name = "poison, existing health row"
			}
			if parse {
				name = "parse failure, " + name[8:]
			}
			t.Run(name, func(t *testing.T) { observeSkipped(t, existing, parse) })
		}
	}
}

func observeSkipped(t *testing.T, existingRow, parse bool) {
	st := testutil.Store(t)
	ctx := context.Background()
	if existingRow {
		if err := st.RecordSuccess(ctx, "email", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := (&ingest.Runner{Store: st}).Run(ctx, skipPuller{parseFailure: parse}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := observeHealth(ctx, st, time.Now(), &out); err == nil {
		t.Fatal("unacknowledged skipped/PARSE UID should fail observe")
	}
	var views []healthView
	if err := json.Unmarshal(out.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.Source == "email" {
			if v.Quarantined != 1 {
				t.Fatalf("observe shows quarantined=%d for email, want 1", v.Quarantined)
			}
			return
		}
	}
	t.Fatalf("observe printed no email row: %s", out.String())
}
