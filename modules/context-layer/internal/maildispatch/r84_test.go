package maildispatch_test

import (
	"context"
	"errors"
	"testing"

	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testwindow"
)

// Round 84 (migration 046): the dispatcher asks the test-window allowlist itself, after the claim
// and before the credential or any SMTP byte. These tests model a claim that let a row through
// (the database window is off, as the test reset leaves it) and a Go-side answer that refuses:
// the row is failed with not_allowlisted and nothing reaches the SMTP server.

// windowDB is the real dispatcher store with the test-window answers replaced.
type windowDB struct {
	*store.Store
	enforced    bool
	enforcedErr error
	has         func(kind, value string) (bool, error)
}

func (w windowDB) TestWindowEnforced(context.Context) (bool, error) { return w.enforced, w.enforcedErr }
func (w windowDB) TestAllowlistHas(_ context.Context, kind, value string) (bool, error) {
	if w.has == nil {
		return false, nil
	}
	return w.has(kind, value)
}

func TestR84_GoSideAllowlistRefusesBeforeAnySMTP(t *testing.T) {
	for name, db := range map[string]func(*store.Store) windowDB{
		"not on the list": func(s *store.Store) windowDB { return windowDB{Store: s, enforced: true} },
		"lookup error": func(s *store.Store) windowDB {
			return windowDB{Store: s, enforced: true, has: func(string, string) (bool, error) { return true, errors.New("db down") }}
		},
		"window state unreadable": func(s *store.Store) windowDB {
			return windowDB{Store: s, enforcedErr: errors.New("db down"), has: func(string, string) (bool, error) { return false, nil }}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t, nil)
			e.enable()
			e.d.DB = db(e.disp)
			d := e.approved()
			r, err := e.d.RunOnce(ctx())
			if err != nil || r.Code != maildispatch.CodeFailed {
				t.Fatalf("%+v %v", r, err)
			}
			if row := e.row(d.ID); row.state != "failed" || row.result != testwindow.CodeNotAllowlisted {
				t.Fatalf("row %+v", row)
			}
			if e.smtp.Connections() != 0 || e.creds.Load() != 0 {
				t.Fatalf("SMTP connections %d, credential reads %d", e.smtp.Connections(), e.creds.Load())
			}
		})
	}
}

// The allowlisted recipient passes the Go check (exact lookup of every To and Cc address).
func TestR84_GoSideAllowlistPassesAnExactMatch(t *testing.T) {
	e := setup(t, nil)
	e.enable()
	var asked []string
	e.d.DB = windowDB{Store: e.disp, enforced: true, has: func(kind, value string) (bool, error) {
		asked = append(asked, kind+" "+value)
		return kind == "email" && value == rcpt, nil
	}}
	e.approved()
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
		t.Fatalf("%+v %v", r, err)
	}
	if len(asked) != 1 || asked[0] != "email "+rcpt {
		t.Fatalf("asked %v", asked)
	}
}
