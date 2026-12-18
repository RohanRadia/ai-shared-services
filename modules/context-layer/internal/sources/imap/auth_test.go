package imap

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// authRig runs an Idler against a fake server that rejects the login, on a
// simulated clock: Sleep advances it instead of waiting.
type authRig struct {
	srv    *idleServer
	src    *Source
	idler  *Idler
	clk    *fakeClock
	cancel context.CancelFunc
	done   chan error
	over   chan struct{}

	mu       sync.Mutex
	secret   string
	refresh  int
	sleeps   []time.Duration
	onSleep  func(n int)
	stopAt   time.Time
	attempts []string // password used per credential read
}

func newAuthRig(t *testing.T, serverPass, secret string, h Health, delta func(*Source) func(context.Context) error) *authRig {
	t.Helper()
	srv := newIdleServer(t)
	srv.be.setPass(serverPass)
	r := &authRig{srv: srv, secret: secret, clk: &fakeClock{t: time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)}}
	r.src = &Source{Username: "owner@local", Password: secret, Mailboxes: []string{"INBOX"}, Batch: 50, Dial: srv.dial, Now: r.clk.Now}
	r.src.Credentials = func(context.Context) (string, string, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.attempts = append(r.attempts, r.secret)
		return "owner@local", r.secret, nil
	}
	r.src.RefreshCredentials = func(context.Context) {
		r.mu.Lock()
		r.refresh++
		r.mu.Unlock()
	}
	d := func(context.Context) error { return nil }
	if delta != nil {
		d = delta(r.src)
	}
	r.idler = NewIdler(r.src, d)
	r.idler.Health, r.idler.Now = h, r.clk.Now
	r.idler.Rand = func() float64 { return 0.5 } // no jitter
	r.idler.Sleep = func(ctx context.Context, d time.Duration) bool {
		time.Sleep(time.Millisecond)
		r.mu.Lock()
		r.sleeps = append(r.sleeps, d)
		n := len(r.sleeps)
		r.clk.Advance(d)
		hook, stop, now := r.onSleep, r.stopAt, r.clk.Now()
		r.mu.Unlock()
		if hook != nil {
			hook(n)
		}
		if !stop.IsZero() && !now.Before(stop) {
			r.cancel()
		}
		return ctx.Err() == nil
	}
	return r
}

func (r *authRig) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan error, 1)
	r.over = make(chan struct{})
	go func() { r.done <- r.idler.Run(ctx); close(r.over) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.over:
		case <-time.After(5 * time.Second):
			t.Error("Run did not stop")
		}
	})
}

func (r *authRig) wait(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish")
	}
}

func TestAuthBreakerAtMostThreeLoginsPerHour(t *testing.T) {
	h := &healthRec{}
	r := newAuthRig(t, "different", "stale-password", h, nil)
	r.stopAt = r.clk.Now().Add(59 * time.Minute) // the run covers a full simulated hour
	r.start(t)
	r.wait(t)

	if n := r.srv.be.loginCount(); n != 3 {
		t.Fatalf("LOGINs in 59 simulated minutes = %d, want 3", n)
	}
	long := 0
	for _, d := range r.sleeps {
		if d >= 10*time.Minute {
			long++
		}
	}
	if long < 3 {
		t.Fatalf("waits = %v, want the breaker to hold the idler off in long steps", r.sleeps)
	}
	var last string
	for _, row := range h.rows {
		if strings.HasPrefix(row, "email/error/") {
			last = row
		}
	}
	if !strings.HasPrefix(last, "email/error/auth_failed: ") {
		t.Fatalf("health rows = %v, want an email error starting auth_failed:", h.rows)
	}
	if strings.Contains(strings.Join(h.rows, " "), "owner@local") {
		t.Fatal("health detail contains the address")
	}
	if r.refresh < 3 {
		t.Fatalf("credentials refreshed %d times, want one before each retry", r.refresh)
	}
	// After the hour the oldest failure ages out and one more attempt is allowed.
	if ok, _ := r.src.breaker.allow(r.clk.Now(), "owner@local", "stale-password"); !ok {
		t.Fatal("breaker still open after the window passed")
	}
}

