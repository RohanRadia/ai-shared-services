package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/bridge"
)

// countingTitleStore counts every database call the backfill makes.
type countingTitleStore struct{ calls atomic.Int32 }

func (s *countingTitleStore) WhatsAppChats(context.Context, string, int) ([]string, error) {
	s.calls.Add(1)
	return nil, nil
}

func (s *countingTitleStore) SetWhatsAppChatTitle(context.Context, string, string) (int64, error) {
	s.calls.Add(1)
	return 0, nil
}

// Without a bridge (worker --only=sync) there is no local whatsmeow store,
// so the backfill must not scan or write anything; it only waits for
// shutdown. Once the bridge attaches the store it runs.
func TestTitleBackfillWaitsForLocalStore(t *testing.T) {
	st := &countingTitleStore{}
	names := bridge.NewChatNames()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); runTitleBackfill(ctx, st, names, time.Hour) }()

	time.Sleep(100 * time.Millisecond)
	if n := st.calls.Load(); n != 0 {
		t.Fatalf("backfill made %d store calls before the local store was attached, want 0", n)
	}
	names.Attach(nil, nil, nil)
	deadline := time.Now().Add(5 * time.Second)
	for st.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if st.calls.Load() == 0 {
		t.Fatal("backfill did not run after the local store was attached")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("backfill did not stop on shutdown")
	}
}
