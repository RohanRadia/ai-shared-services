package imap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"time"

	"github.com/emersion/go-imap/client"

	"github.com/example-org/ai-context-layer/internal/ingest"
)

// IDLE supervision.
//
// The Idler keeps one read-only connection (EXAMINE) in IDLE on the first
// configured mailbox. It does not fetch anything itself. Whenever that
// connection reports a mailbox change, the refresh timer fires, or Wake is
// signalled, it runs Delta, which is the ordinary PR #3 pull
// (ingest.Runner.Run on Source.Pull). So the checkpoint rules do not change:
// UID SEARCH (last+1):*, BODY.PEEK[], poison list, cursor saved after the raw
// row. A change notification is only a hint. A missed one costs at most one
// refresh period.
//
// Only the first mailbox is watched. Any further mailboxes in IMAP_MAILBOXES
// are pulled on every delta, so they are no later than the refresh timer.

const (
	// DefaultIdleRefresh is how often IDLE is left and a delta is run when
	// nothing else woke it. Google Cloud drops idle TCP connections after
	// 10 minutes, so it is 8 minutes, and MaxIdleRefresh is the hard ceiling.
	DefaultIdleRefresh = 8 * time.Minute
	// MaxIdleRefresh is the longest refresh Validate accepts.
	MaxIdleRefresh = 8 * time.Minute

	// A storm is stormReconnects reconnects within stormWindow. It marks the
	// source degraded, which is a status and not a page.
	stormReconnects = 3
	stormWindow     = 10 * time.Minute

	// idleStopTimeout bounds how long ending an IDLE may take. A half-open
	// TCP connection never answers DONE.
	idleStopTimeout = 30 * time.Second
)

// Session restart backoff (SA-445): exponential from BackoffMin, doubling,
// capped at BackoffMax, with ±20% jitter kept inside those bounds. A session
// that reached IDLE (connect and catch-up delta succeeded) resets it. A delta
// that keeps failing therefore restarts the session at most every 15 minutes,
// not in a tight loop against iCloud.
const (
	BackoffMin = 30 * time.Second
	BackoffMax = 15 * time.Minute
)

// DefaultBackoff is the wait before each consecutive restart: 30s, 1m, 2m,
// 4m, 8m, then 15m for every later attempt.
var DefaultBackoff = exponentialBackoff(BackoffMin, BackoffMax)

func exponentialBackoff(lo, hi time.Duration) []time.Duration {
	var out []time.Duration
	for d := lo; d < hi; d *= 2 {
		out = append(out, d)
	}
	return append(out, hi)
}

// Health records source status. *store.Store implements it.
type Health interface {
	RecordStatus(ctx context.Context, source, status, message string) error
	RecordFailure(ctx context.Context, source, message string) error
}

// Idler supervises an IMAP IDLE connection and triggers deltas.
type Idler struct {
	Source *Source
	// Delta runs one pull from the stored checkpoint. In production it is
	// ingest.Runner.Run with Source. It must be safe to call repeatedly.
	Delta func(ctx context.Context) error
	// Refresh is the longest time spent in one IDLE. Zero means
	// DefaultIdleRefresh. It must be below MaxIdleRefresh.
	Refresh time.Duration
	// Backoff is the wait before each consecutive reconnect; the last entry
	// repeats. Nil means DefaultBackoff.
	Backoff []time.Duration
	// Health, when set, gets status degraded during a reconnect storm.
	Health Health
	// Now is the clock for the storm window. Nil means time.Now.
	Now func() time.Time
	// reconnects holds the times of recent reconnects (Run's goroutine only).
	reconnects []time.Time
	degraded   bool
	// Rand returns a sample in [0,1) for backoff jitter. Nil means math/rand.
	Rand func() float64
	// Sleep waits d or until ctx ends and reports whether the wait completed.
	// Nil means a real timer. Tests inject a fake clock here.
	Sleep func(ctx context.Context, d time.Duration) bool
	// Wake requests a delta now (sync_now). Use SyncNow to signal it.
	Wake chan struct{}
}

// NewIdler returns an Idler for src that runs delta on each trigger.
func NewIdler(src *Source, delta func(context.Context) error) *Idler {
	return &Idler{
		Source:  src,
		Delta:   delta,
		Refresh: DefaultIdleRefresh,
		Backoff: DefaultBackoff,
		Wake:    make(chan struct{}, 1),
	}
}

