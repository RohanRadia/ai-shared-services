package imap

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/client"
)

// SA-445: a delta that keeps failing (one poison message used to do this)
// restarted the IMAP session from the checkpoint over and over. Restarts must
// back off exponentially from 30s to 15m and start again at 30s once a
// session is healthy.

// sleepLog is an injected Sleep that records each wait and returns at once.
type sleepLog struct {
	mu     sync.Mutex
	waits  []time.Duration
	cancel context.CancelFunc
	stopAt int
}

func (l *sleepLog) sleep(ctx context.Context, d time.Duration) bool {
	l.mu.Lock()
	l.waits = append(l.waits, d)
	n := len(l.waits)
	l.mu.Unlock()
	if l.stopAt > 0 && n >= l.stopAt {
		l.cancel()
	}
	return ctx.Err() == nil
}

func (l *sleepLog) snapshot() []time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Duration(nil), l.waits...)
}

func TestSessionRestartBackoffIsExponential30sTo15mAndResetsOnSuccess(t *testing.T) {
	srv := newIdleServer(t, sparseMessage(50, "bo-50", "a"))
	src := &Source{Username: "owner@local", Password: "localdev", Mailboxes: []string{"INBOX"}, Dial: srv.dial}
	var mu sync.Mutex
	deltas := 0
	// The first eight catch-up deltas fail, as a raw write that the database
	// refuses would; the ninth succeeds and the session reaches IDLE.
	i := NewIdler(src, func(context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		deltas++
		if deltas <= 8 {
			return errors.New("raw write failed")
		}
		return nil
	})
	i.Rand = func() float64 { return 0.5 } // no jitter: exact schedule
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &sleepLog{cancel: cancel}
	i.Sleep = log.sleep
	done := make(chan error, 1)
	go func() { done <- i.Run(ctx) }()

	waitFor(t, "a healthy session in IDLE", func() bool { return srv.idleCount() >= 1 })
	if got := len(log.snapshot()); got != 8 {
		t.Fatalf("restarts before success = %d, want 8", got)
	}
	// The healthy session drops: the next restart waits the minimum again.
	log.mu.Lock()
	log.stopAt = 9
	log.mu.Unlock()
	srv.dropAll()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("idler did not stop")
	}

	m := time.Minute
	want := []time.Duration{30 * time.Second, m, 2 * m, 4 * m, 8 * m, 15 * m, 15 * m, 15 * m, 30 * time.Second}
	got := log.snapshot()
	if len(got) != len(want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}
	for k := range want {
		if got[k] != want[k] {
			t.Fatalf("wait %d = %s, want %s (all: %v; 30s doubling to a 15m cap, back to 30s after a healthy session)", k, got[k], want[k], got)
		}
	}
}

func TestSessionRestartJitterStaysWithin30sAnd15m(t *testing.T) {
	for _, f := range []float64{0, 0.25, 0.75, 0.999999} {
		src := &Source{Username: "owner@local", Password: "localdev",
			Dial: func(context.Context) (*client.Client, error) { return nil, errors.New("connection refused") }}
		i := NewIdler(src, func(context.Context) error { return nil })
		i.Rand = func() float64 { return f }
		ctx, cancel := context.WithCancel(context.Background())
		log := &sleepLog{cancel: cancel, stopAt: 10}
		i.Sleep = log.sleep
		if err := i.Run(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		waits := log.snapshot()
		for k, w := range waits {
			if w < 30*time.Second || w > 15*time.Minute {
				t.Fatalf("rand=%v wait %d = %s, outside [30s, 15m]: %v", f, k, w, waits)
			}
			if k > 0 && w < waits[k-1] {
				t.Fatalf("rand=%v waits shrink without a healthy session: %v", f, waits)
			}
		}
		if waits[len(waits)-1] < 12*time.Minute {
			t.Fatalf("rand=%v did not reach the 15m cap (±20%%): %v", f, waits)
		}
		// Jitter actually spreads the middle of the schedule.
		if f != 0.5 && waits[2] == 2*time.Minute {
			t.Fatalf("rand=%v wait 2 = 2m exactly; jitter not applied", f)
		}
	}
}
