package testutil

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
)

// Realistic identifiers for SA-446 log tests. They are the shapes seen in
// the live journal: a Nodemailer Message-ID, a UK phone JID, a group JID and
// a WhatsApp message id.
const (
	MessageID    = "<1700000000000.aaeed00a@Nodemailer>"
	MessageIDRaw = "1700000000000.aaeed00a@Nodemailer"
	PhoneJID     = "15550100123@s.whatsapp.net"
	PhoneNumber  = "15550100123"
	GroupJID     = "1203630000000@g.us"
	GroupNumber  = "1203630000000"
	WAMessageID  = "3EB0C4A1B2C3D4E5F6A7"
)

// LogCapture collects every slog record written while it is installed, as
// JSON lines, the production format.
type LogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *LogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// String returns everything captured so far.
func (c *LogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// Lines returns the captured records, failing the test if one is not JSON.
func (c *LogCapture) Lines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(c.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", l)
		}
		out = append(out, m)
	}
	return out
}

// Has reports whether a record with this message was captured.
func (c *LogCapture) Has(t *testing.T, msg string) bool {
	t.Helper()
	for _, m := range c.Lines(t) {
		if m["msg"] == msg {
			return true
		}
	}
	return false
}

// CaptureLogs sends the default slog logger, at DEBUG, to a buffer for the
// rest of the test and restores the previous logger afterwards.
func CaptureLogs(t *testing.T) *LogCapture {
	t.Helper()
	c := &LogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(c, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

// AssertNoIdentifiers fails when text holds an '@' or any of the given
// identifiers. what names the text in the failure.
func AssertNoIdentifiers(t *testing.T, what, text string, ids ...string) {
	t.Helper()
	if strings.Contains(text, "@") {
		t.Errorf("%s contains '@' (an address, Message-ID or JID):\n%s", what, text)
	}
	for _, id := range ids {
		if id != "" && strings.Contains(text, id) {
			t.Errorf("%s contains identifier %q:\n%s", what, id, text)
		}
	}
}

// FailLanding makes every write to raw_items fail with a non-row database
// error (SQLSTATE XX000) until the test ends, the way the live journal's
// "land email/mid:<Message-ID>: ERROR: ..." failure did. The error text is
// fixed and quotes nothing from the row.
func FailLanding(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Pool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION test_fail_landing_fn() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'could not write block 4711 of relation base/16384/24576' USING ERRCODE = 'XX000';
		END $$;
		DROP TRIGGER IF EXISTS test_fail_landing ON raw_items;
		CREATE TRIGGER test_fail_landing BEFORE INSERT OR UPDATE ON raw_items
			FOR EACH ROW EXECUTE FUNCTION test_fail_landing_fn();
	`); err != nil {
		t.Fatalf("install landing failure: %v", err)
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `
			DROP TRIGGER IF EXISTS test_fail_landing ON raw_items;
			DROP FUNCTION IF EXISTS test_fail_landing_fn();
		`)
	})
}

// HealthText is every source_health status and error string, which the
// observe job logs.
func HealthText(t *testing.T, st *store.Store) string {
	t.Helper()
	rows, err := st.ListHealth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.Source + " " + r.Status + " " + r.LastError + "\n")
	}
	return b.String()
}