// SyncNow asks the idler to run a delta now. It never blocks. Requests made
// while one is already pending are merged.
func (i *Idler) SyncNow() {
	select {
	case i.Wake <- struct{}{}:
	default:
	}
}

// Configured reports whether the source has usable credentials.
func (s *Source) Configured() bool { return configured(s.Username, s.Password) }

// Validate checks the timing settings.
func (i *Idler) Validate() error {
	if i.Source == nil || i.Delta == nil {
		return errors.New("imap idle: source and delta are required")
	}
	if r := i.refresh(); r <= 0 || r > MaxIdleRefresh {
		return fmt.Errorf("imap idle: refresh %s must be above 0 and at most %s", r, MaxIdleRefresh)
	}
	return nil
}

func (i *Idler) refresh() time.Duration {
	if i.Refresh == 0 {
		return DefaultIdleRefresh
	}
	return i.Refresh
}

// Run blocks until ctx is cancelled. It returns nil on cancellation. It
// returns an error only for a bad configuration; connection and pull errors
// are retried with backoff.
func (i *Idler) Run(ctx context.Context) error {
	if err := i.Validate(); err != nil {
		return err
	}
	if i.Wake == nil {
		i.Wake = make(chan struct{}, 1)
	}
	sched := i.Backoff
	if len(sched) == 0 {
		sched = DefaultBackoff
	}
	attempt := 0
	for {
		idled, err := i.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if idled {
			// The session logged in and caught up before it failed.
			attempt = 0
		}
		// Jitter spreads restarts; the clamp keeps them inside the schedule's
		// bounds (30s to 15m by default).
		wait := min(max(i.jitter(sched[min(attempt, len(sched)-1)]), sched[0]), sched[len(sched)-1])
		attempt++
		i.noteReconnect(ctx)
		if IsAuthError(err) {
			wait = max(wait, i.authWait(ctx, err))
			slog.Warn("imap login rejected", "retry_in", wait.String())
		} else {
			slog.Warn("imap idle session ended", "err", err, "retry_in", wait.String())
		}
		if !i.sleep(ctx, wait) {
			return nil
		}
	}
}

// authWait records the auth failure and returns how long to hold off. While
// the breaker is open it sleeps until the window clears, in steps of at most
// breakerPoll so a rotated password is noticed.
func (i *Idler) authWait(ctx context.Context, err error) time.Duration {
	if i.Health != nil {
		// The text is fixed: no address, no server text.
		if herr := i.Health.RecordFailure(ctx, i.Source.Name(), authDetail(err)); herr != nil {
			slog.Warn("imap auth status not recorded", "err", herr)
		}
	}
	open, left := i.Source.brk().open(i.Source.now())
	if !open {
		return 0
	}
	return i.jitter(min(left, breakerPoll))
}

func authDetail(err error) string {
	var ae *AuthError
	if errors.As(err, &ae) {
		return ae.Error()
	}
	return (&AuthError{}).Error()
}

// jitter spreads a backoff by ±20% so reconnects do not line up.
func (i *Idler) jitter(d time.Duration) time.Duration {
	f := rand.Float64
	if i.Rand != nil {
		f = i.Rand
	}
	return Jitter(d, f())
}

