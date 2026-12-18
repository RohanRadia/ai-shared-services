package approval

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func email(body string) (json.RawMessage, json.RawMessage) {
	t, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{"a@example.invalid", "b@example.invalid"}, "cc": []string{"c@example.invalid"}})
	p, _ := json.Marshal(map[string]any{"subject": "Hello", "body_text": body})
	return t, p
}

// AC3: the hash covers exactly what is shown, and any change changes it.
func TestCanonicalHashCoversEveryShownField(t *testing.T) {
	tg, pl := email("body one")
	base, err := Build("d1", "email", "email_new", tg, pl)
	if err != nil {
		t.Fatal(err)
	}
	if base.Hash() != mustBuild(t, "d1", "email", "email_new", tg, pl).Hash() {
		t.Fatal("not deterministic")
	}
	variants := map[string]Canonical{}
	tg2, pl2 := email("body two")
	variants["body"] = mustBuild(t, "d1", "email", "email_new", tg2, pl2)
	variants["draft id"] = mustBuild(t, "d2", "email", "email_new", tg, pl)
	variants["kind"] = mustBuild(t, "d1", "email", "email_reply", tg, pl)
	tg3, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{"b@example.invalid", "a@example.invalid"}, "cc": []string{"c@example.invalid"}})
	variants["recipient order"] = mustBuild(t, "d1", "email", "email_new", tg3, pl)
	tg4, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{"a@example.invalid"}, "cc": []string{"b@example.invalid", "c@example.invalid"}})
	variants["to vs cc"] = mustBuild(t, "d1", "email", "email_new", tg4, pl)
	pl5, _ := json.Marshal(map[string]any{"subject": "Hello", "body_text": "body one", "attachments": []map[string]any{{
		"staging_id": "11111111-2222-4333-8444-555555555555", "filename": "a.pdf", "mime": "application/pdf",
		"size": 123, "sha256": strings.Repeat("a", 64), "generation": 1, "disposition": "attachment",
	}}})
	variants["attachment"] = mustBuild(t, "d1", "email", "email_new", tg, pl5)
	seen := map[string]string{base.Hash(): "base"}
	for name, c := range variants {
		if prev, dup := seen[c.Hash()]; dup {
			t.Errorf("%s hashes like %s", name, prev)
		}
		seen[c.Hash()] = name
	}
	// Every recipient, the subject and the body are fields of the page.
	names := map[string]int{}
	for _, f := range base.Fields {
		names[f.Name]++
	}
	if names["to"] != 2 || names["cc"] != 1 || names["subject"] != 1 || names["body"] != 1 || names["from"] != 1 {
		t.Fatalf("fields %v", names)
	}
	if !strings.HasPrefix(string(base.Bytes()), CanonVersion+"\n") {
		t.Fatal("no version line")
	}
}

func mustBuild(t *testing.T, id, ch, kind string, tg, pl json.RawMessage) Canonical {
	t.Helper()
	c, err := Build(id, ch, kind, tg, pl)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A field the generator does not know is refused, never silently left out of the hash; unsafe
// text and oversize fields are refused, never cut.
func TestBuildRefusesWhatItCannotShowFaithfully(t *testing.T) {
	tg, _ := email("x")
	bad := map[string]json.RawMessage{
		"unknown payload key": json.RawMessage(`{"subject":"s","body_text":"b","bcc":["x@example.invalid"]}`),
		"bidi override":       json.RawMessage(`{"subject":"s","body_text":"a‮b"}`),
		"zero width":          json.RawMessage(`{"subject":"s","body_text":"a​b"}`),
		"control":             json.RawMessage(`{"subject":"s","body_text":"a\u0007b"}`),
		"empty body":          json.RawMessage(`{"subject":"s","body_text":"  "}`),
	}
	for name, pl := range bad {
		if _, err := Build("d", "email", "email_new", tg, pl); !errors.Is(err, ErrUnrenderable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	big, _ := json.Marshal(map[string]any{"subject": "s", "body_text": strings.Repeat("a", MaxFieldBytes+1)})
	if _, err := Build("d", "email", "email_new", tg, big); !errors.Is(err, ErrUnrenderable) {
		t.Errorf("oversize: %v", err)
	}
	ok, _ := json.Marshal(map[string]any{"subject": "s", "body_text": strings.Repeat("a", MaxFieldBytes)})
	if _, err := Build("d", "email", "email_new", tg, ok); err != nil {
		t.Errorf("a body at the limit: %v", err)
	}
	if _, err := Build("d", "email", "email_new", json.RawMessage(`{"mode":"new","from":"o@example.invalid","to":["a@example.invalid"],"cc":[],"x":1}`), ok); !errors.Is(err, ErrUnrenderable) {
		t.Errorf("unknown target key: %v", err)
	}
	// WhatsApp: a text, a reaction; both or neither is refused. Emoji joiners are fine.
	wt := json.RawMessage(`{"chat_jid":"15550100123@s.whatsapp.net","is_group":false,"handle_kind":"whatsapp_jid","handle":"15550100123@s.whatsapp.net"}`)
	if _, err := Build("d", "whatsapp", "message", wt, json.RawMessage(`{"text":"hi 👨‍👩‍👧"}`)); err != nil {
		t.Errorf("emoji joiners: %v", err)
	}
	for _, p := range []string{`{}`, `{"text":"a","emoji":"b"}`} {
		if _, err := Build("d", "whatsapp", "message", wt, json.RawMessage(p)); !errors.Is(err, ErrUnrenderable) {
			t.Errorf("payload %s: %v", p, err)
		}
	}
}

// AC4: the challenge is bound to the hash and the nonce, the nonce is 256 bits and stored only hashed.
func TestChallengeIsBoundToHashAndNonce(t *testing.T) {
	n1, _ := NewNonce()
	n2, _ := NewNonce()
	if len(n1) < 16 || len(n1) != 32 || string(n1) == string(n2) {
		t.Fatal("nonce")
	}
	h1, h2 := strings.Repeat("a", 64), strings.Repeat("b", 64)
	c11, _ := Challenge(h1, n1)
	c12, _ := Challenge(h1, n2)
	c21, _ := Challenge(h2, n1)
	if string(c11) == string(c12) || string(c11) == string(c21) || len(c11) != 32 {
		t.Fatal("the challenge is not bound to both inputs")
	}
	if _, err := Challenge(h1, nil); err == nil {
		t.Fatal("a missing nonce produced a challenge")
	}
	if _, err := Challenge("zz", n1); err == nil {
		t.Fatal("a bad hash produced a challenge")
	}
	if NonceHash(n1) == EncodeNonce(n1) || len(NonceHash(n1)) != 64 {
		t.Fatal("nonce hash")
	}
	if _, err := DecodeNonce(EncodeNonce(n1[:16])); err == nil {
		t.Fatal("a 128-bit nonce decoded where 256 is required")
	}
}
