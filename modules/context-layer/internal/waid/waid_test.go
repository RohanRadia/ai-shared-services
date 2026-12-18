package waid

import "testing"

func TestPhoneE164IsExactAndNeverGuesses(t *testing.T) {
	ok := map[string]string{
		"15550100001@s.whatsapp.net":     "+15550100001",
		"15550100001:12@s.whatsapp.net":  "+15550100001",
		"15550100001.0:3@s.whatsapp.net": "+15550100001",
	}
	for in, want := range ok {
		if got, good := PhoneE164(in); !good || got != want {
			t.Errorf("%s: %q %v", in, got, good)
		}
	}
	for _, bad := range []string{
		"07700900001@s.whatsapp.net", "abc15550100001@s.whatsapp.net", "15550100001@lid",
		"15550100001", "+15550100001", "@s.whatsapp.net", "4477@s.whatsapp.net", "1234567890123456@s.whatsapp.net", "",
	} {
		if got, good := PhoneE164(bad); good {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

func TestResolve(t *testing.T) {
	a, b := "15550100001@s.whatsapp.net", "15550100002@s.whatsapp.net"
	lid := "100000000000001@lid"
	cases := []struct {
		sender, alt, pn string
		phone           string
		st              Status
	}{
		{lid, "", a, "+15550100001", StatusOK},
		{lid, a, "", "+15550100001", StatusOK},
		{lid, a, a, "+15550100001", StatusOK},
		{lid, a, b, "", StatusConflict},
		{lid, "", "07700900001@s.whatsapp.net", "", StatusMalformed},
		{lid, "", "", "", StatusNone},
		{lid, "200000000000002@lid", "", "", StatusNone},
	}
	for _, c := range cases {
		p, st := Resolve(c.sender, c.alt, c.pn)
		if p != c.phone || st != c.st {
			t.Errorf("%v: %q %s", c, p, st)
		}
	}
}

func TestHandleIsMaskedOrLID(t *testing.T) {
	if got := Handle("100000000000001@lid", "", "15550100001@s.whatsapp.net"); got != "****0001" {
		t.Fatal(got)
	}
	if got := Handle("100000000000001@lid", "", ""); got != "lid" {
		t.Fatal(got)
	}
	if got := Handle("15550100002@s.whatsapp.net", "", ""); got != "****0002" {
		t.Fatal(got)
	}
	if got := Handle("100000000000001@lid", "15550100001@s.whatsapp.net", "15550100002@s.whatsapp.net"); got != "lid" {
		t.Fatalf("conflict must not reveal either number: %q", got)
	}
}

func TestRedactAndLooksLikeIdentifier(t *testing.T) {
	if got := Redact("15550100001@s.whatsapp.net"); got != "" {
		t.Fatal(got)
	}
	if got := Redact("Flat chat +15550100001 ok"); got != "Flat chat  ok" {
		t.Fatal(got)
	}
	if !LooksLikeIdentifier("a@b") || !LooksLikeIdentifier("+1 555 010 0001") || LooksLikeIdentifier("Room 12") {
		t.Fatal("LooksLikeIdentifier")
	}
}
