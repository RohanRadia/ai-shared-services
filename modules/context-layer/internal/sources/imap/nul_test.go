package imap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-445 end to end: real IMAP fixture, real runner, real Postgres. One
// message with a NUL used to fail its land with SQLSTATE 22P05 and hold the
// whole mailbox at the checkpoint.

func rawMessage(uid uint32, headers, body string) *memory.Message {
	raw := "From: Anand Shah <anand@example.com>\r\n" +
		"To: Context Owner <owner@example.com>\r\n" +
		"Date: Wed, 18 Nov 2026 14:10:00 +0000\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		headers +
		"\r\n" + body + "\r\n"
	return &memory.Message{Uid: uid, Date: time.Date(2026, 11, 18, 14, 10, 0, 0, time.UTC), Size: uint32(len(raw)), Body: []byte(raw)}
}

func mailRig(t *testing.T, msgs ...*memory.Message) (*store.Store, *Source, *ingest.Runner) {
	t.Helper()
	st := testutil.Store(t)
	addr := serveIMAP(t, "owner@local", "localdev", &memory.Mailbox{Messages: msgs})
	src := &Source{
		Username: "owner@local", Password: "localdev", Mailboxes: []string{"INBOX"},
		Dial: func(context.Context) (*client.Client, error) { return client.Dial(addr) },
	}
	return st, src, &ingest.Runner{Store: st}
}

func landedEmail(t *testing.T, st *store.Store, sourceID string) payload.Email {
	t.Helper()
	var raw []byte
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT payload::text FROM raw_items WHERE source = 'email' AND source_id = $1`, sourceID).Scan(&raw); err != nil {
		t.Fatalf("email %q not landed: %v", sourceID, err)
	}
	var e payload.Email
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func emailCheckpointUID(t *testing.T, st *store.Store) uint32 {
	t.Helper()
	raw, err := st.GetCheckpoint(context.Background(), "email")
	if err != nil {
		t.Fatal(err)
	}
	return decodeCursor(t, raw).Mailboxes["INBOX"].UID
}

func TestNULInSubjectBodyAndHeadersLandsAndReLandIsANoop(t *testing.T) {
	st, src, runner := mailRig(t,
		rawMessage(10, "Subject: before\x00after\r\nMessage-ID: <nul-subject@example.com>\r\n", "plain body"),
		rawMessage(20, "Subject: body nul\r\nMessage-ID: <nul-body@example.com>\r\n", "line one\x00line two"),
		rawMessage(30, "Subject: header nul\r\nMessage-ID: <nul-header@example.com>\r\nCc: =?utf-8?q?Bad=00Name?= <cc@example.com>\r\n", "ok"),
		rawMessage(40, "Subject: id nul\r\nMessage-ID: <nul\x00id@example.com>\r\n", "ok"),
		rawMessage(50, "Subject: clean\r\nMessage-ID: <clean@example.com>\r\n", "clean body"),
		// An encoded surrogate (CESU-8 style) in the body and a NUL in an
		// encoded-word subject.
		rawMessage(60, "Subject: =?utf-8?q?enc=00word?=\r\nMessage-ID: <surrogate@example.com>\r\n", "x\xed\xa0\x80y"),
	)
	ctx := context.Background()
	landed, err := runner.RunCounted(ctx, src)
	if err != nil {
		t.Fatalf("pull with NUL-bearing mail failed: %v", err)
	}
	if landed != 6 {
		t.Fatalf("landed = %d, want 6", landed)
	}
	if uid := emailCheckpointUID(t, st); uid != 60 {
		t.Fatalf("checkpoint UID = %d, want 60", uid)
	}
	if e := landedEmail(t, st, "mid:nul-subject@example.com"); e.Subject != "before\uFFFDafter" {
		t.Fatalf("subject = %q, want the NUL as U+FFFD", e.Subject)
	}
	if e := landedEmail(t, st, "mid:nul-body@example.com"); !strings.Contains(e.Body, "line one\uFFFDline two") {
		t.Fatalf("body = %q, want the NUL as U+FFFD", e.Body)
	}
	e := landedEmail(t, st, "mid:nul-header@example.com")
	if len(e.Cc) != 1 || e.Cc[0].Name != "Bad\uFFFDName" {
		t.Fatalf("cc = %+v, want the NUL in the display name as U+FFFD", e.Cc)
	}
	// A Message-ID header with a raw NUL does not parse, so the message falls
	// back to its mailbox/UIDVALIDITY/UID id and still lands.
	if e := landedEmail(t, st, "INBOX:1:40"); e.UID != 40 || e.Subject != "id nul" {
		t.Fatalf("NUL Message-ID mail landed as %+v", e)
	}
	if e := landedEmail(t, st, "mid:surrogate@example.com"); e.Subject != "enc\uFFFDword" || !strings.Contains(e.Body, "x\uFFFD") {
		t.Fatalf("subject %q body %q: want U+FFFD for the NUL and the surrogate", e.Subject, e.Body)
	}
	if q, _ := st.ListQuarantine(ctx, "email"); len(q) != 0 {
		t.Fatalf("sanitisable mail was quarantined: %+v", q)
	}

	// Mark everything processed, then read the whole mailbox again. The hash
	// is over the raw message, so nothing changes and nothing is re-queued.
	if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET process_status = 'done'`); err != nil {
		t.Fatal(err)
	}
	src.Rescan = true
	again, err := runner.RunCounted(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Fatalf("re-landing the same mail changed %d rows, want 0", again)
	}
	var pending int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM raw_items WHERE process_status <> 'done'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("%d rows reset to pending by a no-op re-land", pending)
	}
}

