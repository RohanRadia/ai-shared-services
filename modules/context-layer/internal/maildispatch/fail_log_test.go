package maildispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestScrubFailCauseStripsSecretsAndContent(t *testing.T) {
	cause := fmt.Errorf(`gcs get: Get "https://storage.googleapis.com/storage/v1/b/example-gcp-project-context-attach-staging/o/staging%%2Faaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee?alt=media&ifGenerationMatch=7": dial tcp 34.144.171.27:443: i/o timeout`)
	got := scrubFailCause(cause)
	if got == "" {
		t.Fatal("scrubbed cause is empty")
	}
	for _, bad := range []string{
		"storage.googleapis.com",
		"example-gcp-project",
		"attach-staging",
		"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"staging%",
		"34.144.171.27",
		"owner@example.com",
		"owner-alerts@example.com",
		"inline-test.jpg",
		"cid:",
	} {
		if strings.Contains(got, bad) {
			t.Errorf("scrubbed cause leaked %q: %q", bad, got)
		}
	}
	if !strings.Contains(got, "timeout") {
		t.Fatalf("scrubbed cause lost the timeout diagnostic: %q", got)
	}
	if strings.Contains(got, "@") {
		t.Errorf("scrubbed cause contains '@': %q", got)
	}
}

func TestFailLogsScrubbedCause(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	d := &Dispatcher{DB: failLogDB{}}
	row := store.OutboxClaimRow{ID: "11111111-1111-4111-8111-111111111111"}
	cause := fmt.Errorf(`gcs get: Get "https://storage.googleapis.com/storage/v1/b/example-gcp-project-context-attach-staging/o/staging%%2Faaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee?alt=media": dial tcp 34.144.171.27:443: i/o timeout`)
	if _, err := d.fail(context.Background(), row, "render_failed", cause); err != nil {
		t.Fatal(err)
	}
	text := logs.String()
	if !strings.Contains(text, `"msg":"mail send failed"`) || !strings.Contains(text, `"code":"render_failed"`) {
		t.Fatalf("missing fail log: %s", text)
	}
	if !strings.Contains(text, `"cause"`) || !strings.Contains(text, "timeout") {
		t.Fatalf("missing scrubbed cause: %s", text)
	}
	testutil.AssertNoIdentifiers(t, "fail log", text,
		"owner@example.com", "owner-alerts@example.com",
		"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"example-gcp-project-context-attach-staging",
		"inline-test.jpg", "34.144.171.27")
}

type failLogDB struct{}

func (failLogDB) ControlEnabled(context.Context, string) (bool, error) { return true, nil }
func (failLogDB) ControlTrip(context.Context, string, string) (bool, error) {
	return true, nil
}
func (failLogDB) OutboxClaim(context.Context, string, string, time.Duration) (store.OutboxClaimRow, error) {
	return store.OutboxClaimRow{}, nil
}
func (failLogDB) OutboxDispatchCheck(context.Context, string) (string, error) { return "sending", nil }
func (failLogDB) StoreRawMIME(context.Context, string, []byte) (bool, error)  { return true, nil }
func (failLogDB) MarkSent(context.Context, string, string) error              { return nil }
func (failLogDB) MarkUnknown(context.Context, string, string) error           { return nil }
func (failLogDB) MarkFailed(context.Context, string, string) error            { return nil }
func (failLogDB) ReapStale(context.Context) (int, error)                      { return 0, nil }
func (failLogDB) ExpireDue(context.Context) (int, error)                      { return 0, nil }
func (failLogDB) EmailReconcileList(context.Context, int) ([]store.ReconcileRow, error) {
	return nil, nil
}
func (failLogDB) ResolveUnknownSent(context.Context, string, string, string) error { return nil }
func (failLogDB) TestWindowEnforced(context.Context) (bool, error)                 { return true, nil }
func (failLogDB) TestAllowlistHas(context.Context, string, string) (bool, error) {
	return true, nil
}
