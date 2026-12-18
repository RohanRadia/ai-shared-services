package mailcompose

import (
	"encoding/json"
	"errors"
	"net/mail"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	from  = "owner@example.invalid"
	alice = "alice@example.invalid"
	bob   = "bob@example.invalid"
)

func raw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNormalizeAddress(t *testing.T) {
	good := map[string]string{
		"Alice@Example.INVALID":    "alice@example.invalid",
		"a.b+tag@example.invalid":  "a.b+tag@example.invalid",
		"x@bücher.example":         "x@xn--bcher-kva.example", // IDN shows as punycode
		"x@XN--BCHER-KVA.example":  "x@xn--bcher-kva.example",
		" padded@example.invalid ": "padded@example.invalid",
	}
	for in, want := range good {
		got, err := NormalizeAddress(in)
		if err != nil || got != want {
			t.Errorf("%q -> %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", "plain", "@example.invalid", "a@", "a@b", // no dot in domain
		"Alice <alice@example.invalid>",               // display name
		"\"a b\"@example.invalid",                     // quoted local part
		"a@example.invalid\r\nBcc: x@example.invalid", // header injection
		"a@example.invalid\nBcc: x@example.invalid",
		"a@example.invalid, b@example.invalid", // a list
		"ü@example.invalid",                    // non-ASCII local part
		"a@exa\u202emple.invalid",              // bidi override
		"a\u0000@example.invalid",
		"a@example.invalid (comment)",
		"<a@example.invalid>",
		"a..b@example.invalid",
		strings.Repeat("a", 250) + "@example.invalid",
	}
	for _, in := range bad {
		if got, err := NormalizeAddress(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		} else if strings.Contains(err.Error(), "example") {
			t.Errorf("error echoes the value: %v", err)
		}
	}
}

func TestSubjectAndBodyRejectControlAndBidi(t *testing.T) {
	for _, s := range []string{"hi\r\nBcc: x@example.invalid", "hi\nthere", "a\u202eb", "a\u2066b", "a\u200bb", "a\x00b", "a\u2028b", "", "  "} {
		if CheckSubject(s) == nil {
			t.Errorf("subject %q accepted", s)
		}
	}
	if CheckSubject("Lunch? 🥪 Thursday") != nil {
		t.Error("an ordinary subject with an emoji was refused")
	}
	for _, s := range []string{"a\u202eb", "a\x00b", "a\x1bb[31m", "a\u200fb", "a\rb"} {
		if _, err := CheckBody(s); err == nil {
			t.Errorf("body %q accepted", s)
		}
	}
	got, err := CheckBody("line one\r\nline two\ttabbed")
	if err != nil || got != "line one\nline two\ttabbed" {
		t.Errorf("CRLF should fold to LF: %q %v", got, err)
	}
	if _, err := CheckBody(strings.Repeat("x", MaxBodyRunes+1)); !errors.Is(err, ErrBodyTooLong) {
		t.Errorf("over-long body: %v", err)
	}
	if _, err := CheckBody(strings.Repeat("é", MaxBodyRunes)); err != nil {
		t.Errorf("4000 runes (multi-byte) must be fine: %v", err)
	}
	if StripUnsafe("a\u202eb\x00c\r\nd", true) != "abc\nd" {
		t.Errorf("StripUnsafe: %q", StripUnsafe("a\u202eb\x00c\r\nd", true))
	}
}

func goodTarget() (json.RawMessage, json.RawMessage) {
	t := Target{Mode: ModeReply, From: from, To: []string{alice}, Cc: []string{bob}, SourceFrom: alice}
	p := Payload{Subject: "Re: lunch", BodyText: "Thursday works.\n", InReplyTo: "<parent1@mail.example.invalid>",
		References: []string{"<root0@mail.example.invalid>", "<parent1@mail.example.invalid>"}}
	b1, _ := json.Marshal(t)
	b2, _ := json.Marshal(p)
	return b1, b2
}

// AC8: the preview is canonical and shows punycode, From fixed.
func TestPreviewShowsPunycodeAndFixedFrom(t *testing.T) {
	tgt := Target{Mode: ModeNew, From: from, To: []string{"pay@xn--pypal-4ve.example"}}
	pl := Payload{Subject: "Invoice", BodyText: "See attached.\n"}
	p, err := Preview(raw(t, tgt), raw(t, pl))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"From: " + from, "To: pay@xn--pypal-4ve.example", "Subject: Invoice", "See attached."} {
		if !strings.Contains(p, want) {
			t.Errorf("preview lacks %q:\n%s", want, p)
		}
	}
	// A stored row with a non-canonical (Unicode) address is not previewed at all.
	bad := Target{Mode: ModeNew, From: from, To: []string{"pay@pаypal.example"}} // Cyrillic a
	if _, err := Preview(raw(t, bad), raw(t, pl)); err == nil {
		t.Error("a non-ASCII domain reached the preview")
	}
}

// AC8 / FF-MS-10: MIME recipients equal the hashed target; fixed header list.
func TestRenderMIMEMatchesTargetAndUsesFixedHeaders(t *testing.T) {
	tj, pj := goodTarget()
	date := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	mime, err := RenderMIME(tj, pj, "<send1@mail.example.invalid>", date)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyMIME(mime, tj); err != nil {
		t.Fatalf("own output fails verification: %v\n%s", err, mime)
	}
	msg, err := mail.ReadMessage(strings.NewReader(string(mime)))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range msg.Header {
		keys = append(keys, k)
		if !slices.Contains(AllowedHeaders, k) {
			t.Errorf("header %s is not in the fixed list", k)
		}
	}
	sort.Strings(keys)
	for _, must := range []string{"From", "To", "Subject", "Date", "Message-Id", "In-Reply-To", "References", "Mime-Version", "Content-Type"} {
		if !slices.Contains(keys, must) {
			t.Errorf("missing %s in %v", must, keys)
		}
	}
	for _, never := range []string{"Bcc", "Reply-To", "Sender", "Return-Path", "X-Mailer"} {
		if slices.Contains(keys, never) {
			t.Errorf("header %s must never be written", never)
		}
	}
	if got, _ := msg.Header.AddressList("From"); len(got) != 1 || got[0].Address != from {
		t.Errorf("From = %v", got)
	}
	if h := msg.Header.Get("References"); !strings.Contains(h, "root0@") || !strings.Contains(h, "parent1@") {
		t.Errorf("References = %q", h)
	}
}

func TestVerifyMIMERefusesAnyDifference(t *testing.T) {
	tj, pj := goodTarget()
	mime, err := RenderMIME(tj, pj, "<send1@mail.example.invalid>", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s := string(mime)
	mutations := map[string]string{
		"extra Bcc":        strings.Replace(s, "Subject:", "Bcc: evil@example.invalid\r\nSubject:", 1),
		"extra To address": strings.Replace(s, "To: <"+alice+">", "To: <"+alice+">, <evil@example.invalid>", 1),
		"dropped Cc":       strings.Replace(s, "Cc: <"+bob+">\r\n", "", 1),
		"other From":       strings.Replace(s, "From: <"+from+">", "From: <evil@example.invalid>", 1),
		"Reply-To added":   strings.Replace(s, "Subject:", "Reply-To: evil@example.invalid\r\nSubject:", 1),
		"custom header":    strings.Replace(s, "Subject:", "X-Evil: 1\r\nSubject:", 1),
		"second From":      strings.Replace(s, "Subject:", "From: evil@example.invalid\r\nSubject:", 1),
		"second To":        strings.Replace(s, "Subject:", "To: evil@example.invalid\r\nSubject:", 1),
	}
	for name, m := range mutations {
		if m == s {
			t.Fatalf("%s: mutation did not apply", name)
		}
		if err := VerifyMIME([]byte(m), tj); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "evil") {
			t.Errorf("%s: error echoes an address: %v", name, err)
		}
	}
	if err := VerifyMIME([]byte("not mime at all"), tj); err == nil {
		t.Error("garbage accepted")
	}
}

func TestRenderRefusesInjectionAndBadIDs(t *testing.T) {
	tj, pj := goodTarget()
	if _, err := RenderMIME(tj, pj, "<x@y.invalid>\r\nBcc: z@example.invalid", time.Now()); err == nil {
		t.Error("message id with CRLF accepted")
	}
	var p Payload
	_ = json.Unmarshal(pj, &p)
	p.Subject = "hi\r\nBcc: evil@example.invalid"
	if _, err := RenderMIME(tj, raw(t, p), "<x@y.invalid>", time.Now()); err == nil {
		t.Error("subject with CRLF rendered")
	}
	p.Subject = "ok"
	p.InReplyTo = "<a@b.invalid>\r\nBcc: evil@example.invalid"
	if _, err := RenderMIME(tj, raw(t, p), "<x@y.invalid>", time.Now()); err == nil {
		t.Error("In-Reply-To with CRLF rendered")
	}
}

// FF-MS-10 threading goldens: In-Reply-To and References per RFC 5322 3.6.4.
func TestThreadHeaders(t *testing.T) {
	cases := []struct {
		name     string
		id, irt  string
		refs     []string
		wantIRT  string
		wantRefs []string
	}{
		{"parent with references", "<c@x.invalid>", "<b@x.invalid>", []string{"<a@x.invalid>", "<b@x.invalid>"}, "<c@x.invalid>", []string{"<a@x.invalid>", "<b@x.invalid>", "<c@x.invalid>"}},
		{"parent with only in-reply-to", "<b@x.invalid>", "<a@x.invalid>", nil, "<b@x.invalid>", []string{"<a@x.invalid>", "<b@x.invalid>"}},
		{"first message in a thread", "<a@x.invalid>", "", nil, "<a@x.invalid>", []string{"<a@x.invalid>"}},
		{"ids without angle brackets", "a@x.invalid", "", []string{"r@x.invalid"}, "<a@x.invalid>", []string{"<r@x.invalid>", "<a@x.invalid>"}},
		{"malformed ids are dropped, not repaired", "<a b@x.invalid>", "", []string{"<ok@x.invalid>", "<bad\r\n@x.invalid>"}, "", []string{"<ok@x.invalid>"}},
		{"no ids at all", "", "", nil, "", nil},
	}
	for _, c := range cases {
		irt, refs := ThreadHeaders(c.id, c.irt, c.refs)
		if irt != c.wantIRT || !slices.Equal(refs, c.wantRefs) {
			t.Errorf("%s: got %q %v, want %q %v", c.name, irt, refs, c.wantIRT, c.wantRefs)
		}
	}
	var long []string
	for i := 0; i < 30; i++ {
		long = append(long, "<m"+string(rune('a'+i%26))+string(rune('a'+i/26))+"@x.invalid>")
	}
	if _, refs := ThreadHeaders("<p@x.invalid>", "", long); len(refs) != 20 || refs[19] != "<p@x.invalid>" {
		t.Errorf("references should keep the newest 20, got %d", len(refs))
	}
}

func TestValidateRefusesNonCanonicalRows(t *testing.T) {
	pl := Payload{Subject: "s", BodyText: "b"}
	for name, tgt := range map[string]Target{
		"upper-case recipient": {Mode: ModeNew, From: from, To: []string{"Alice@example.invalid"}},
		"duplicate":            {Mode: ModeNew, From: from, To: []string{alice}, Cc: []string{alice}},
		"no recipients":        {Mode: ModeNew, From: from},
		"unknown mode":         {Mode: "bcc", From: from, To: []string{alice}},
		"11 recipients":        {Mode: ModeNew, From: from, To: []string{"a@x.invalid", "b@x.invalid", "c@x.invalid", "d@x.invalid", "e@x.invalid", "f@x.invalid", "g@x.invalid", "h@x.invalid", "i@x.invalid", "j@x.invalid", "k@x.invalid"}},
	} {
		if err := Validate(tgt, pl); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := Validate(Target{Mode: ModeNew, From: from, To: []string{alice}}, Payload{Subject: "s", BodyText: "b\r\n"}); err == nil {
		t.Error("a body that was not folded to LF was accepted")
	}
}
