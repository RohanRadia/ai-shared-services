package testwindow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

const (
	lid   = "10000000000000@lid"
	gmail = "owner-alerts@example.com"
)

type fake struct {
	enforced    bool
	enforcedErr error
	hasErr      error
	rows        map[string]bool
	asked       int
}

func (f *fake) TestWindowEnforced(context.Context) (bool, error) { return f.enforced, f.enforcedErr }
func (f *fake) TestAllowlistHas(_ context.Context, kind, value string) (bool, error) {
	f.asked++
	if f.hasErr != nil {
		return false, f.hasErr
	}
	return f.rows[kind+" "+value], nil
}

func seeded() *fake {
	return &fake{enforced: true, rows: map[string]bool{"whatsapp_lid " + lid: true, "email " + gmail: true}}
}

func TestWhatsAppExactOnly(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, kind, jid string
		group, self     bool
		want            bool
	}{
		{"lid", "message", lid, false, false, true},
		{"reply", "reply", lid, false, false, true},
		{"reaction", "reaction", lid, false, false, false},
		{"group", "message", lid, true, false, false},
		{"self", "message", lid, false, true, false},
		{"wrong lid", "message", "10000000000001@lid", false, false, false},
		{"jid form", "message", "10000000000000@s.whatsapp.net", false, false, false},
		{"group jid", "message", "120363000000000001@g.us", true, false, false},
		{"empty", "message", "", false, false, false},
	}
	for _, c := range cases {
		if got := WhatsApp(ctx, seeded(), c.kind, c.group, c.self, c.jid); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if WhatsApp(ctx, &fake{enforced: true, hasErr: errors.New("x"), rows: seeded().rows}, "message", false, false, lid) {
		t.Error("lookup error passed")
	}
	if WhatsApp(ctx, &fake{enforcedErr: errors.New("x"), rows: map[string]bool{}}, "message", false, false, lid) {
		t.Error("unreadable window with an empty list passed")
	}
	if WhatsApp(ctx, nil, "message", false, false, lid) {
		t.Error("no checker passed")
	}
	if WhatsApp(ctx, &fake{enforced: true}, "message", false, false, lid) {
		t.Error("empty allowlist passed")
	}
	if !WhatsApp(ctx, &fake{}, "message", true, false, "120363000000000001@g.us") {
		t.Error("an unenforced window refused")
	}
}

func TestEmailExactOnly(t *testing.T) {
	ctx := context.Background()
	mk := func(m map[string]any) json.RawMessage { b, _ := json.Marshal(m); return b }
	cases := []struct {
		name   string
		target json.RawMessage
		want   bool
	}{
		{"exact", mk(map[string]any{"mode": "new", "to": []string{gmail}, "cc": []string{}}), true},
		{"no cc key", mk(map[string]any{"mode": "new", "to": []string{gmail}}), true},
		{"upper case", mk(map[string]any{"to": []string{"example-org17@example.org"}}), false},
		{"display name", mk(map[string]any{"to": []string{"the owner <" + gmail + ">"}}), false},
		{"list in one", mk(map[string]any{"to": []string{gmail + ", x@example.invalid"}}), false},
		{"padded", mk(map[string]any{"to": []string{" " + gmail}}), false},
		{"second to", mk(map[string]any{"to": []string{gmail, "x@example.invalid"}}), false},
		{"cc other", mk(map[string]any{"to": []string{gmail}, "cc": []string{"x@example.invalid"}}), false},
		{"bcc", mk(map[string]any{"to": []string{gmail}, "bcc": []string{}}), false},
		{"empty to", mk(map[string]any{"to": []string{}}), false},
		{"no to", mk(map[string]any{"cc": []string{gmail}}), false},
		{"to string", mk(map[string]any{"to": gmail}), false},
		{"not json", json.RawMessage(`{`), false},
		{"null", json.RawMessage(`null`), false},
	}
	for _, c := range cases {
		if got := Email(ctx, seeded(), c.target); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	ok := mk(map[string]any{"to": []string{gmail}})
	if Email(ctx, &fake{enforced: true, hasErr: errors.New("x")}, ok) || Email(ctx, nil, ok) || Email(ctx, &fake{enforced: true}, ok) {
		t.Error("lookup error, no checker or an empty list passed")
	}
}

func TestSelfChatNeverWhileEnforced(t *testing.T) {
	ctx := context.Background()
	if SelfChat(ctx, seeded()) || SelfChat(ctx, nil) || SelfChat(ctx, &fake{enforcedErr: errors.New("x")}) {
		t.Fatal("self chat allowed")
	}
	if !SelfChat(ctx, &fake{}) {
		t.Fatal("an unenforced window refused the self chat")
	}
}
