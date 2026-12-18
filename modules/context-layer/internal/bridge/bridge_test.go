package bridge_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestSessionDirRefusesEphemeralRoots(t *testing.T) {
	for _, dir := range []string{"", "/tmp", "/var/tmp", "/dev/shm"} {
		if err := bridge.ValidateSessionDir(dir); err == nil {
			t.Fatalf("accepted %q", dir)
		}
	}
}

func TestSessionStoreSurvivesReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wa")
	ctx := context.Background()
	first, err := bridge.OpenSession(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := bridge.OpenSession(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
	if _, err := bridge.OpenSession(ctx, ""); err == nil {
		t.Fatal("empty session dir must fail")
	}
}

func TestWhatsAppLandIsIdempotent(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	msg := payload.WhatsApp{
		ChatJID:   "123@s.whatsapp.net",
		SenderJID: "123@s.whatsapp.net",
		MessageID: "AAA",
		Timestamp: time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC),
		Text:      "yoghurt",
		PushName:  "Anand",
	}
	if err := bridge.Land(ctx, st, msg); err != nil {
		t.Fatal(err)
	}
	if err := bridge.Land(ctx, st, msg); err != nil {
		t.Fatal(err)
	}
	n, err := st.CountRaw(ctx, "whatsapp")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
	cur, err := st.GetCheckpoint(ctx, "whatsapp")
	if err != nil || len(cur) == 0 {
		t.Fatalf("checkpoint %s err=%v", cur, err)
	}
}
