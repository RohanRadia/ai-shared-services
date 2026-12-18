package imap

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// Login breaker (SA-405). Apple locks an app password after repeated bad
// logins, and a reconnect loop with a stale password would trigger that
// within minutes. So at most maxLoginFailures rejected LOGINs are made in any
// loginWindow. After that connect refuses without touching the network, until
// the oldest failure ages out or the credential changes.

const (
	maxLoginFailures = 3
	loginWindow      = 60 * time.Minute
	// breakerPoll caps how long the idler sleeps while the breaker is open, so
	// a rotated app password is picked up without waiting out the whole hour.
	breakerPoll = 15 * time.Minute
)

// AuthError is an IMAP login rejection or an open login breaker. Its text is
// stored as source_health detail, so it carries no address and no server text.
type AuthError struct {
	// BreakerOpen is true when no LOGIN was sent because too many had failed.
	BreakerOpen bool
	// Err is the underlying error. It is kept for errors.Is and is not part of Error().
	Err error
}

func (e *AuthError) Error() string {
	if e.BreakerOpen {
		return "auth_failed: login breaker open after repeated rejected logins; waiting for a new app password"
	}
	return "auth_failed: imap login rejected by the server"
}

func (e *AuthError) Unwrap() error { return e.Err }

// IsAuthError reports whether err is an IMAP authentication failure:
// AUTHENTICATIONFAILED, NO [AUTH...], or this package's AuthError.
func IsAuthError(err error) bool {
	var ae *AuthError
	if errors.As(err, &ae) {
		return true
	}
	return err != nil && authText(err.Error())
}

func authText(s string) bool {
	s = strings.ToUpper(s)
	return strings.Contains(s, "AUTHENTICATIONFAILED") || strings.Contains(s, "[AUTH")
}

// classifyLogin turns a c.Login error into an AuthError unless it is a
// transport failure. go-imap drops the response code from a NO, so a server
// answer is told apart from a dead socket instead.
func classifyLogin(err error) error {
	var ne net.Error
	switch {
	case errors.As(err, &ne), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		strings.Contains(err.Error(), "connection closed"):
		return err
	}
	return &AuthError{Err: err}
}

// Slots of the shared breaker. IMAP and SMTP submission use the same Apple
// account, and Apple locks an app password after repeated bad logins whichever
// protocol made them, so a rejected SMTP AUTH counts toward the same limit as a
// rejected IMAP LOGIN (v2 section 4.4, MS-03). Each slot remembers the credential
// it was rejected with: changing that password clears that slot only.
const (
	SlotIMAP = "imap"
	SlotSMTP = "smtp"
)

type loginFailure struct {
	at   time.Time
	slot string
}

// loginBreaker is safe for concurrent use.
type loginBreaker struct {
	mu     sync.Mutex
	fails  []loginFailure
	failed map[string][sha256.Size]byte // slot -> credential that was rejected
}

func credKey(user, pass string) [sha256.Size]byte {
	return sha256.Sum256([]byte(user + "\x00" + pass))
}

// allow reports whether a LOGIN may be sent now with this credential (IMAP slot).
func (b *loginBreaker) allow(now time.Time, user, pass string) (ok bool, wait time.Duration) {
	return b.allowSlot(SlotIMAP, now, user, pass)
}

// allowSlot reports whether a login may be sent now. A different credential
// than the one the slot was rejected with resets that slot: the owner has fixed
// it. Failures from the other slot still count. When it refuses, wait is how
// long until the oldest failure leaves the window.
func (b *loginBreaker) allowSlot(slot string, now time.Time, user, pass string) (ok bool, wait time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if want, rejected := b.failed[slot]; rejected && credKey(user, pass) != want {
		kept := b.fails[:0]
		for _, f := range b.fails {
			if f.slot != slot {
				kept = append(kept, f)
			}
		}
		b.fails = kept
		delete(b.failed, slot)
	}
	cut := now.Add(-loginWindow)
	kept := b.fails[:0]
	for _, f := range b.fails {
		if f.at.After(cut) {
			kept = append(kept, f)
		}
	}
	b.fails = kept
	if len(kept) < maxLoginFailures {
		return true, 0
	}
	return false, kept[0].at.Add(loginWindow).Sub(now)
}

func (b *loginBreaker) failure(now time.Time, user, pass string) {
	b.failureSlot(SlotIMAP, now, user, pass)
}

func (b *loginBreaker) failureSlot(slot string, now time.Time, user, pass string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fails = append(b.fails, loginFailure{at: now, slot: slot})
	if b.failed == nil {
		b.failed = map[string][sha256.Size]byte{}
	}
	b.failed[slot] = credKey(user, pass)
}

func (b *loginBreaker) success() { b.successSlot(SlotIMAP) }

// successSlot clears that slot's failures only.
func (b *loginBreaker) successSlot(slot string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	kept := b.fails[:0]
	for _, f := range b.fails {
		if f.slot != slot {
			kept = append(kept, f)
		}
	}
	b.fails = kept
	delete(b.failed, slot)
}

// open reports whether the breaker is refusing and for how long.
func (b *loginBreaker) open(now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cut := now.Add(-loginWindow)
	n := 0
	var oldest time.Time
	for _, f := range b.fails {
		if f.at.After(cut) {
			if n == 0 {
				oldest = f.at
			}
			n++
		}
	}
	if n < maxLoginFailures {
		return false, 0
	}
	return true, oldest.Add(loginWindow).Sub(now)
}

// SMTPAllow reports whether an SMTP AUTH may be attempted now. It is false when
// the shared breaker is open (three rejected logins, IMAP and SMTP together, in
// the last 60 minutes); nothing is sent then.
func (s *Source) SMTPAllow(user, pass string) (ok bool, wait time.Duration) {
	return s.brk().allowSlot(SlotSMTP, s.now(), user, pass)
}

// SMTPRejected records a rejected SMTP AUTH on the shared breaker.
func (s *Source) SMTPRejected(user, pass string) {
	s.brk().failureSlot(SlotSMTP, s.now(), user, pass)
}

// SMTPAccepted records a successful SMTP AUTH (clears the SMTP slot).
func (s *Source) SMTPAccepted() { s.brk().successSlot(SlotSMTP) }

// BreakerOpen reports whether the shared login breaker is refusing.
func (s *Source) BreakerOpen() (bool, time.Duration) { return s.brk().open(s.now()) }

// Jitter spreads d by ±20%. f is a uniform sample in [0,1).
func Jitter(d time.Duration, f float64) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*f))
}

// refreshCredentials re-reads the login before an attempt that follows an
// auth failure, then fetches it. It is a no-op without a Credentials hook.
func (s *Source) refreshCredentials(ctx context.Context) error {
	if s.Credentials == nil {
		return nil
	}
	if s.authFailed && s.RefreshCredentials != nil {
		s.RefreshCredentials(ctx)
	}
	u, p, err := s.Credentials(ctx)
	if err != nil {
		return err
	}
	s.Username, s.Password = u, p
	return nil
}

// brk is the breaker this source uses: its own, or the shared one.
func (s *Source) brk() *loginBreaker {
	if s.shared != nil {
		return s.shared
	}
	return &s.breaker
}

// ShareBreaker makes s use o's login breaker, so the IDLE puller and the mail
// dispatcher count rejected logins together (one Apple account, one lockout
// counter; MS-03). Call it before either is used.
func (s *Source) ShareBreaker(o *Source) { s.shared = o.brk() }