func TestPoisonMailMidBatchIsQuarantinedAndLaterUIDsLand(t *testing.T) {
	// A Message-ID too large for the source_id index: the database refuses
	// the row even after sanitising (SQLSTATE 54000).
	b := make([]byte, 20000)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	hugeID := hex.EncodeToString(b) + "@example.com"
	st, src, runner := mailRig(t,
		rawMessage(10, "Subject: first\r\nMessage-ID: <first@example.com>\r\n", "a"),
		rawMessage(20, "Subject: poison\r\nMessage-ID: <"+hugeID+">\r\n", "b"),
		rawMessage(30, "Subject: third\r\nMessage-ID: <third@example.com>\r\n", "c"),
		rawMessage(40, "Subject: fourth\r\nMessage-ID: <fourth@example.com>\r\n", "d"),
	)
	ctx := context.Background()
	landed, err := runner.RunCounted(ctx, src)
	if err != nil {
		t.Fatalf("one poison message failed the mailbox: %v", err)
	}
	if landed != 3 {
		t.Fatalf("landed = %d, want 3", landed)
	}
	for _, id := range []string{"mid:third@example.com", "mid:fourth@example.com"} {
		landedEmail(t, st, id)
	}
	if uid := emailCheckpointUID(t, st); uid != 40 {
		t.Fatalf("checkpoint UID = %d, want 40 (past the poison UID 20)", uid)
	}
	q, err := st.ListQuarantine(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 {
		t.Fatalf("quarantine = %+v, want one row", q)
	}
	if q[0].ItemID != ingest.QuarantineID(hugeID) || q[0].Mailbox != "INBOX" || q[0].UID != 20 || q[0].SQLState != "54000" {
		t.Fatalf("quarantine row = %+v, want id SHA-256(Message-ID)[:12], INBOX, 20, 54000", q[0])
	}
	rows, err := st.ListHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != "ok" || rows[0].Quarantined != 1 {
		t.Fatalf("health = %+v, want email ok with quarantined 1", rows)
	}
	// The next delta does not try UID 20 again.
	if n, err := runner.RunCounted(ctx, src); err != nil || n != 0 {
		t.Fatalf("second delta: landed %d, err %v", n, err)
	}
}
