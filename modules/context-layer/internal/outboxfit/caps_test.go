package outboxfit

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func (e *env) create(t *testing.T, client, key string) error {
	_, err := e.mcp.CreateDraft(ctx(t), client, key, "email", "email_new", "A",
		json.RawMessage(fmt.Sprintf(`{"to":"%s"}`, key)), json.RawMessage(`{"text":"x"}`), nil)
	return err
}

// AC9 / FF-MS-07: the global pending cap of 5 is enforced in SQL.
func TestAC9_GlobalPendingCapOfFive(t *testing.T) {
	e := setup(t)
	var ids []string
	for i := 0; i < 5; i++ {
		d, err := e.mcp.CreateDraft(ctx(t), fmt.Sprintf("client-%d", i), "k", "email", "email_new", "A",
			json.RawMessage(fmt.Sprintf(`{"to":"%d"}`, i)), json.RawMessage(`{"text":"x"}`), nil)
		if err != nil {
			t.Fatalf("draft %d: %v", i, err)
		}
		ids = append(ids, d.ID)
	}
	err := e.create(t, "client-6", "k6")
	if code(err) != "rate_limited" {
		t.Fatalf("6th pending draft: %v", err)
	}
	// A replay of an existing key is not a new draft and still succeeds at the cap.
	if d, err := e.mcp.CreateDraft(ctx(t), "client-0", "k", "email", "email_new", "A", json.RawMessage(`{"to":"0"}`), json.RawMessage(`{"text":"x"}`), nil); err != nil || !d.Replay || d.ID != ids[0] {
		t.Fatalf("replay at the cap: %+v %v", d, err)
	}
	// The same key with different content is a conflict, not a replay.
	if _, err := e.mcp.CreateDraft(ctx(t), "client-0", "k", "email", "email_new", "A", json.RawMessage(`{"to":"0"}`), json.RawMessage(`{"text":"changed"}`), nil); code(err) != "idempotency_conflict" {
		t.Fatalf("conflicting replay: %v", err)
	}
	// Leaving the pending state frees a slot.
	if r, err := e.mcp.CancelDraft(ctx(t), ids[0], "client-0"); err != nil || !r.OK {
		t.Fatalf("cancel: %+v %v", r, err)
	}
	if err := e.create(t, "client-6", "k6"); err != nil {
		t.Fatalf("after cancel: %v", err)
	}
}

