package store

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// ShortHash is the 12-hex id used wherever an item has to be named in a log
// line, an error or a quarantine record: the first 12 hex digits of
// SHA-256(key). For mail the key is the Message-ID without angle brackets
// (SA-445, SA-446).
func ShortHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:12]
}

// LogID is the only form of a source id that may appear in a log line or in
// an error that reaches one (SA-446). The raw id carries a Message-ID (an
// address-shaped string) for mail and a chat JID (a phone number) for
// WhatsApp.
//
//   - email "mid:<Message-ID>": ShortHash(Message-ID), the same id the
//     quarantine record uses.
//   - whatsapp "<chat JID>/<message id>": ShortHash(message id). The JID is
//     left out: phone JIDs are enumerable, so no hash over one is logged.
//   - anything else: ShortHash(source id).
func LogID(source, sourceID string) string {
	switch {
	case source == "email" && strings.HasPrefix(sourceID, "mid:"):
		return ShortHash(strings.TrimPrefix(sourceID, "mid:"))
	case source == "whatsapp":
		if i := strings.LastIndex(sourceID, "/"); i >= 0 {
			return ShortHash(sourceID[i+1:])
		}
	}
	return ShortHash(sourceID)
}
