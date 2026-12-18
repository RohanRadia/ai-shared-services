package imap

import (
	"encoding/json"
	"testing"
)

func TestUIDSetAfter(t *testing.T) {
	set, ok := uidSetAfter(0)
	if !ok || set.String() != "1:*" {
		t.Fatalf("uidSetAfter(0) = %q, %v", set, ok)
	}
	set, ok = uidSetAfter(400)
	if !ok || set.String() != "401:*" {
		t.Fatalf("uidSetAfter(400) = %q, %v", set, ok)
	}
	if _, ok := uidSetAfter(^uint32(0)); ok {
		t.Fatal("uidSetAfter(max) should be empty")
	}
}

func TestUIDsNewerThan(t *testing.T) {
	got := uidsNewerThan([]uint32{2500, 50, 2500, 0, 400}, 400)
	want := []uint32{2500}
	if len(got) != len(want) || got[0] != 2500 {
		t.Fatalf("uidsNewerThan = %v, want %v", got, want)
	}
	// RFC 3501: n:* may echo the highest UID even when it is below n.
	if got := uidsNewerThan([]uint32{2500}, 2500); len(got) != 0 {
		t.Fatalf("caught-up search echoed %v", got)
	}
	if got := uidsNewerThan(nil, 0); got != nil {
		t.Fatalf("nil search = %v", got)
	}
}

func TestChunkUIDs(t *testing.T) {
	parts := chunkUIDs([]uint32{50, 900, 2500}, 1)
	if len(parts) != 3 || parts[0][0] != 50 || parts[2][0] != 2500 {
		t.Fatalf("chunks = %v", parts)
	}
	parts = chunkUIDs([]uint32{50, 900}, 200)
	if len(parts) != 1 || len(parts[0]) != 2 {
		t.Fatalf("single chunk = %v", parts)
	}
}

func TestZeroUIDsKeepsValidity(t *testing.T) {
	raw := []byte(`{"mailboxes":{"INBOX":{"uid_validity":9,"uid":400,"modseq":3},"Sent":{"uid_validity":2,"uid":8}}}`)
	out, err := ZeroUIDs(raw)
	if err != nil {
		t.Fatal(err)
	}
	var cur Cursor
	if err := json.Unmarshal(out, &cur); err != nil {
		t.Fatal(err)
	}
	inbox := cur.Mailboxes["INBOX"]
	if inbox.UID != 0 || inbox.UIDValidity != 9 || inbox.ModSeq != 3 {
		t.Fatalf("INBOX = %+v", inbox)
	}
	sent := cur.Mailboxes["Sent"]
	if sent.UID != 0 || sent.UIDValidity != 2 {
		t.Fatalf("Sent = %+v", sent)
	}
	if out, err := ZeroUIDs(nil); err != nil || len(out) != 0 {
		t.Fatalf("empty = %s, %v", out, err)
	}
}
