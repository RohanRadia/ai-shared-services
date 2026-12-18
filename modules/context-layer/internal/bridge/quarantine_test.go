package bridge

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-445 R3 (placeholder 14.12): a live WhatsApp message the database keeps
// refusing must not be redelivered forever, and a history-sync message that
// is refused (and can never be redelivered) must be recorded, not only
// logged.

const loftText = "see you at the loft"

func liveMessage(t *testing.T, id string) *events.Message {
	t.Helper()
	evt := &events.Message{Message: &waE2E.Message{Conversation: proto.String(loftText)}}
	evt.Info.Chat = mustJID(t, testutil.PhoneJID)
	evt.Info.Sender = mustJID(t, testutil.PhoneJID)
	evt.Info.ID = types.MessageID(id)
	evt.Info.Timestamp = time.Now()
	return evt
}

func quarantineRows(t *testing.T, st *store.Store) []store.Quarantine {
	t.Helper()
	q, err := st.ListQuarantine(context.Background(), "whatsapp")
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func whatsappHealth(t *testing.T, st *store.Store) store.Health {
	t.Helper()
	rows, err := st.ListHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rows {
		if h.Source == "whatsapp" {
			return h
		}
	}
	return store.Health{Source: "whatsapp"}
}

// quarantineRowText is every ingest_quarantine row as JSON, to check that no
// content or identifier is stored.
func quarantineRowText(t *testing.T, st *store.Store) string {
	t.Helper()
	var s string
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(row_to_json(q)::text, ' '), '') FROM ingest_quarantine q`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLiveMessageIsRedeliveredTwiceThenQuarantinedAndAckedOnTheThirdRefusal(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	ctx := context.Background()
	logs := testutil.CaptureLogs(t)
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	a := liveMessage(t, testutil.WAMessageID)
	b := liveMessage(t, "3EB0AAAAAAAAAAAAAAAA")

	// First and second refusal of A, with another message's refusal in
	// between: not acked, nothing quarantined. The count is per message.
	for i, evt := range []*events.Message{a, b, a} {
		if r.onEvent(ctx, nil, evt) {
			t.Fatalf("delivery %d: a refused message was acked before its third refusal", i+1)
		}
		if q := quarantineRows(t, st); len(q) != 0 {
			t.Fatalf("delivery %d: %d quarantined before the third refusal", i+1, len(q))
		}
	}
	if h := whatsappHealth(t, st); h.Quarantined != 0 {
		t.Fatalf("quarantined count = %d before any quarantine", h.Quarantined)
	}

	// Third refusal of A: recorded, counted, and acked so redelivery ends.
	if !r.onEvent(ctx, nil, a) {
		t.Fatal("the third refusal was not acked: WhatsApp would redeliver forever")
	}
	q := quarantineRows(t, st)
	if len(q) != 1 {
		t.Fatalf("quarantine rows = %d, want 1 (B was refused once only)", len(q))
	}
	if q[0].ItemID != sha12(testutil.WAMessageID) {
		t.Fatalf("quarantine id = %q, want SHA-256(message id)[:12]", q[0].ItemID)
	}
	if q[0].SQLState != "XX000" {
		t.Fatalf("code = %q, want the land error's SQLSTATE XX000", q[0].SQLState)
	}
	if h := whatsappHealth(t, st); h.Quarantined != 1 || h.QuarantineHaltedAt != nil {
		t.Fatalf("health = %+v, want quarantined 1 and no halt", h)
	}
	text := quarantineRowText(t, st)
	testutil.AssertNoIdentifiers(t, "ingest_quarantine", text, append(waIDs, loftText)...)
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), append(waIDs, loftText, "3EB0AAAAAAAAAAAAAAAA")...)
	if got := field(t, logs, "whatsapp_quarantined", "msg_hash"); got != sha12(testutil.WAMessageID) {
		t.Fatalf("quarantine log msg_hash = %v", got)
	}

	// B still needs its own three refusals.
	if r.onEvent(ctx, nil, b) {
		t.Fatal("B acked on its second refusal")
	}
	if !r.onEvent(ctx, nil, b) {
		t.Fatal("B not acked on its third refusal")
	}
	if h := whatsappHealth(t, st); h.Quarantined != 2 {
		t.Fatalf("quarantined = %d, want 2", h.Quarantined)
	}
}

func TestLiveRefusalIsNotAckedWhenTheQuarantineCannotBeRecorded(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	failQuarantine(t, st)
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	evt := liveMessage(t, testutil.WAMessageID)
	for i := 1; i <= 4; i++ {
		if r.onEvent(context.Background(), nil, evt) {
			t.Fatalf("refusal %d acked with no quarantine record: the message would be lost silently", i)
		}
	}
}

func TestMoreThanFiveLiveQuarantinesInAnHourHaltAndStopAcking(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	ctx := context.Background()
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	deliver3 := func(id string) bool {
		evt := liveMessage(t, id)
		var acked bool
		for i := 0; i < LiveRefusalLimit; i++ {
			acked = r.onEvent(ctx, nil, evt)
		}
		return acked
	}
	for k := 1; k <= 5; k++ {
		if !deliver3(fmt.Sprintf("3EB0%016d", k)) {
			t.Fatalf("live quarantine %d of 5 was not acked", k)
		}
	}
	if h := whatsappHealth(t, st); h.QuarantineHaltedAt != nil {
		t.Fatal("halted at five live quarantines; the bound is more than five")
	}
	if deliver3(fmt.Sprintf("3EB0%016d", 6)) {
		t.Fatal("the sixth live quarantine in an hour was acked: a systemic fault would be skipped silently")
	}
	h := whatsappHealth(t, st)
	if h.QuarantineHaltedAt == nil || h.Quarantined != 6 {
		t.Fatalf("health = %+v, want halted with quarantined 6", h)
	}
	// While halted a refused message is never acked (redelivered, as before R3).
	if deliver3(fmt.Sprintf("3EB0%016d", 7)) {
		t.Fatal("a refused message was acked while halted")
	}
	if h := whatsappHealth(t, st); h.Quarantined != 6 {
		t.Fatalf("quarantined = %d while halted, want 6 (nothing more passed)", h.Quarantined)
	}
}

// historyClient is a whatsmeow client on an unpaired session: ParseWebMessage
// fails for a message from me, which is a real parse failure.
func historyClient(t *testing.T) *whatsmeow.Client {
	t.Helper()
	container, err := OpenSession(context.Background(), filepath.Join(t.TempDir(), "wa"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = container.Close() })
	device, err := container.GetFirstDevice(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return whatsmeow.NewClient(device, newQuietLogger("whatsmeow"))
}

func historyMsg(chat, id string, fromMe bool, ts uint64) *waHistorySync.HistorySyncMsg {
	key := &waCommon.MessageKey{RemoteJID: proto.String(chat), FromMe: proto.Bool(fromMe), Participant: proto.String(testutil.PhoneJID)}
	if id != "" {
		key.ID = proto.String(id)
	}
	return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
		Key:              key,
		Participant:      proto.String(testutil.PhoneJID),
		MessageTimestamp: proto.Uint64(ts),
		Message:          &waE2E.Message{Conversation: proto.String(loftText)},
	}}
}

func historyEvent(convs ...*waHistorySync.Conversation) *events.HistorySync {
	return &events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: convs}}
}

func TestRefusedHistoryMessagesAreQuarantinedAndCounted(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	logs := testutil.CaptureLogs(t)
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	evt := historyEvent(&waHistorySync.Conversation{
		ID: proto.String(testutil.GroupJID),
		Messages: []*waHistorySync.HistorySyncMsg{
			historyMsg(testutil.GroupJID, testutil.WAMessageID, false, 1700000000),
			historyMsg(testutil.GroupJID, "3EB0BBBBBBBBBBBBBBBB", false, 1700000001),
		},
	})
	if !r.onEvent(context.Background(), historyClient(t), evt) {
		t.Fatal("history blob not acked although every refusal was recorded")
	}
	q := quarantineRows(t, st)
	if len(q) != 2 {
		t.Fatalf("quarantine rows = %d, want 2 (every refused history message; the first must not abort the rest)", len(q))
	}
	got := map[string]string{q[0].ItemID: q[0].SQLState, q[1].ItemID: q[1].SQLState}
	for _, id := range []string{testutil.WAMessageID, "3EB0BBBBBBBBBBBBBBBB"} {
		if got[sha12(id)] != "XX000" {
			t.Fatalf("quarantine = %v, want %s with SQLSTATE XX000", got, sha12(id))
		}
	}
	h := whatsappHealth(t, st)
	// Two of two is over the 1% bound, so the halt is set too (the bound
	// itself is tested below); the count is what observe shows.
	if h.Quarantined != 2 {
		t.Fatalf("health = %+v, want quarantined 2 (observe count)", h)
	}
	testutil.AssertNoIdentifiers(t, "ingest_quarantine", quarantineRowText(t, st), append(waIDs, loftText)...)
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), append(waIDs, loftText, "3EB0BBBBBBBBBBBBBBBB")...)
}

func TestUnparseableHistoryMessagesAreQuarantinedAsParse(t *testing.T) {
	st := testutil.Store(t) // landing works: only parsing fails
	logs := testutil.CaptureLogs(t)
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	badConv := "15550100999.1.2@s.whatsapp.net" // not a JID: too many dots
	evt := historyEvent(
		&waHistorySync.Conversation{
			ID: proto.String(testutil.GroupJID),
			Messages: []*waHistorySync.HistorySyncMsg{
				// From me on an unpaired device: ParseWebMessage fails.
				historyMsg(testutil.GroupJID, "3EB0FFFFFFFFFFFFFFFF", true, 1700000000),
				// No key id and unparseable: the id comes from the position.
				historyMsg(testutil.GroupJID, "", true, 1700000002),
				// Lands.
				historyMsg(testutil.GroupJID, testutil.WAMessageID, false, 1700000003),
			},
		},
		&waHistorySync.Conversation{
			ID:       proto.String(badConv),
			Messages: []*waHistorySync.HistorySyncMsg{historyMsg(badConv, "3EB0CCCCCCCCCCCCCCCC", false, 1700000004)},
		},
	)
	if !r.onEvent(context.Background(), historyClient(t), evt) {
		t.Fatal("history blob not acked")
	}
	if _, err := st.RawBySourceID(context.Background(), "whatsapp", testutil.GroupJID+"/"+testutil.WAMessageID); err != nil {
		t.Fatalf("the parseable message did not land: %v", err)
	}
	q := quarantineRows(t, st)
	if len(q) != 3 {
		t.Fatalf("quarantine rows = %d, want 3 (two parse failures and the bad conversation's message)", len(q))
	}
	ids := map[string]bool{}
	for _, row := range q {
		if row.SQLState != QuarantineKindParse {
			t.Fatalf("code = %q, want %s", row.SQLState, QuarantineKindParse)
		}
		if len(row.ItemID) != 12 {
			t.Fatalf("id %q is not 12 hex", row.ItemID)
		}
		ids[row.ItemID] = true
	}
	for _, id := range []string{"3EB0FFFFFFFFFFFFFFFF", "3EB0CCCCCCCCCCCCCCCC"} {
		if !ids[sha12(id)] {
			t.Fatalf("no quarantine under SHA-256(key id)[:12] for a keyed message: %v", ids)
		}
	}
	if h := whatsappHealth(t, st); h.Quarantined != 3 {
		t.Fatalf("quarantined = %d, want 3", h.Quarantined)
	}
	testutil.AssertNoIdentifiers(t, "ingest_quarantine", quarantineRowText(t, st), append(waIDs, loftText, badConv, "15550100999")...)
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(),
		append(waIDs, loftText, badConv, "15550100999", "3EB0FFFFFFFFFFFFFFFF", "3EB0CCCCCCCCCCCCCCCC")...)
	if strings.Count(logs.String(), `"whatsapp_quarantined"`) != 3 {
		t.Fatalf("want one whatsapp_quarantined line per message: %s", logs)
	}
}

func TestHistoryRefusalIsNotAckedWhenTheQuarantineCannotBeRecorded(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	failQuarantine(t, st)
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	evt := historyEvent(&waHistorySync.Conversation{
		ID:       proto.String(testutil.GroupJID),
		Messages: []*waHistorySync.HistorySyncMsg{historyMsg(testutil.GroupJID, testutil.WAMessageID, false, 1700000000)},
	})
	if r.onEvent(context.Background(), historyClient(t), evt) {
		t.Fatal("history refusal acked with no quarantine record")
	}
	if h := whatsappHealth(t, st); h.Status != "error" {
		t.Fatalf("status = %q, want error (the failure must be visible, not only logged)", h.Status)
	}
}

func TestOneRefusalInAHistoryBlobDoesNotHaltButMoreThanFiveDoAndLandingContinues(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	client := historyClient(t)
	blob := func(prefix string, good, bad int) *events.HistorySync {
		var msgs []*waHistorySync.HistorySyncMsg
		for i := 0; i < bad; i++ {
			msgs = append(msgs, historyMsg(testutil.GroupJID, fmt.Sprintf("3EB0%s%014d", prefix, i), true, uint64(1700000000+i)))
		}
		for i := 0; i < good; i++ {
			msgs = append(msgs, historyMsg(testutil.GroupJID, fmt.Sprintf("3EB1%s%014d", prefix, i), false, uint64(1700001000+i)))
		}
		return historyEvent(&waHistorySync.Conversation{ID: proto.String(testutil.GroupJID), Messages: msgs})
	}
	// One unparseable message in a blob of one: quarantined, no halt.
	if !r.onEvent(ctx, client, blob("AA", 0, 1)) {
		t.Fatal("blob not acked")
	}
	if h := whatsappHealth(t, st); h.Quarantined != 1 || h.QuarantineHaltedAt != nil {
		t.Fatalf("health = %+v, want quarantined 1, no halt", h)
	}

	// Six refused among many: the halt is set, but the blob is one-shot, so
	// every good message after them still lands and every refusal is recorded.
	if !r.onEvent(ctx, client, blob("BB", 20, 6)) {
		t.Fatal("blob not acked")
	}
	h := whatsappHealth(t, st)
	if h.QuarantineHaltedAt == nil || h.Quarantined != 7 {
		t.Fatalf("health = %+v, want halted with quarantined 7", h)
	}
	var landed int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM raw_items WHERE source = 'whatsapp'`).Scan(&landed); err != nil {
		t.Fatal(err)
	}
	if landed != 20 {
		t.Fatalf("landed = %d, want 20 (a halt must not drop the rest of a one-shot blob)", landed)
	}
}

// failQuarantine makes every ingest_quarantine write fail.
func failQuarantine(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Pool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION test_fail_quarantine_fn() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'quarantine unavailable' USING ERRCODE = 'XX000';
		END $$;
		DROP TRIGGER IF EXISTS test_fail_quarantine ON ingest_quarantine;
		CREATE TRIGGER test_fail_quarantine BEFORE INSERT OR UPDATE ON ingest_quarantine
			FOR EACH ROW EXECUTE FUNCTION test_fail_quarantine_fn();
	`); err != nil {
		t.Fatalf("install quarantine failure: %v", err)
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `
			DROP TRIGGER IF EXISTS test_fail_quarantine ON ingest_quarantine;
			DROP FUNCTION IF EXISTS test_fail_quarantine_fn();
		`)
	})
}
