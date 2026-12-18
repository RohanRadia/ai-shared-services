package imap

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/backend/memory"

	"github.com/example-org/ai-context-layer/internal/store"
)

// c-14: a message FETCH returned but that cannot be parsed (an unknown charset
// such as utf-32) used to abort the pull, so catch-up never finished and the
// poison clock never ran. It is now quarantined as PARSE and the pull goes on.

// badCharsetMessage is a message go-message refuses: the Content-Type names a
// charset it cannot decode. messageID may be empty for a message without one.
func badCharsetMessage(uid uint32, messageID string) *memory.Message {
	raw := "From: Anand Shah <anand@example.com>\r\n" +
		"To: Context Owner <owner@example.com>\r\n" +
		"Date: Wed, 18 Nov 2026 14:10:00 +0000\r\n" +
		"Subject: wide\r\n"
	if messageID != "" {
		raw += "Message-ID: <" + messageID + ">\r\n"
	}
	raw += "Content-Type: text/plain; charset=\"utf-32\"\r\n\r\nbody\r\n"
	return &memory.Message{Uid: uid, Date: time.Date(2026, 11, 18, 14, 10, 0, 0, time.UTC), Size: uint32(len(raw)), Body: []byte(raw)}
}

func goodMessage(uid uint32, id string) *memory.Message {
	return rawMessage(uid, "Subject: ok\r\nMessage-ID: <"+id+">\r\n", "fine")
}

func emailQuarantined(t *testing.T, st *store.Store) int64 {
	t.Helper()
	for _, h := range mustHealth(t, st) {
		if h.Source == "email" {
			return h.Quarantined
		}
	}
	return -1
}

func TestUnparseableMessageIsQuarantinedAsPARSEAndLaterMailLands(t *testing.T) {
	st, src, runner := mailRig(t,
		goodMessage(10, "first@example.com"),
		badCharsetMessage(20, "wide-one@example.com"),
		goodMessage(30, "third@example.com"),
	)
	ctx := context.Background()
	landed, err := runner.RunCounted(ctx, src)
	if err != nil {
		t.Fatalf("one unparseable message failed the pull: %v", err)
	}
	if landed != 2 {
		t.Fatalf("landed = %d, want 2", landed)
	}
	landedEmail(t, st, "mid:first@example.com")
	landedEmail(t, st, "mid:third@example.com")
	var rows int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM raw_items WHERE source = 'email'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("raw_items = %d, want 2 (the unparseable message must not be landed)", rows)
	}
	q, err := st.ListQuarantine(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 {
		t.Fatalf("quarantine rows = %+v, want exactly one", q)
	}
	if q[0].SQLState != "PARSE" || q[0].Mailbox != "INBOX" || q[0].UID != 20 {
		t.Fatalf("quarantine row = %+v, want PARSE / INBOX / 20", q[0])
	}
	if len(q[0].ItemID) != 12 {
		t.Fatalf("item id %q is not 12 hex", q[0].ItemID)
	}
	if got := emailQuarantined(t, st); got != 1 {
		t.Fatalf("source_health.quarantined = %d, want 1", got)
	}
	// A clean pull must be a recorded success so observe can pass.
	for _, h := range mustHealth(t, st) {
		if h.Source == "email" && h.Status != "ok" {
			t.Fatalf("email health = %+v, want ok", h)
		}
	}
	if uid := emailCheckpointUID(t, st); uid != 30 {
		t.Fatalf("cursor UID = %d, want 30", uid)
	}
	// The next session does not meet the bad message again.
	if n, err := runner.RunCounted(ctx, src); err != nil || n != 0 {
		t.Fatalf("second pull: landed %d err %v", n, err)
	}
	if got := emailQuarantined(t, st); got != 1 {
		t.Fatalf("quarantined = %d after a second pull, want still 1", got)
	}
}