// AC9: the cap holds across two MCP instances (two pools) racing in parallel.
func TestAC9_FFMS07_PendingCapHoldsAcrossTwoInstancesUnderConcurrency(t *testing.T) {
	e := setup(t)
	a := testutil.OpenRole(t, "context_mcp", 5)
	b := testutil.OpenRole(t, "context_mcp", 5)
	var ok, limited, other int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := a
			if i%2 == 1 {
				st = b
			}
			_, err := st.CreateDraft(ctx(t), fmt.Sprintf("bot-%d", i), "k", "email", "email_new", "A",
				json.RawMessage(fmt.Sprintf(`{"to":"%d"}`, i)), json.RawMessage(`{"text":"x"}`), nil)
			switch {
			case err == nil:
				atomic.AddInt32(&ok, 1)
			case code(err) == "rate_limited":
				atomic.AddInt32(&limited, 1)
			default:
				atomic.AddInt32(&other, 1)
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 5 || limited != 11 || other != 0 {
		t.Fatalf("ok=%d limited=%d other=%d, want 5/11/0", ok, limited, other)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE state = 'draft'`); n != 5 {
		t.Fatalf("pending rows = %d", n)
	}
}

// AC9: 20 drafts per client per hour, in SQL, per client.
func TestAC9_PerClientTwentyDraftsPerHour(t *testing.T) {
	e := setup(t)
	for i := 0; i < 20; i++ {
		d, err := e.mcp.CreateDraft(ctx(t), "grokbot-drafter", fmt.Sprintf("k%d", i), "email", "email_new", "A",
			json.RawMessage(fmt.Sprintf(`{"to":"%d"}`, i)), json.RawMessage(`{"text":"x"}`), nil)
		if err != nil {
			t.Fatalf("draft %d: %v", i, err)
		}
		if _, err := e.mcp.CancelDraft(ctx(t), d.ID, "grokbot-drafter"); err != nil { // keep the global cap out of the way
			t.Fatal(err)
		}
	}
	err := e.create(t, "grokbot-drafter", "k21")
	if code(err) != "rate_limited" {
		t.Fatalf("21st draft: %v", err)
	}
	var oe *store.OutboxError
	_ = errors.As(err, &oe)
	if oe == nil || oe.Cap != "client_hourly" || oe.RetryAfter <= 0 || oe.RetryAfter > time.Hour {
		t.Fatalf("21st draft detail: %+v", oe)
	}
	if err := e.create(t, "other-bot", "k1"); err != nil {
		t.Fatalf("another client was limited: %v", err)
	}
	// The window slides: aging the first draft past an hour frees one slot.
	e.replica(t, `UPDATE outbox.items SET created_at = now() - interval '61 minutes' WHERE id = (SELECT id FROM outbox.items WHERE created_by = 'grokbot-drafter' ORDER BY created_at LIMIT 1)`)
	if err := e.create(t, "grokbot-drafter", "k21"); err != nil {
		t.Fatalf("after the window slid: %v", err)
	}
}

// seedClaims inserts already-sent rows whose claimed_at are the given ages ago.
func (e *env) seedClaims(t *testing.T, channel, kind string, ages ...time.Duration) {
	t.Helper()
	var stmts []string
	for _, a := range ages {
		seq++
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO outbox.items (channel, kind, state, created_by, idempotency_key, risk_class, target, payload, content_sha256, provider_id, claimed_at, expires_at)
			VALUES ('%s', '%s', 'sent', 'seed', 'seed-%d', 'A', '{}', '{}', repeat('c', 64), 'seed-provider-%d', now() - interval '%d seconds', now())`,
			channel, kind, seq, seq, int(a.Seconds())))
	}
	e.replica(t, stmts...)
}

func (e *env) clearItems(t *testing.T) {
	e.replica(t, `TRUNCATE outbox.items, outbox.selfchat_evidence, outbox.approvals, outbox.approval_requests, outbox.passkey_credentials, outbox.send_notices`)
}

func rep(n int, d time.Duration) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = d + time.Duration(i)*time.Second
	}
	return out
}

func spread(n int, from, to time.Duration) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = from + (to-from)*time.Duration(i)/time.Duration(n)
	}
	return out
}

