package selfchat

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const hash64 = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"

func wa(kind, text string, extra map[string]any) Draft {
	tg := map[string]any{"chat_jid": "15550100123@s.whatsapp.net", "is_group": false}
	for k, v := range extra {
		tg[k] = v
	}
	tb, _ := json.Marshal(tg)
	pb, _ := json.Marshal(map[string]any{"text": text})
	return Draft{ID: "0f0e0d0c-0000-4000-8000-000000000001", Channel: "whatsapp", Kind: kind, RiskClass: "B", Hash: hash64,
		ExpiresAt: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC), Target: tb, Payload: pb}
}

func TestParseReplyIsExact(t *testing.T) {
	good := map[string][2]string{"YES a1b2": {"YES", "a1b2"}, "NO 0000": {"NO", "0000"}, "  YES a1b2\n": {"YES", "a1b2"}}
	for in, want := range good {
		d, p, ok := ParseReply(in)
		if !ok || d != want[0] || p != want[1] {
			t.Errorf("%q -> %q %q %v", in, d, p, ok)
		}
	}
	for _, in := range []string{
		"", "YES", "yes a1b2", "Yes a1b2", "YES  a1b2", "YES a1b", "YES a1b2c", "YES A1B2", "YES a1bg", "YES a1b2 please",
		"MAYBE a1b2", "YES\ta1b2", "YES a1b2\nYES a1b2", "👍", "YES a1b2‮", "Y E S a1b2", "NO", "NO a1b2 YES a1b2",
	} {
		if d, p, ok := ParseReply(in); ok {
			t.Errorf("%q accepted as %q %q", in, d, p)
		}
	}
}

func TestRenderShowsTheFullBodyThePrefixAndNoNumber(t *testing.T) {
	body := strings.Repeat("x", 3989) + " FINAL-WORD"
	out, err := Render(wa("message", body, map[string]any{"display_name": "Fake‮ Person"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{body, "YES a1b2", "NO a1b2", "class B", "Draft 0f0e0d0c", "hash a1b2", "2026-12-01 09:30 UTC", "****0123", "(Fake Person)"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q", want)
		}
	}
	if strings.Contains(out, "15550100123") || strings.ContainsRune(out, '‮') || strings.Contains(out, hash64) {
		t.Errorf("the preview leaks a number, a bidi character or the full hash:\n%s", out)
	}
}

func TestRenderRefusesWhatItCannotShowFaithfully(t *testing.T) {
	cases := map[string]struct {
		text string
		want error
	}{
		"4001 characters":   {strings.Repeat("é", 4001), ErrBodyTooLong},
		"bidi override":     {"hi ‮evil", ErrUnsafe},
		"bidi isolate":      {"hi ⁦evil⁩", ErrUnsafe},
		"control character": {"hi \x07", ErrUnsafe},
		"zero width space":  {"hi​there", ErrUnsafe},
		"line separator":    {"hi there", ErrUnsafe},
		"carriage return":   {"hi\rthere", ErrUnsafe},
		"empty":             {"   ", ErrNotRenderable},
	}
	for name, c := range cases {
		if _, err := Render(wa("message", c.text, nil)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// 4,000 exactly, a newline, a tab and an emoji joiner sequence are fine.
	for name, text := range map[string]string{
		"4000":  strings.Repeat("é", 4000),
		"lines": "line one\n\tline two",
		"emoji": "family \U0001F468‍\U0001F469‍\U0001F467",
	} {
		if _, err := Render(wa("message", text, nil)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRenderShapes(t *testing.T) {
	if out, err := Render(wa("reaction", "", nil)); err == nil {
		t.Fatalf("a reaction with no emoji rendered: %s", out)
	}
	rd := wa("reaction", "", nil)
	rd.Payload = json.RawMessage(`{"emoji":"👍"}`)
	if out, err := Render(rd); err != nil || !strings.Contains(out, "Reaction: 👍") {
		t.Fatalf("%v %s", err, out)
	}
	grp := wa("message", "hello group", map[string]any{"chat_jid": "120363000000000001@g.us", "is_group": true, "group_size": 7})
	if out, err := Render(grp); err != nil || !strings.Contains(out, "to a group of 7") || strings.Contains(out, "1200") {
		t.Fatalf("%v %s", err, out)
	}
	lid := wa("message", "hello", map[string]any{"chat_jid": "198765432100123@lid"})
	if out, _ := Render(lid); !strings.Contains(out, "to ****\n") {
		t.Fatalf("a LID is shown as digits:\n%s", out)
	}
	rp := wa("reply", "my answer", map[string]any{"quote": map[string]any{"text": "their question ‮"}})
	if out, err := Render(rp); err != nil || !strings.Contains(out, "Replying to: their question ") || strings.ContainsRune(out, '‮') {
		t.Fatalf("%v %s", err, out)
	}
	bad := wa("message", "x", nil)
	bad.Hash = "abc"
	if _, err := Render(bad); err == nil {
		t.Fatal("a short hash rendered")
	}
	other := wa("message", "x", nil)
	other.Channel = "sms"
	if _, err := Render(other); err == nil {
		t.Fatal("an unknown channel rendered")
	}
}

func TestRenderEmail(t *testing.T) {
	tg, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.invalid", "to": []string{"someone@example.invalid"}, "cc": []string{}})
	pb, _ := json.Marshal(map[string]any{"subject": "Hello", "body_text": "FAKE-EMAIL-BODY"})
	out, err := Render(Draft{ID: "0f0e0d0c-0000-4000-8000-000000000002", Channel: "email", Kind: "email_new", RiskClass: "B", Hash: hash64,
		ExpiresAt: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC), Target: tg, Payload: pb})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"EMAIL (new)", "To: someone@example.invalid", "Subject: Hello", "FAKE-EMAIL-BODY", "YES a1b2"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q", want)
		}
	}
	pb, _ = json.Marshal(map[string]any{"subject": "Hello", "body_text": strings.Repeat("a", 4001)})
	if _, err := Render(Draft{ID: "x", Channel: "email", Kind: "email_new", RiskClass: "B", Hash: hash64, Target: tg, Payload: pb}); !errors.Is(err, ErrBodyTooLong) {
		t.Fatalf("a long email: %v", err)
	}
}
