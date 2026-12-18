package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	signallog "go.mau.fi/libsignal/logger"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-446: no WhatsApp log line may carry a chat JID, a sender JID, a phone
// number, a message id, or a hash of a JID (phone JIDs are enumerable). A
// log line says the chat kind and the 12-hex message hash, nothing more.
// whatsmeow's and libsignal's own log output must be JSON through slog and
// redacted the same way.

var waIDs = []string{
	testutil.PhoneJID, testutil.PhoneNumber, testutil.GroupJID, testutil.GroupNumber, testutil.WAMessageID,
	"s.whatsapp.net", "g.us",
	sha12(testutil.PhoneJID), sha12(testutil.GroupJID), sha12(testutil.PhoneNumber),
}

func sha12(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

func mustJID(t *testing.T, s string) types.JID {
	t.Helper()
	j, err := types.ParseJID(s)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// field returns the value of key in the first record with message msg.
func field(t *testing.T, logs *testutil.LogCapture, msg, key string) any {
	t.Helper()
	for _, m := range logs.Lines(t) {
		if m["msg"] == msg {
			return m[key]
		}
	}
	t.Fatalf("no %q record in %s", msg, logs)
	return nil
}

func TestLiveMessageLandFailureLogsChatKindAndMessageHashOnly(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	for _, tc := range []struct{ chat, kind string }{{testutil.PhoneJID, "dm"}, {testutil.GroupJID, "group"}} {
		logs := testutil.CaptureLogs(t)
		r := &Runner{Store: st, SessionDir: t.TempDir()}
		evt := &events.Message{Message: &waE2E.Message{Conversation: proto.String("see you at the loft")}}
		evt.Info.Chat = mustJID(t, tc.chat)
		evt.Info.Sender = mustJID(t, testutil.PhoneJID)
		evt.Info.IsGroup = tc.kind == "group"
		evt.Info.ID = testutil.WAMessageID
		evt.Info.Timestamp = time.Now()
		if r.onEvent(context.Background(), nil, evt) {
			t.Fatal("a failed land must not be acked")
		}
		testutil.AssertNoIdentifiers(t, "slog output", logs.String(), waIDs...)
		if got := field(t, logs, "whatsapp_land_failed", "chat"); got != tc.kind {
			t.Errorf("chat kind = %v, want %s", got, tc.kind)
		}
		if got := field(t, logs, "whatsapp_land_failed", "msg_hash"); got != sha12(testutil.WAMessageID) {
			t.Errorf("msg_hash = %v, want SHA-256(message id)[:12]", got)
		}
	}
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), waIDs...)
}

func TestHistorySyncFailuresLogChatKindAndMessageHashOnly(t *testing.T) {
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	container, err := OpenSession(context.Background(), filepath.Join(t.TempDir(), "wa"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = container.Close() })
	device, err := container.GetFirstDevice(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	client := whatsmeow.NewClient(device, newQuietLogger("whatsmeow"))
	msg := func(id string, fromMe bool) *waHistorySync.HistorySyncMsg {
		return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
			Key: &waCommon.MessageKey{
				RemoteJID: proto.String(testutil.GroupJID), FromMe: proto.Bool(fromMe),
				ID: proto.String(id), Participant: proto.String(testutil.PhoneJID),
			},
			Participant:      proto.String(testutil.PhoneJID),
			MessageTimestamp: proto.Uint64(1700000000),
			Message:          &waE2E.Message{Conversation: proto.String("loft project")},
		}}
	}
	evt := &events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{
		ID: proto.String(testutil.GroupJID),
		Messages: []*waHistorySync.HistorySyncMsg{
			// From me on an unpaired device: ParseWebMessage fails.
			msg("3EB0FFFFFFFFFFFFFFFF", true),
			// Parses, then the land fails.
			msg(testutil.WAMessageID, false),
		},
	}}}}
	logs := testutil.CaptureLogs(t)
	r := &Runner{Store: st, SessionDir: t.TempDir()}
	// Both refusals are quarantined (SA-445 R3), so the blob is acked.
	if !r.onEvent(context.Background(), client, evt) {
		t.Fatal("a history blob whose refusals were all quarantined was not acked")
	}
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), append(waIDs, "3EB0FFFFFFFFFFFFFFFF")...)
	if got := field(t, logs, "whatsapp_history_parse_failed", "chat"); got != "group" {
		t.Fatalf("parse failure chat kind = %v", got)
	}
	if got := field(t, logs, "whatsapp_history_message_land_failed", "msg_hash"); got != sha12(testutil.WAMessageID) {
		t.Fatalf("history land failure msg_hash = %v", got)
	}
	if got := field(t, logs, "whatsapp_quarantined", "chat"); got != "group" {
		t.Fatalf("quarantine chat kind = %v", got)
	}
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), waIDs...)
}

