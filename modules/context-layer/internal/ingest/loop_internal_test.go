package ingest

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func startLoop(t *testing.T, drain func(context.Context) (int, int, error), wake chan struct{}, fb time.Duration) (cancel func()) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runLoop(ctx, drain, nil, wake, fb) }()
	return func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("loop returned %v, want nil on cancel", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("loop did not stop on cancel")
		}
	}
}

func TestLoopDrainsAtStartAndOnWake(t *testing.T) {
	var n atomic.Int32
	wake := make(chan struct{}, 1)
	stop := startLoop(t, func(context.Context) (int, int, error) { n.Add(1); return 0, 0, nil }, wake, time.Hour)
	defer stop()
	waitFor(t, "startup drain", func() bool { return n.Load() == 1 })
	wake <- struct{}{}
	waitFor(t, "drain after wake", func() bool { return n.Load() == 2 })
}

func TestLoopFallbackRunsWithoutAnyWake(t *testing.T) {
	var n atomic.Int32
	stop := startLoop(t, func(context.Context) (int, int, error) { n.Add(1); return 0, 0, nil }, make(chan struct{}), 10*time.Millisecond)
	defer stop()
	waitFor(t, "three poll-only drains", func() bool { return n.Load() >= 3 })
}

func TestLoopSurvivesDrainErrors(t *testing.T) {
	old := RetryBackoff
	RetryBackoff = []time.Duration{time.Millisecond}
	defer func() { RetryBackoff = old }()
	var n atomic.Int32
	stop := startLoop(t, func(context.Context) (int, int, error) { n.Add(1); return 0, 0, errors.New("db down") }, make(chan struct{}), 10*time.Millisecond)
	defer stop()
	waitFor(t, "drains after errors", func() bool { return n.Load() >= 3 })
}

func TestClampFallback(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0:                DefaultFallbackInterval,
		-time.Second:     DefaultFallbackInterval,
		5 * time.Second:  5 * time.Second,
		time.Minute:      time.Minute,
		10 * time.Minute: MaxFallbackInterval,
	} {
		if got := ClampFallback(in); got != want {
			t.Errorf("ClampFallback(%v) = %v, want %v", in, got, want)
		}
	}
	if DefaultFallbackInterval < 30*time.Second || MaxFallbackInterval > time.Minute {
		t.Error("fallback must stay within 30-60s")
	}
}

func TestRetryBackoffScheduleIsBoundedAt120s(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute}
	if len(RetryBackoff) != len(want) {
		t.Fatalf("RetryBackoff = %v", RetryBackoff)
	}
	for i := range want {
		if RetryBackoff[i] != want[i] {
			t.Errorf("RetryBackoff[%d] = %v, want %v", i, RetryBackoff[i], want[i])
		}
	}
}

func TestLoopBacksOffAndIgnoresWakeWhileWaiting(t *testing.T) {
	old := RetryBackoff
	RetryBackoff = []time.Duration{200 * time.Millisecond}
	defer func() { RetryBackoff = old }()
	var n atomic.Int32
	wake := make(chan struct{}, 8)
	stop := startLoop(t, func(context.Context) (int, int, error) { n.Add(1); return 0, 1, nil }, wake, time.Hour)
	defer stop()
	waitFor(t, "first drain", func() bool { return n.Load() == 1 })
	for i := 0; i < 5; i++ {
		wake <- struct{}{}
	}
	time.Sleep(80 * time.Millisecond)
	if got := n.Load(); got != 1 {
		t.Fatalf("drained %d times during backoff, want 1", got)
	}
	waitFor(t, "retry after backoff", func() bool { return n.Load() >= 2 })
}

func TestThrottleHoldsTwentyPerMinute(t *testing.T) {
	clock := time.Unix(1000, 0)
	var slept []time.Duration
	p := &Processor{
		RatePerMinute: 20,
		now:           func() time.Time { return clock },
		sleep: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			clock = clock.Add(d)
			return nil
		},
	}
	for i := 0; i < 20; i++ {
		if err := p.throttle(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(slept) != 0 {
		t.Fatalf("first 20 items slept %v", slept)
	}
	if err := p.throttle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(slept) != 1 || slept[0] != time.Minute {
		t.Fatalf("21st item slept %v, want one wait of 1m", slept)
	}
	if (&Processor{}).throttle(context.Background()) != nil {
		t.Fatal("zero rate must not throttle")
	}
}

func TestBacklogReporterDelayedThenStuckKeepsRow(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	if _, err := st.Land(ctx, "email", "r-1", []byte(`{"subject":"do not log me"}`), "h", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rep := &backlogReporter{p: &Processor{Store: st}}
	health := func() (string, string) {
		hs, err := st.ListHealth(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hs {
			if h.Source == HealthSource {
				return h.Status, h.LastError
			}
		}
		return "", ""
	}
	rep.report(ctx)
	if s, _ := health(); s != "" {
		t.Fatalf("fresh backlog wrote health %q", s)
	}
	set := func(interval string) {
		if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET landed_at = now() - $1::interval`, interval); err != nil {
			t.Fatal(err)
		}
	}
	set("6 minutes")
	rep.report(ctx)
	if s, _ := health(); s != "delayed" {
		t.Fatalf("status = %q, want delayed", s)
	}
	set("9 hours")
	rep.report(ctx)
	s, msg := health()
	if s != "error" || strings.Contains(msg, "do not log me") {
		t.Fatalf("status %q msg %q, want error without content", s, msg)
	}
	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM raw_items`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("raw rows = %d, %v; the stuck row must be kept", n, err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET process_status = 'done'`); err != nil {
		t.Fatal(err)
	}
	rep.report(ctx)
	if s, _ := health(); s != "ok" {
		t.Fatalf("status = %q after catch-up, want ok", s)
	}
}
