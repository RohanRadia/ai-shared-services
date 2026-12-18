// Package testwindow is the dispatchers' own check of the Round 84 / t422u test-window recipient
// allowlist (migration 046). outbox_claim already refuses a row outside the allowlist in SQL; this
// is the second, independent check each dispatcher makes on the claimed row before any provider
// call, so a regression in either layer alone cannot send.
//
// It fails closed: a lookup error, an unreadable target, an empty recipient list, a group, the
// owner's own chat, a reaction, a Bcc, or any recipient that is not exactly an allowlist row is a
// refusal. Matching is byte-for-byte: no trimming, no case folding, no display name, no list. The
// package imports only the standard library and never logs or returns a recipient.
package testwindow

import (
	"context"
	"encoding/json"
	"strings"
)

// CodeNotAllowlisted is the allow-listed result code a dispatcher fails the row with.
const CodeNotAllowlisted = "not_allowlisted"

// Checker is the database surface (*store.Store on the context_dispatcher role).
type Checker interface {
	TestWindowEnforced(ctx context.Context) (bool, error)
	TestAllowlistHas(ctx context.Context, kind, value string) (bool, error)
}

// enforced is true on any error: fail closed.
func enforced(ctx context.Context, c Checker) bool {
	if c == nil {
		return true
	}
	on, err := c.TestWindowEnforced(ctx)
	return err != nil || on
}

func has(ctx context.Context, c Checker, kind, value string) bool {
	if c == nil || value == "" {
		return false
	}
	ok, err := c.TestAllowlistHas(ctx, kind, value)
	return err == nil && ok
}

// WhatsAppKind is the allowlist kind of a 1:1 chat JID, from its server part, or "".
func WhatsAppKind(chatJID string) string {
	switch {
	case strings.HasSuffix(chatJID, "@lid"):
		return "whatsapp_lid"
	case strings.HasSuffix(chatJID, "@s.whatsapp.net"):
		return "whatsapp_jid"
	}
	return ""
}

// WhatsApp reports whether a claimed WhatsApp row may be sent. While the window is enforced only a
// 1:1 message or reply whose exact chat JID/LID is an allowlist row of the matching kind passes.
func WhatsApp(ctx context.Context, c Checker, kind string, isGroup, isSelf bool, chatJID string) bool {
	if !enforced(ctx, c) {
		return true
	}
	if isGroup || isSelf || (kind != "message" && kind != "reply") {
		return false
	}
	hk := WhatsAppKind(chatJID)
	return hk != "" && has(ctx, c, hk, chatJID)
}

// SelfChat reports whether a send to the owner's own chat (an approval preview or an
// acknowledgement) may go. The owner's own chat is never on the allowlist, so while the window is
// enforced (or its state cannot be read) the answer is no.
func SelfChat(ctx context.Context, c Checker) bool {
	return !enforced(ctx, c)
}

// Email reports whether a claimed email row may be sent. While the window is enforced the stored
// target must have a non-empty To, an optional Cc, no Bcc, and every address must be exactly an
// allowlist row.
func Email(ctx context.Context, c Checker, target json.RawMessage) bool {
	if !enforced(ctx, c) {
		return true
	}
	var t map[string]json.RawMessage
	if json.Unmarshal(target, &t) != nil || t == nil {
		return false
	}
	if _, ok := t["bcc"]; ok {
		return false
	}
	var to, cc []string
	if json.Unmarshal(t["to"], &to) != nil || len(to) == 0 {
		return false
	}
	if raw, ok := t["cc"]; ok && json.Unmarshal(raw, &cc) != nil {
		return false
	}
	for _, a := range append(to, cc...) {
		if !has(ctx, c, "email", a) {
			return false
		}
	}
	return true
}
