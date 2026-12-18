package normalize

import (
	"encoding/json"
	"testing"

	"github.com/example-org/ai-context-layer/internal/payload"
)

func mailTo(field string, addr string) payload.Email {
	a := []payload.Address{{Email: addr}}
	m := payload.Email{MessageID: "<x@example.invalid>", From: []payload.Address{{Email: "alice@example.invalid"}}}
	switch field {
	case "from":
		m.From = a
	case "to":
		m.To = a
	case "cc":
		m.Cc = a
	case "bcc":
		m.Bcc = a
	case "reply_to":
		m.ReplyTo = a
	}
	return m
}

// The Bcc address is kept in the payload for erasure only and is not copied into the document metadata.
func TestMS11BccNotInMetadata(t *testing.T) {
	n := Email{}
	m := mailTo("bcc", "secret@example.invalid")
	raw, _ := json.Marshal(m)
	doc, _, _ := n.Normalize(raw)
	if string(doc.Metadata) != "" && contains(string(doc.Metadata), "secret@example.invalid") {
		t.Error("bcc leaked into metadata")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
