package ingest_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// skipper is a puller that finishes cleanly but reports a skipped UID when report is set.
type skipper struct {
	report string
}

func (s *skipper) Name() string { return "email" }

func (s *skipper) Pull(ctx context.Context, cur json.RawMessage, _ func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	if s.report != "" {
		ingest.Degrade(ctx, s.report)
	}
	return json.RawMessage(`{"mailboxes":{}}`), nil
}

func TestSkippedUIDMakesSourceDegradedUntilUnackedSetIsEmpty(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	runner := &ingest.Runner{Store: st}

	health := func() (string, string) {
		rows, err := st.ListHealth(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Source == "email" {
				return r.Status, r.DegradedDetail
			}
		}
		t.Fatal("no email source_health row")
		return "", ""
	}

	if err := runner.Run(ctx, &skipper{report: "1 uids skipped, UIDs: INBOX/50"}); err != nil {
		t.Fatal(err)
	}
	status, detail := health()
	if status != "degraded" || !strings.Contains(detail, "INBOX/50") {
		t.Fatalf("after skip: status=%q detail=%q, want degraded with the UID list", status, detail)
	}

	// A later clean run that reports no unacknowledged skips clears degraded_detail.
	if err := runner.Run(ctx, &skipper{}); err != nil {
		t.Fatal(err)
	}
	status, detail = health()
	if status != "ok" || detail != "" {
		t.Fatalf("after a clean run: status=%q detail=%q, want ok and empty", status, detail)
	}

	// A new skip after the clear degrades again.
	if err := runner.Run(ctx, &skipper{report: "1 uids skipped, UIDs: INBOX/99"}); err != nil {
		t.Fatal(err)
	}
	status, detail = health()
	if status != "degraded" || !strings.Contains(detail, "INBOX/99") {
		t.Fatalf("after new skip: status=%q detail=%q, want degraded with INBOX/99", status, detail)
	}

	if err := st.ClearDegraded(ctx, "email"); err != nil {
		t.Fatal(err)
	}
	status, detail = health()
	if status != "ok" || detail != "" {
		t.Fatalf("after clear: status=%q detail=%q, want ok and empty", status, detail)
	}
	if err := runner.Run(ctx, &skipper{}); err != nil {
		t.Fatal(err)
	}
	if status, _ = health(); status != "ok" {
		t.Fatalf("clean run after clear: status=%q, want ok", status)
	}
}