func (i *Idler) sleep(ctx context.Context, d time.Duration) bool {
	if i.Sleep != nil {
		return i.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (i *Idler) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

// storm reports whether stormReconnects reconnects fell inside stormWindow.
func (i *Idler) storm() bool {
	cut := i.now().Add(-stormWindow)
	kept := i.reconnects[:0]
	for _, t := range i.reconnects {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	i.reconnects = kept
	return len(kept) >= stormReconnects
}

// noteReconnect records a reconnect and marks the source degraded when they
// come too fast. Degraded is a status, not an error: the next quiet delta
// clears it through the runner's RecordSuccess.
func (i *Idler) noteReconnect(ctx context.Context) {
	i.reconnects = append(i.reconnects, i.now())
	i.markDegraded(ctx)
}

func (i *Idler) markDegraded(ctx context.Context) {
	if i.Health == nil || !i.storm() {
		return
	}
	msg := fmt.Sprintf("imap_reconnect_storm: %d or more reconnects within %s", stormReconnects, stormWindow)
	if err := i.Health.RecordStatus(ctx, i.Source.Name(), "degraded", msg); err != nil {
		slog.Warn("imap degraded status not recorded", "err", err)
	}
}

// session is one connection. It returns when the connection or a delta
// fails. idled reports whether the session got as far as a successful
// catch-up delta, which is what resets the restart backoff.
func (i *Idler) session(ctx context.Context) (idled bool, err error) {
	src := i.Source
	box := "INBOX"
	if len(src.Mailboxes) > 0 && src.Mailboxes[0] != SentMarker {
		box = src.Mailboxes[0]
	}
	lb := newLabeler([]string{box}, nil)
	// connect refuses to send the password before the socket is encrypted.
	c, err := src.connect(ctx)
	if err != nil {
		return false, err
	}
	// A connection that never answers must not outlive ctx.
	closed := make(chan struct{})
	defer close(closed)
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Terminate()
		case <-closed:
		}
	}()
	defer func() { _ = c.Logout() }()
	if _, err := c.Select(box, true); err != nil {
		return false, lb.scrub("examine", box, err)
	}
	// Updates are enabled only after SELECT, whose own mailbox report is not a
	// change. From here they must be read for as long as the client lives, or
	// it blocks.
	updates := make(chan client.Update, 16)
	c.Updates = updates
	changed := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case u := <-updates:
				if _, ok := u.(*client.MailboxUpdate); ok {
					select {
					case changed <- struct{}{}:
					default:
					}
				}
			case <-closed:
				return
			case <-c.LoggedOut():
				return
			}
		}
	}()
	slog.Info("imap idle connected", "folder", lb.of(box))

	// Catch up before waiting, whatever happened while we were away.
	if err := i.runDelta(ctx, "connect"); err != nil {
		return false, err
	}
	// Logged in and caught up from the checkpoint: the session is healthy,
	// so the restart backoff starts again from its minimum (SA-445).
	idled = true
	for {
		reason, err := i.idleOnce(ctx, c, changed)
		if err != nil {
			return idled, err
		}
		if ctx.Err() != nil {
			return idled, ctx.Err()
		}
		if err := i.runDelta(ctx, reason); err != nil {
			return idled, err
		}
	}
}

// idleOnce enters IDLE and returns why it left: "mailbox", "refresh" or
// "sync_now". The connection is out of IDLE and ready again when it returns
// a nil error.
func (i *Idler) idleOnce(ctx context.Context, c *client.Client, changed <-chan struct{}) (string, error) {
	// A hint that arrived while a delta was running is served straight away.
	select {
	case <-changed:
		return "mailbox", nil
	default:
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- c.Idle(stop, &client.IdleOptions{LogoutTimeout: -1, PollInterval: -1}) }()
	timer := time.NewTimer(i.refresh())
	defer timer.Stop()
	slog.Debug("imap idle entered", "refresh", i.refresh().String())

	var reason string
	select {
	case err := <-done:
		// IDLE ended on its own: the server dropped us.
		if err == nil {
			err = errors.New("idle ended by server")
		}
		return "", fmt.Errorf("imap idle: %w", err)
	case <-changed:
		reason = "mailbox"
	case <-timer.C:
		reason = "refresh"
	case <-i.Wake:
		reason = "sync_now"
	case <-ctx.Done():
		close(stop)
		<-done
		return "", ctx.Err()
	}
	close(stop)
	select {
	case err := <-done:
		if err != nil {
			return "", fmt.Errorf("imap idle stop: %w", err)
		}
	case <-time.After(idleStopTimeout):
		_ = c.Terminate()
		return "", errors.New("imap idle stop: timed out")
	}
	return reason, nil
}

func (i *Idler) runDelta(ctx context.Context, reason string) error {
	// A manual wake that is already queued is served by this delta.
	select {
	case <-i.Wake:
	default:
	}
	start := time.Now()
	if err := i.Delta(ctx); err != nil {
		return fmt.Errorf("imap delta (%s): %w", reason, err)
	}
	slog.Info("imap delta", "reason", reason, "took", time.Since(start).Round(time.Millisecond).String())
	// The runner just recorded success. Keep degraded while the storm lasts.
	i.markDegraded(ctx)
	return nil
}

// RunnerDelta returns a Delta that runs the source through the ingest runner.
func RunnerDelta(r *ingest.Runner, src *Source) func(context.Context) error {
	return func(ctx context.Context) error { return r.Run(ctx, src) }
}
