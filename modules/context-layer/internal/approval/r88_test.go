package approval_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/example-org/ai-context-layer/internal/approval"
)

// Round 88: Option R's HTTP routes no longer hang off P. With P off and R selectable the card
// (/r/{token}), the tap (/r/{token}/tap) and /static/* are served; the P routes (/a/*, /enrol*)
// stay 503. With both off everything but /healthz is 503. The R gates in SQL are unchanged.

// pOffROn turns the env's server and requester into "P off, R selectable".
func (e *env) pOffROn() {
	e.t.Helper()
	e.openR()
	recheck := func(context.Context, string, string, json.RawMessage) bool { return e.eligible }
	e.srv = &approval.Server{Enabled: false, DB: e.approval, Recheck: recheck, ROrigins: []string{origin},
		R: approval.RConfig{Enabled: true, VerifiedBy: fixtureAcceptance}}
	e.req.Enabled = false
}

func TestR88_RServedWithPOff(t *testing.T) {
	e := newEnv(t)
	e.pOffROn()

	// The requester makes an R link with P off; the card and the tap work.
	_, l, err := e.rRequest(complaintBody)
	if err != nil {
		t.Fatalf("R request with P off: %v", err)
	}
	if w := e.do("GET", l.path, nil); w.Code != 200 {
		t.Fatalf("R card with P off: %d %s", w.Code, w.Body.String())
	}
	if c, cd := e.tap(l, l.nonce); c != 200 {
		t.Fatalf("R tap with P off: %d %s", c, cd)
	}

	// An unknown token takes the ordinary R path (not found), never the global P 503.
	for _, c := range []struct{ m, p string }{{"GET", "/r/unknown"}, {"POST", "/r/unknown/tap"}} {
		if w := e.do(c.m, c.p, map[string]any{"nonce": "x"}); w.Code == 503 {
			t.Errorf("%s %s with P off and R on: 503 %s", c.m, c.p, w.Body.String())
		}
	}
	if w := e.do("GET", "/healthz", nil); w.Code != 200 {
		t.Errorf("/healthz: %d", w.Code)
	}
	if w := e.do("GET", "/static/style.css", nil); w.Code != 200 {
		t.Errorf("/static/style.css with P off and R on: %d", w.Code)
	}
	// P routes stay off.
	for _, c := range []struct{ m, p string }{
		{"GET", "/a/abc"}, {"POST", "/a/abc/begin"}, {"POST", "/a/abc/approve"},
		{"GET", "/enrol"}, {"POST", "/enrol/begin"}, {"POST", "/enrol/assert/begin"},
		{"POST", "/enrol/assert/finish"}, {"POST", "/enrol/finish"},
	} {
		if w := e.do(c.m, c.p, map[string]any{}); w.Code != 503 {
			t.Errorf("%s %s with P off: %d, want 503", c.m, c.p, w.Code)
		}
	}
	// The pinned origin still applies to R POSTs without an RP.
	r := httptest.NewRequest("POST", "/r/unknown/tap", nil)
	r.Header.Set("Origin", "https://evil.example.invalid")
	w := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("foreign Origin on an R tap with P off: %d, want 403", w.Code)
	}
}

func TestR88_RNotServedWhenUnselectableOrUnpinned(t *testing.T) {
	e := newEnv(t)
	e.pOffROn()
	for name, srv := range map[string]*approval.Server{
		"P off, R off":      {DB: e.approval, ROrigins: []string{origin}},
		"R flag, no vb":     {DB: e.approval, ROrigins: []string{origin}, R: approval.RConfig{Enabled: true}},
		"R on, no origins":  {DB: e.approval, R: approval.RConfig{Enabled: true, VerifiedBy: fixtureAcceptance}},
		"R on, no database": {ROrigins: []string{origin}, R: approval.RConfig{Enabled: true, VerifiedBy: fixtureAcceptance}},
	} {
		e.srv = srv
		for _, c := range []struct{ m, p string }{{"GET", "/r/abc"}, {"POST", "/r/abc/tap"}, {"GET", "/static/style.css"}, {"GET", "/a/abc"}} {
			if w := e.do(c.m, c.p, map[string]any{"nonce": "x"}); w.Code != 503 {
				t.Errorf("%s: %s %s = %d, want 503", name, c.m, c.p, w.Code)
			}
		}
		if w := e.do("GET", "/healthz", nil); w.Code != 200 {
			t.Errorf("%s: /healthz %d", name, w.Code)
		}
	}
}

// P's Enabled gates P only: CreateWith R works with it off (when R is selectable), while
// Create and CreateWith P still refuse with approval_disabled.
func TestR88_RequesterRDoesNotNeedP(t *testing.T) {
	e := newEnv(t)
	e.pOffROn()
	d := e.draftEmail("A", complaintBody)
	if _, err := e.req.Create(bg(), "grokbot-drafter", d.ID); err == nil || err.(*approval.RefusedError).Code != approval.CodeDisabled {
		t.Errorf("Create with P off: %v", err)
	}
	if _, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "P"); err == nil || err.(*approval.RefusedError).Code != approval.CodeDisabled {
		t.Errorf("CreateWith P with P off: %v", err)
	}
	if _, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "X"); err == nil {
		t.Error("CreateWith with an unknown method succeeded")
	}
	if _, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R"); err != nil {
		t.Errorf("CreateWith R with P off and R selectable: %v", err)
	}
	e.req.R = approval.RConfig{}
	if _, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R"); err == nil || err.(*approval.RefusedError).Code != approval.CodeREnabled {
		t.Errorf("CreateWith R with R off: %v", err)
	}
}
