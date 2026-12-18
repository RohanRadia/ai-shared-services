package imap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-446, end to end with the real IMAP source, the real runner, the IDLE
// supervisor and Postgres. The live journal line was
//   "imap idle session ended" err="imap delta (connect): email: land
//   email/mid:<Message-ID>: ERROR: ..."
// The same failure must now name the message by its 12-hex id only.

func nodemailerMessage(_ uint32, messageID string) string {
	return "Subject: invoice 4711\r\nMessage-ID: " + messageID + "\r\n"
}

var mailIDs = []string{testutil.MessageIDRaw, "Nodemailer", "1700000000000.aaeed00a"}

func TestIdleSessionLandFailureLogsNoMessageID(t *testing.T) {
	st := testutil.Store(t)
	logs := testutil.CaptureLogs(t)
	testutil.FailLanding(t, st)
	srv := newIdleServer(t, rawMessage(10482, nodemailerMessage(10482, testutil.MessageID), "body"))
	src := &Source{Username: "owner@local", Password: "localdev", Mailboxes: []string{"INBOX"}, Dial: srv.dial}
	runner := &ingest.Runner{Store: st}
	i := NewIdler(src, func(ctx context.Context) error { return runner.Run(ctx, src) })
	i.Health = st
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Stop after the first restart wait: one failed session is the path.
	sl := &sleepLog{cancel: cancel, stopAt: 1}
	i.Sleep = sl.sleep
	done := make(chan error, 1)
	go func() { done <- i.Run(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("idler did not stop")
	}

	if !logs.Has(t, "imap idle session ended") {
		t.Fatalf("the failed session was not logged: %s", logs)
	}
	out := logs.String()
	testutil.AssertNoIdentifiers(t, "slog output", out, mailIDs...)
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), mailIDs...)
	if !strings.Contains(out, "land email/"+ingest.QuarantineID(testutil.MessageIDRaw)) {
		t.Errorf("the session error does not name the message by SHA-256(Message-ID)[:12]: %s", out)
	}
}

func TestMailPullErrorPathsLogNoMessageID(t *testing.T) {
	b := make([]byte, 20000)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	huge := hex.EncodeToString(b) + ".aaeed00a@Nodemailer"
	st := testutil.Store(t)
	mb := &memory.Mailbox{Messages: []*memory.Message{
		rawMessage(10481, nodemailerMessage(10481, "<1700000000001.bbeed00b@Nodemailer>"), "a"),
		// Poison: quarantined (SQLSTATE 54000), logged with the 12-hex id.
		rawMessage(10482, nodemailerMessage(10482, "<"+huge+">"), "b"),
		rawMessage(10483, nodemailerMessage(10483, testutil.MessageID), "c"),
	}}
	addr := serveIMAP(t, "owner@local", "localdev", mb)
	src := &Source{
		Username: "owner@local", Password: "localdev", Mailboxes: []string{"INBOX"},
		Dial: func(context.Context) (*client.Client, error) { return client.Dial(addr) },
	}
	runner := &ingest.Runner{Store: st}
	logs := testutil.CaptureLogs(t)
	ctx := context.Background()
	if err := runner.RunAll(ctx, src); err != nil {
		t.Fatalf("quarantine run: %v", err)
	}
	if !logs.Has(t, "ingest item quarantined") {
		t.Fatalf("quarantine not logged: %s", logs)
	}
	// Then a new message whose land fails outright: the pull fails and logs.
	testutil.FailLanding(t, st)
	mb.Messages = append(mb.Messages, rawMessage(10484, nodemailerMessage(10484, "<1700000000002.cceed00c@Nodemailer>"), "d"))
	err := runner.RunAll(ctx, src)
	if err == nil {
		t.Fatal("a failed land must fail the pull")
	}
	if !logs.Has(t, "source pull failed") {
		t.Fatalf("pull failure not logged: %s", logs)
	}
	ids := append([]string{huge[:64], "1700000000002.cceed00c", "1700000000001.bbeed00b"}, mailIDs...)
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), ids...)
	testutil.AssertNoIdentifiers(t, "returned error", err.Error(), ids...)
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), ids...)
}
