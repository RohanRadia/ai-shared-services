package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/example-org/ai-context-layer/internal/ingest"
	imap "github.com/example-org/ai-context-layer/internal/sources/imap"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestResetCheckpointClearsPoisonAndDegraded(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	cur, _ := json.Marshal(imap.Cursor{Mailboxes: map[string]imap.MailboxCursor{
		"INBOX": {UIDValidity: 7, UID: 900, Poison: []imap.PoisonUID{{UID: 50, Attempts: 3, Skipped: true}}},
	}})
	if err := st.SaveCheckpoint(ctx, "email", cur); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordDegraded(ctx, "email", "1 uids skipped, UIDs: INBOX/50"); err != nil {
		t.Fatal(err)
	}

	src := &imap.Source{}
	if err := resetEmailCheckpoint(ctx, st, []ingest.Puller{src}); err != nil {
		t.Fatal(err)
	}
	if !src.Rescan {
		t.Fatal("reset must request a rescan")
	}
	raw, err := st.GetCheckpoint(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	var got imap.Cursor
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	inbox := got.Mailboxes["INBOX"]
	if inbox.UID != 0 || len(inbox.Poison) != 0 || inbox.UIDValidity != 7 {
		t.Fatalf("checkpoint after reset = %+v, want UID 0, no poison, validity kept", inbox)
	}
	rows, err := st.ListHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Source == "email" && (r.Status == "degraded" || r.DegradedDetail != "") {
			t.Fatalf("health after reset = %+v, want degraded cleared", r)
		}
	}
}