func TestUnparseableMessageWithEnvelopeMessageIDIsQuarantinedUnderItsHash(t *testing.T) {
	st, src, runner := mailRig(t, badCharsetMessage(20, "wide-two@example.com"))
	if _, err := runner.RunCounted(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	q, _ := st.ListQuarantine(context.Background(), "email")
	if len(q) != 1 {
		t.Fatalf("quarantine = %+v", q)
	}
	if want := store.ShortHash("wide-two@example.com"); q[0].ItemID != want {
		t.Fatalf("id = %q, want SHA-256(Message-ID)[:12] = %q", q[0].ItemID, want)
	}
	if other := store.ShortHash(PoisonKey("INBOX", 1, 20)); q[0].ItemID == other {
		t.Fatalf("id used the mailbox/UID key although the envelope had a Message-ID")
	}
}

func TestUnparseableMessageWithoutMessageIDUsesMailboxUIDKey(t *testing.T) {
	st, src, runner := mailRig(t, badCharsetMessage(20, ""))
	if _, err := runner.RunCounted(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	raw, err := st.GetCheckpoint(context.Background(), "email")
	if err != nil {
		t.Fatal(err)
	}
	uv := decodeCursor(t, raw).Mailboxes["INBOX"].UIDValidity
	q, _ := st.ListQuarantine(context.Background(), "email")
	if len(q) != 1 {
		t.Fatalf("quarantine = %+v", q)
	}
	want := store.ShortHash(fmt.Sprintf("INBOX/%d/20", uv))
	if q[0].ItemID != want || q[0].SQLState != "PARSE" {
		t.Fatalf("row = %+v, want id %q PARSE", q[0], want)
	}
}

// manyGoodThenBad builds 600 good messages (so the 1% rule cannot fire) and
// then n unparseable ones at UIDs 1001...
func manyGoodThenBad(n int) []*memory.Message {
	var msgs []*memory.Message
	for i := uint32(1); i <= 600; i++ {
		msgs = append(msgs, goodMessage(i, fmt.Sprintf("ok%d@example.com", i)))
	}
	for i := 1; i <= n; i++ {
		msgs = append(msgs, badCharsetMessage(uint32(1000+i), fmt.Sprintf("bad%d@example.com", i)))
	}
	return msgs
}

func TestSixUnparseableMessagesInOneRunHaltTheSource(t *testing.T) {
	st, src, runner := mailRig(t, manyGoodThenBad(6)...)
	ctx := context.Background()
	_, err := runner.RunCounted(ctx, src)
	if err == nil || !strings.Contains(err.Error(), "quarantine_halt") {
		t.Fatalf("err = %v, want quarantine_halt", err)
	}
	if h, _ := st.QuarantineHaltedAt(ctx, "email"); h == nil {
		t.Fatal("source not halted after 6 unparseable messages")
	}
	if uid := emailCheckpointUID(t, st); uid != 1005 {
		t.Fatalf("cursor UID = %d, want 1005 (stays before the tripping message)", uid)
	}
}

func TestFiveUnparseableMessagesDoNotHalt(t *testing.T) {
	st, src, runner := mailRig(t, manyGoodThenBad(5)...)
	if _, err := runner.RunCounted(context.Background(), src); err != nil {
		t.Fatalf("5 unparseable of 605 should not halt: %v", err)
	}
	if got := emailQuarantined(t, st); got != 5 {
		t.Fatalf("quarantined = %d, want 5", got)
	}
}

// A failed quarantine write must not move the durable cursor past the message.
func TestFailedParseQuarantineWriteDoesNotAdvanceCursor(t *testing.T) {
	st, src, runner := mailRig(t,
		goodMessage(10, "first@example.com"),
		badCharsetMessage(20, "wide-three@example.com"),
		goodMessage(30, "third@example.com"),
	)
	ctx := context.Background()
	for _, stmt := range []string{
		`CREATE FUNCTION refuse_quarantine() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused' USING ERRCODE = '08006'; END $$`,
		`CREATE TRIGGER refuse_quarantine BEFORE INSERT ON ingest_quarantine FOR EACH ROW EXECUTE FUNCTION refuse_quarantine()`,
	} {
		if _, err := st.Pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS refuse_quarantine ON ingest_quarantine`)
		_, _ = st.Pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS refuse_quarantine()`)
	})
	if _, err := runner.RunCounted(ctx, src); err == nil {
		t.Fatal("pull succeeded although the quarantine record could not be written")
	}
	if uid := emailCheckpointUID(t, st); uid != 10 {
		t.Fatalf("cursor UID = %d, want 10: it must stay before the unrecorded message", uid)
	}
	if _, err := st.RawBySourceID(ctx, "email", "mid:third@example.com"); err == nil {
		t.Fatal("a later message landed past an unrecorded unparseable one")
	}
}
