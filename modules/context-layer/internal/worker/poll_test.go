package worker_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/worker"
)

// The 5-minute timer and sync_now run one function under one per-source lock.
func TestPollerAndSyncNowShareOneDelta(t *testing.T) {
	serial := worker.NewSyncSerial()
	var calls, running, overlap atomic.Int32
	raw := func(context.Context) (int, error) {
		if running.Add(1) > 1 {
			overlap.Add(1)
		}
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		return 0, nil
	}
	p := &worker.Poller{Source: "icloud_calendar", Serial: serial, Delta: raw, Every: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()

	// sync_now's path: SharedDelta under the source lock (what SyncNow.run does).
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < 5; i++ {
		unlock := serial.Lock("icloud_calendar")
		if _, err := serial.SharedDelta("icloud_calendar")(ctx); err != nil {
			t.Fatal(err)
		}
		unlock()
	}
	cancel()
	<-done
	if overlap.Load() != 0 {
		t.Fatalf("timer and sync_now ran the delta at the same time %d times", overlap.Load())
	}
	if calls.Load() < 6 {
		t.Fatalf("calls=%d: the timer and sync_now did not both reach the same delta", calls.Load())
	}
	// After shutdown the delta is unregistered, so sync_now cannot run a dead one.
	if _, err := serial.SharedDelta("icloud_calendar")(context.Background()); err == nil {
		t.Fatal("delta still registered after the poller stopped")
	}
}
