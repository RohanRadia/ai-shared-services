package ingest_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-446: every error path of the runner (a failed land, a quarantined item,
// a quarantine halt, a halted source refusing to pull) logs and records mail
// by the 12-hex id only. Nothing it logs, returns or writes to source_health
// may hold an '@' or the Message-ID.

// mailbox emits email-shaped items the way the IMAP source does: source id
// "mid:<Message-ID>", quarantine key the Message-ID, mailbox and UID.
type mailbox struct {
	ids []string // Message-IDs without brackets
}

func (m *mailbox) Name() string { return "email" }

func (m *mailbox) Pull(ctx context.Context, cursor json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	start := 0
	if len(cursor) > 0 {
		if err := json.Unmarshal(cursor, &start); err != nil {
			return nil, err
		}
	}
	for i := start; i < len(m.ids); i++ {
		body, _ := json.Marshal(map[string]any{"message_id": "<" + m.ids[i] + ">", "subject": "loft project"})
		cur, _ := json.Marshal(i + 1)
		if err := emit(ctx, ingest.Item{
			SourceID: "mid:" + m.ids[i], ReceivedAt: time.Now().UTC(), Payload: body, Cursor: cur,
			QuarantineKey: m.ids[i], Mailbox: "INBOX", UID: uint32(10480 + i),
		}); err != nil {
			return nil, err
		}
	}
	out, _ := json.Marshal(len(m.ids))
	return out, nil
}

// poisonMessageID is a Message-ID too large for the source_id index
// (SQLSTATE 54000), shaped like a real one.
func poisonMessageID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 20000)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b) + ".aaeed00a@Nodemailer"
}

func TestRunnerLandFailureLogsNoMessageID(t *testing.T) {
	st := testutil.Store(t)
	logs := testutil.CaptureLogs(t)
	testutil.FailLanding(t, st)
	runner := &ingest.Runner{Store: st}
	err := runner.RunAll(context.Background(), &mailbox{ids: []string{testutil.MessageIDRaw}})
	if err == nil {
		t.Fatal("a failed land must fail the pull")
	}
	if !logs.Has(t, "source pull failed") {
		t.Fatalf("the failure was not logged: %s", logs)
	}
	ids := []string{testutil.MessageIDRaw, "Nodemailer", "1700000000000.aaeed00a"}
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), ids...)
	testutil.AssertNoIdentifiers(t, "returned error", err.Error(), ids...)
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), ids...)
	if !strings.Contains(logs.String(), ingest.QuarantineID(testutil.MessageIDRaw)) {
		t.Errorf("the log does not name the item by its 12-hex id: %s", logs)
	}
}

func TestRunnerQuarantineAndHaltLogNoMessageID(t *testing.T) {
	st := testutil.Store(t)
	logs := testutil.CaptureLogs(t)
	ctx := context.Background()
	runner := &ingest.Runner{Store: st}

	// One poison message among good ones: quarantined, logged, passed.
	one := poisonMessageID(t)
	if _, err := runner.RunCounted(ctx, &mailbox{ids: []string{testutil.MessageIDRaw, one, "1700000000001.bbeed00b@Nodemailer"}}); err != nil {
		t.Fatalf("one poison message failed the run: %v", err)
	}
	if !logs.Has(t, "ingest item quarantined") {
		t.Fatalf("quarantine not logged: %s", logs)
	}

	// Six in one run: the halt path, then the refusal on the next run.
	var many []string
	for range 6 {
		many = append(many, poisonMessageID(t))
	}
	mb := &mailbox{ids: many}
	_, haltErr := runner.RunCounted(ctx, mb)
	if haltErr == nil {
		t.Fatal("six quarantined items did not halt the source")
	}
	_, refuseErr := runner.RunCounted(ctx, mb)
	if refuseErr == nil {
		t.Fatal("a halted source pulled")
	}
	if !logs.Has(t, "ingest quarantine halt") {
		t.Fatalf("halt not logged: %s", logs)
	}

	ids := []string{testutil.MessageIDRaw, "Nodemailer", one[:64]}
	for _, m := range many {
		ids = append(ids, m[:64])
	}
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), ids...)
	testutil.AssertNoIdentifiers(t, "halt error", haltErr.Error(), ids...)
	testutil.AssertNoIdentifiers(t, "refusal error", refuseErr.Error(), ids...)
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), ids...)
}
