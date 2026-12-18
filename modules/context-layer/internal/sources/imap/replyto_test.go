package imap

import (
	"strings"
	"testing"
)

const baseMsg = "Message-ID: <m1@mail.example.invalid>\r\nFrom: Alice <alice@example.invalid>\r\nTo: owner@example.invalid\r\nSubject: hi\r\nDate: Sat, 28 Nov 2026 10:00:00 +0000\r\n"

// MS-02: the Reply-To header is captured for the send policy. Present, absent
// and unparsable are three different facts; only the first two are "captured".
func TestParseMessageCapturesReplyTo(t *testing.T) {
	m, err := parseMessage(strings.NewReader(baseMsg + "Reply-To: Other <other@example.invalid>\r\n\r\nbody\r\n"))
	if err != nil || !m.HeadersCaptured || len(m.ReplyTo) != 1 || m.ReplyTo[0].Email != "other@example.invalid" {
		t.Fatalf("present: %+v %v", m, err)
	}
	m, err = parseMessage(strings.NewReader(baseMsg + "\r\nbody\r\n"))
	if err != nil || !m.HeadersCaptured || len(m.ReplyTo) != 0 {
		t.Fatalf("absent: %+v %v", m, err)
	}
	m, err = parseMessage(strings.NewReader(baseMsg + "Reply-To: <<<not an address\r\n\r\nbody\r\n"))
	if err != nil || m.HeadersCaptured {
		t.Fatalf("unparsable Reply-To must count as unknown, not absent: %+v %v", m, err)
	}
}

// Invariant 2: the enrichment is outside the content hash, so a message that
// already landed is not reset when the puller starts capturing Reply-To.
func TestReplyToIsOutsideTheContentHash(t *testing.T) {
	plain, _ := parseMessage(strings.NewReader(baseMsg + "\r\nbody\r\n"))
	withRT, _ := parseMessage(strings.NewReader(baseMsg + "Reply-To: other@example.invalid\r\n\r\nbody\r\n"))
	plain.HeadersCaptured = false // as landed before this change
	h1, err1 := plain.ContentHash()
	h2, err2 := withRT.ContentHash()
	if err1 != nil || err2 != nil || h1 != h2 {
		t.Fatalf("content hash changed with the Reply-To enrichment: %s vs %s (%v %v)", h1, h2, err1, err2)
	}
}