func TestAuthRotatedPasswordIsUsedAndStatusReturnsToOK(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	rec := &seenHealth{Store: st}
	rig := newAuthRig(t, "new-app-password", "stale-password", rec, func(src *Source) func(context.Context) error {
		return RunnerDelta(&ingest.Runner{Store: st}, src)
	})
	rig.onSleep = func(n int) {
		if n == 4 { // the breaker is open by now
			rig.mu.Lock()
			rig.secret = "new-app-password"
			rig.mu.Unlock()
		}
	}
	rig.start(t)

	deadline := time.Now().Add(10 * time.Second)
	sawError := false
	for time.Now().Before(deadline) {
		hs, err := st.ListHealth(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hs {
			if h.Source != "email" {
				continue
			}
			if rec.sawAuthFailed() {
				sawError = true
			}
			if h.Status == "ok" && sawError {
				rig.mu.Lock()
				last := rig.attempts[len(rig.attempts)-1]
				rig.mu.Unlock()
				if last != "new-app-password" {
					t.Fatalf("last attempt used %q", last)
				}
				// 3 rejected, then the session login and the delta's own pull login.
				if n := rig.srv.be.loginCount(); n != 5 {
					t.Fatalf("LOGINs = %d, want 3 rejected and 2 with the new password", n)
				}
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("status never went error(auth_failed) then ok (sawError=%v)", sawError)
}

// seenHealth forwards to the real store and remembers that an auth_failed
// error was recorded, since the status may already be ok again when polled.
type seenHealth struct {
	*store.Store
	mu   sync.Mutex
	seen bool
}

func (h *seenHealth) RecordFailure(ctx context.Context, source, msg string) error {
	if strings.HasPrefix(msg, "auth_failed") {
		h.mu.Lock()
		h.seen = true
		h.mu.Unlock()
	}
	return h.Store.RecordFailure(ctx, source, msg)
}

func (h *seenHealth) sawAuthFailed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen
}

func TestAuthLoginErrorsAreClassified(t *testing.T) {
	for _, s := range []string{"NO [AUTHENTICATIONFAILED] bad", "[AUTH-FAILED]"} {
		if !IsAuthError(errString(s)) {
			t.Errorf("%q not classified as auth", s)
		}
	}
	if IsAuthError(errString("imap dial: connection refused")) {
		t.Error("dial error classified as auth")
	}
	if !IsAuthError(&AuthError{BreakerOpen: true}) {
		t.Error("breaker error not auth")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestBackoffJitterWithinTwentyPercent(t *testing.T) {
	for _, base := range DefaultBackoff {
		for _, f := range []float64{0, 0.25, 0.5, 0.999999} {
			got := Jitter(base, f)
			lo, hi := time.Duration(float64(base)*0.8), time.Duration(float64(base)*1.2)
			if got < lo || got > hi {
				t.Fatalf("Jitter(%s,%v) = %s, want within [%s,%s]", base, f, got, lo, hi)
			}
		}
	}
}

func TestIdlerReconnectWaitsAreJittered(t *testing.T) {
	r := newAuthRig(t, "different", "stale-password", nil, nil)
	r.idler.Rand = func() float64 { return 0 } // lowest: 80%
	r.stopAt = r.clk.Now().Add(70 * time.Second)
	r.start(t)
	r.wait(t)
	// At -20% the first wait (24s) is held at the 30s floor; the second is
	// 1m at -20%.
	if len(r.sleeps) < 2 || r.sleeps[0] != 30*time.Second || r.sleeps[1] != 48*time.Second {
		t.Fatalf("waits = %v, want 30s (floor) then 48s (1m at -20%%)", r.sleeps)
	}
}

func TestPlaintextHonouredOnlyForLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "[::1]": true,
		"imap.mail.me.com": false, "devimap": false, "localhost": false, "10.0.0.5": false, "": false,
	} {
		s := &Source{Host: host, AllowPlaintext: true}
		if got := s.plaintextAllowed(); got != want {
			t.Errorf("AllowPlaintext with host %q = %v, want %v", host, got, want)
		}
	}
	if (&Source{Host: "127.0.0.1"}).plaintextAllowed() {
		t.Error("loopback without the flag must not skip the check")
	}
}