// AC9: WhatsApp 30/day, 6/hour and 3-per-10-minutes, email 20/day and 5/hour,
// reactions 60/day, all in SQL so MS-04 only has to call outbox_claim.
func TestAC9_SendCapsMatrix(t *testing.T) {
	e := setup(t)
	type tc struct {
		name               string
		channel, kind      string
		ages               []time.Duration
		allowed            bool
		cap                string
		retryMin, retryMax time.Duration
		seed               string
	}
	m := time.Minute
	h := time.Hour
	cases := []tc{
		{"wa empty", "whatsapp", "message", nil, true, "none", 0, 0, ""},
		{"wa 2 in 10min", "whatsapp", "message", rep(2, m), true, "none", 0, 0, ""},
		{"wa 3 in 10min", "whatsapp", "message", []time.Duration{1 * m, 4 * m, 9 * m}, false, "burst_10min", 50 * time.Second, 70 * time.Second, ""},
		{"wa 3 just outside 10min", "whatsapp", "message", []time.Duration{11 * m, 12 * m, 13 * m}, true, "none", 0, 0, ""},
		{"wa 5 in the hour", "whatsapp", "message", []time.Duration{11 * m, 15 * m, 20 * m, 30 * m, 40 * m}, true, "none", 0, 0, ""},
		{"wa 6 in the hour", "whatsapp", "message", []time.Duration{11 * m, 15 * m, 20 * m, 30 * m, 40 * m, 50 * m}, false, "hour", 9 * m, 11 * m, ""},
		{"wa 29 in the day", "whatsapp", "message", spread(29, 70*m, 23*h), true, "none", 0, 0, ""},
		{"wa 30 in the day", "whatsapp", "message", spread(30, 70*m, 23*h), false, "day", 1, 24 * h, ""},
		{"wa replies share the message caps", "whatsapp", "reply", []time.Duration{1 * m, 4 * m, 9 * m}, false, "burst_10min", 50 * time.Second, 70 * time.Second, "message"},
		{"wa reactions do not count toward messages", "whatsapp", "message", nil, true, "none", 0, 0, ""},
		{"email 4 in the hour", "email", "email_reply", []time.Duration{5 * m, 10 * m, 20 * m, 30 * m}, true, "none", 0, 0, ""},
		{"email 5 in the hour", "email", "email_reply", []time.Duration{5 * m, 10 * m, 20 * m, 30 * m, 40 * m}, false, "hour", 19 * m, 21 * m, ""},
		{"email 20 in the day", "email", "email_new", spread(20, 70*m, 23*h), false, "day", 1, 24 * h, ""},
		{"email 19 in the day", "email", "email_new", spread(19, 70*m, 23*h), true, "none", 0, 0, ""},
		{"wa edit kind is not enabled", "whatsapp", "edit", nil, false, "kind_not_enabled", 0, 0, ""},
		{"email bogus kind", "email", "message", nil, false, "kind_not_enabled", 0, 0, ""},
	}
	for _, c := range cases {
		e.clearItems(t)
		if c.name == "wa reactions do not count toward messages" {
			e.seedClaims(t, "whatsapp", "reaction", spread(60, m, 23*h)...)
		}
		seed := c.kind
		if c.seed != "" {
			seed = c.seed
		}
		e.seedClaims(t, c.channel, seed, c.ages...)
		got, err := e.dispatcher.SendCapsCheck(ctx(t), c.channel, c.kind)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.Allowed != c.allowed || got.Cap != c.cap {
			t.Errorf("%s: got %+v, want allowed=%v cap=%s", c.name, got, c.allowed, c.cap)
			continue
		}
		if !c.allowed && c.retryMax > 0 && (got.RetryAfter < c.retryMin || got.RetryAfter > c.retryMax) {
			t.Errorf("%s: retry %v not in [%v, %v]", c.name, got.RetryAfter, c.retryMin, c.retryMax)
		}
	}
	// Reactions: 59 allowed, 60 refused, and they do not eat the message caps.
	e.clearItems(t)
	e.seedClaims(t, "whatsapp", "reaction", spread(59, m, 23*h)...)
	if got, _ := e.dispatcher.SendCapsCheck(ctx(t), "whatsapp", "reaction"); !got.Allowed {
		t.Fatalf("59 reactions: %+v", got)
	}
	e.seedClaims(t, "whatsapp", "reaction", 30*m)
	if got, _ := e.dispatcher.SendCapsCheck(ctx(t), "whatsapp", "reaction"); got.Allowed || got.Cap != "day" {
		t.Fatalf("60 reactions: %+v", got)
	}
	if got, _ := e.dispatcher.SendCapsCheck(ctx(t), "whatsapp", "message"); !got.Allowed {
		t.Fatalf("reactions consumed message caps: %+v", got)
	}
}

// AC9: the caps bind in the real claim path, not only in the check function.
func TestAC9_ClaimEnforcesTheWhatsAppBurstCap(t *testing.T) {
	e := setup(t)
	e.enable(t, "whatsapp")
	for i := 0; i < 3; i++ {
		e.sendOne(t, "whatsapp", "message")
	}
	d := e.draft(t, "grokbot-drafter", "whatsapp", "message", "A")
	e.approve(t, d)
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0AAAA0000FFFF", time.Minute)
	if err != nil || c.Code != "rate_limited" || c.RetryAfter <= 0 || c.RetryAfter > 10*time.Minute || c.ID != "" {
		t.Fatalf("4th send in 10 minutes: %+v %v", c, err)
	}
	if e.state(t, d.ID) != "approved" {
		t.Fatal("a rate-limited claim changed state")
	}
	// Age the three sends past the burst window: the 4th is claimed.
	e.exec(t, `UPDATE outbox.items SET claimed_at = now() - interval '15 minutes' WHERE state = 'sent'`)
	c, err = e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0AAAA0000FFFF", time.Minute)
	if err != nil || c.Code != "ok" || c.ID != d.ID {
		t.Fatalf("after the window: %+v %v", c, err)
	}
}
