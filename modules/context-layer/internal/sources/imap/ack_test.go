package imap

import (
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
)

func TestHistoricalPoisonKeys(t *testing.T) {
	const uv uint32 = 1383598554
	cases := []struct {
		uid uint32
		id  string
	}{
		{15414, "b6d63f570568"},
		{118126, "f69ede0290e7"},
		{119450, "1121f5635e4b"},
	}
	for _, c := range cases {
		got := store.ShortHash(PoisonKey("INBOX", uv, c.uid))
		if got != c.id {
			t.Errorf("PoisonKey INBOX/%d/%d hash %s, want %s", uv, c.uid, got, c.id)
		}
	}
}

func TestSkippedDetailIgnoresAcknowledgedUIDs(t *testing.T) {
	cur := Cursor{Mailboxes: map[string]MailboxCursor{
		"INBOX": {
			UIDValidity: 1383598554,
			UID:         189740,
			Frontier:    189740,
			Poison: []PoisonUID{
				{UID: 15414, Skipped: true},
				{UID: 118126, Skipped: true},
				{UID: 119450, Skipped: true},
			},
		},
	}}
	detail := skippedDetail(cur, AckSet{})
	for _, u := range []string{"INBOX/15414", "INBOX/118126", "INBOX/119450"} {
		if !strings.Contains(detail, u) {
			t.Fatalf("unacked skipped UIDs should include %s, got %q", u, detail)
		}
	}

	acked := AckSetFromRows([]store.AcknowledgedQuarantine{
		{ItemID: "b6d63f570568", Mailbox: "INBOX", UID: 15414},
		{ItemID: "f69ede0290e7", Mailbox: "INBOX", UID: 118126},
		{ItemID: "1121f5635e4b", Mailbox: "INBOX", UID: 119450},
	})
	if got := skippedDetail(cur, acked); got != "" {
		t.Fatalf("all three acknowledged, want empty detail, got %q", got)
	}
	if n := len(cur.Mailboxes["INBOX"].Poison); n != 3 {
		t.Fatalf("poison list pruned to %d, want 3", n)
	}
	for _, p := range cur.Mailboxes["INBOX"].Poison {
		if !p.Skipped {
			t.Fatalf("UID %d skipped flag cleared", p.UID)
		}
	}

	inbox := cur.Mailboxes["INBOX"]
	inbox.Poison = append(append([]PoisonUID{}, inbox.Poison...), PoisonUID{UID: 200001, Skipped: true})
	cur.Mailboxes["INBOX"] = inbox
	got := skippedDetail(cur, acked)
	if !strings.Contains(got, "INBOX/200001") || strings.Contains(got, "INBOX/15414") {
		t.Fatalf("want only the new UID, got %q", got)
	}
}

func TestSkippedDetailMatchesByItemIDAlone(t *testing.T) {
	cur := Cursor{Mailboxes: map[string]MailboxCursor{
		"INBOX": {UIDValidity: 1383598554, Poison: []PoisonUID{{UID: 15414, Skipped: true}}},
	}}
	acked := AckSetFromRows([]store.AcknowledgedQuarantine{{ItemID: "b6d63f570568"}})
	if got := skippedDetail(cur, acked); got != "" {
		t.Fatalf("item_id match should acknowledge, got %q", got)
	}
}