func TestWhatsmeowLoggerIsRedactedJSON(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	l := newQuietLogger("whatsmeow").Sub("Client")
	// Format strings seen in the live journal, with real-shaped arguments.
	l.Warnf("Ignoring message %s from %s: %v", testutil.WAMessageID, testutil.PhoneJID, errors.New("untrusted identity "+testutil.PhoneJID))
	l.Errorf("Failed to decrypt message %s in %s", testutil.WAMessageID, testutil.GroupJID)
	// A caller that formats before logging puts identifiers in the format.
	pre := fmt.Sprintf("Failed to handle retry receipt for %s/%s from %s", testutil.GroupJID, testutil.WAMessageID, testutil.PhoneJID)
	l.Errorf(pre, []any{}...)
	testutil.AssertNoIdentifiers(t, "whatsmeow log", logs.String(), waIDs...)
	lines := logs.Lines(t) // fails on a non-JSON line
	if len(lines) != 3 {
		t.Fatalf("want 3 JSON records, got %d: %s", len(lines), logs)
	}
	for _, m := range lines {
		if m["msg"] != "whatsmeow" || m["format"] == nil {
			t.Fatalf("record %v: want msg=whatsmeow and the redacted format", m)
		}
	}
	if field(t, logs, "whatsmeow", "format") != "Ignoring message %s from %s: %v" {
		t.Fatalf("the constant format string should survive: %s", logs)
	}
}

func TestLibsignalLogsAreRedactedJSONNotStdout(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	// The live journal line: "[ERROR] <ts> SessionCipher.go:313 ▶ Unable to
	// get or create message keys: ..." printed raw to stdout. The signal
	// address is the phone number plus a device id.
	signallog.Error("Unable to get or create message keys: ", errors.New("no session for "+testutil.PhoneNumber+".0 ("+testutil.PhoneJID+")"))
	signallog.Warning("Untrusted identity for ", testutil.PhoneNumber+".0")
	os.Stdout = stdout
	_ = w.Close()
	raw, _ := io.ReadAll(r)
	testutil.AssertNoIdentifiers(t, "libsignal stdout", string(raw), waIDs...)
	if len(raw) != 0 {
		t.Fatalf("libsignal wrote to stdout instead of JSON through slog: %q", raw)
	}
	testutil.AssertNoIdentifiers(t, "libsignal log", logs.String(), waIDs...)
	if got := field(t, logs, "libsignal", "format"); got != "Unable to get or create message keys" {
		t.Fatalf("format = %v", got)
	}
}

func TestRedactDropsIdentifierShapedTokens(t *testing.T) {
	for _, in := range []string{
		testutil.PhoneJID, testutil.GroupJID, testutil.PhoneNumber + ".0", testutil.WAMessageID,
		"15550100123:12@s.whatsapp.net", "123456789012345@lid", testutil.MessageID,
	} {
		if got := Redact("failed for " + in + " now"); got != "failed for [redacted] now" {
			t.Errorf("Redact(%q) = %q", in, got)
		}
	}
	if got := Redact("Ignoring message %s from %s: %v"); got != "Ignoring message %s from %s: %v" {
		t.Errorf("plain format changed: %q", got)
	}
}

func TestChatKind(t *testing.T) {
	for jid, want := range map[string]string{
		testutil.PhoneJID:            "dm",
		"123456789012345@lid":        "dm",
		testutil.GroupJID:            "group",
		"status@broadcast":           "status",
		"1700000000@broadcast":       "broadcast",
		"120363000000000@newsletter": "newsletter",
	} {
		if got := ChatKind(mustJID(t, jid)); got != want {
			t.Errorf("ChatKind(%s) = %s, want %s", jid, got, want)
		}
	}
}
