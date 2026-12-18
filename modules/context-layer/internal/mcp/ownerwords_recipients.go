package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/waid"
)

// The approve_with_owner_words result's recipient list (BUI-28 r11, SA-RPT-127
// D4; BUI-34 / Security Reviewer 34-r0 Q2 & MF2). Display only: nothing here decides a
// class or eligibility, which stay sendpolicy's (ClassAEligibleIdentity) and
// the database's. WhatsApp recipients never carry a raw chat_jid or full phone
// number: only kind (GROUP/1:1), the opaque wa: thread token, the filtered
// display name with name_source, and the masked handle (****last4 or "lid").

// nameLookupTimeout bounds each display-name or thread-token lookup.
var nameLookupTimeout = 2 * time.Second

// Name sources for an owner-words or draft recipient (BUI-28 r12/r13,
// SA-RPT-128 S2, SA-RPT-129 F-3). nameIdentityConfirmed means the owner confirmed
// the handle (the identity), while the name text itself may still have come
// from the other side (a push name or a card); "people" (a contact card, a join
// or a push name stored on the person) and "chat_title" (the landed WhatsApp
// chat title) can also be set by the other side.
const (
	nameIdentityConfirmed = "identity_confirmed"
	namePeople            = "people"
	nameChatTitle         = "chat_title"
	nameNone              = "none"
)

// waRecipientInfo is the masked display view of a WhatsApp chat. It never holds
// a raw JID or full phone number.
type waRecipientInfo struct {
	Kind       string // "GROUP" or "1:1"
	IsGroup    bool
	ThreadID   string // "wa:<32-hex>" or "" when no token exists
	Name       string // 1:1 display name (empty for groups)
	GroupName  string // group display name (empty for 1:1)
	NameSource string // identity_confirmed, people, chat_title or none
	Handle     string // "****1234", "lid", or ""
}

func (w waRecipientInfo) recipientMap() map[string]any {
	if w.IsGroup {
		return map[string]any{
			"kind":        "GROUP",
			"is_group":    true,
			"thread_id":   w.ThreadID,
			"group_name":  w.GroupName,
			"name_source": w.NameSource,
			"handle":      "",
		}
	}
	return map[string]any{
		"kind":        "1:1",
		"is_group":    false,
		"thread_id":   w.ThreadID,
		"name":        w.Name,
		"name_source": w.NameSource,
		"handle":      w.Handle,
	}
}

func (w waRecipientInfo) ownerWordsMap(priorContactUnknown bool) map[string]any {
	m := w.recipientMap()
	m["prior_contact_unknown"] = priorContactUnknown
	return m
}

func (w waRecipientInfo) candidateMap() map[string]any {
	return map[string]any{
		"thread_id":   w.ThreadID,
		"name":        w.Name,
		"name_source": w.NameSource,
		"handle":      w.Handle,
	}
}

// waMaskedHandle returns the masked handle for a WhatsApp chat JID: "" for a
// group, "lid" for a LID chat, and "****" plus the last 4 digits for a phone
// JID. Never returns a full number or raw JID.
func waMaskedHandle(chatJID string, isGroup bool) string {
	if isGroup {
		return ""
	}
	if strings.HasSuffix(chatJID, "@lid") {
		return waid.LIDHandle
	}
	if strings.HasSuffix(chatJID, "@s.whatsapp.net") {
		user, _, _ := strings.Cut(chatJID, "@")
		allDigits := len(user) >= 4
		for _, r := range user {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return waid.Mask(user)
		}
	}
	return waid.Handle(chatJID, "", "")
}

// formatWARender formats a single human-readable text block for a WhatsApp
// draft: GROUP vs 1:1 first, then display name, masked handle, name_source and
// short wa: thread token, followed by the exact text. Never includes a raw JID
// or full phone number.
func formatWARender(info waRecipientInfo, text string, fromDocument bool) string {
	tokPart := ""
	if len(info.ThreadID) >= 11 {
		tokPart = fmt.Sprintf(" (%s...)", info.ThreadID[:11])
	} else if info.ThreadID != "" {
		tokPart = fmt.Sprintf(" (%s)", info.ThreadID)
	}
	var header string
	if info.IsGroup {
		label := "unnamed group"
		if info.GroupName != "" {
			label = fmt.Sprintf("%q", info.GroupName)
		}
		header = fmt.Sprintf("WhatsApp GROUP %s [name_source %s]%s", label, info.NameSource, tokPart)
	} else {
		parts := []string{"WhatsApp 1:1"}
		if info.Name != "" {
			parts = append(parts, info.Name)
		}
		if info.Handle != "" {
			parts = append(parts, info.Handle)
		}
		parts = append(parts, fmt.Sprintf("[name_source %s]", info.NameSource))
		header = strings.Join(parts, " ") + tokPart
	}
	if fromDocument {
		return header + "\nNote: new message to the chat of that document; not a quoted reply\nMessage: " + text
	}
	return header + "\nMessage: " + text
}

func cleanDisplayName(n string, err error) string {
	n = strings.TrimSpace(n)
	if err != nil || waid.LooksLikeIdentifier(n) {
		return ""
	}
	return n
}

func (s *Server) lookupIdentityDisplayName(ctx context.Context, kind, val string) (string, string) {
	if s.Store == nil || kind == "" || val == "" {
		return "", nameNone
	}
	lctx, cancel := context.WithTimeout(ctx, nameLookupTimeout)
	defer cancel()
	n, confirmed, err := s.Store.IdentityDisplayName(lctx, kind, val)
	if n = cleanDisplayName(n, err); n == "" {
		return "", nameNone
	}
	if confirmed {
		return n, nameIdentityConfirmed
	}
	return n, namePeople
}

func (s *Server) lookupWAChatTitle(ctx context.Context, chat string) (string, string) {
	if s.Store == nil || chat == "" {
		return "", nameNone
	}
	lctx, cancel := context.WithTimeout(ctx, nameLookupTimeout)
	defer cancel()
	if n := cleanDisplayName(s.Store.WhatsAppChatTitle(lctx, chat)); n != "" {
		return n, nameChatTitle
	}
	return "", nameNone
}

func (s *Server) lookupWAThreadToken(ctx context.Context, chat string) string {
	if s.Store == nil || chat == "" {
		return ""
	}
	lctx, cancel := context.WithTimeout(ctx, nameLookupTimeout)
	defer cancel()
	toks, err := s.Store.ThreadTokens(lctx, []string{chat})
	if err != nil {
		return ""
	}
	return toks[chat]
}

// waRecipientView builds the masked display view for one WhatsApp chat. A
// lookup error or timeout leaves the missing field empty / name_source "none"
// and never fails the draft or approval.
func (s *Server) waRecipientView(ctx context.Context, chat string, isGroup bool, handleKind string) waRecipientInfo {
	info := waRecipientInfo{
		Kind:       "1:1",
		IsGroup:    isGroup,
		ThreadID:   s.lookupWAThreadToken(ctx, chat),
		NameSource: nameNone,
		Handle:     waMaskedHandle(chat, isGroup),
	}
	if isGroup {
		info.Kind = "GROUP"
		info.GroupName, info.NameSource = s.lookupWAChatTitle(ctx, chat)
		return info
	}
	kind := handleKind
	if kind == "" {
		kind, _ = waHandleKind(chat)
	}
	info.Name, info.NameSource = s.lookupIdentityDisplayName(ctx, kind, chat)
	if info.Name == "" {
		info.Name, info.NameSource = s.lookupWAChatTitle(ctx, chat)
	}
	return info
}

// ownerWordsRecipients resolves the approved draft's recipients for primary bot to show
// the owner in the same turn (SA-RPT-127 D4, BUI-34 Q2/MF2): for email, the address
// plus display name and name_source; for WhatsApp, the masked render (kind
// GROUP/1:1, wa: thread token, name/group_name, name_source, masked handle —
// never a raw chat_jid or phone number). A lookup error or timeout gives an
// empty name and name_source "none"; it never fails the approval, which has
// already been recorded.
//
// Every recipient entry also carries prior_contact_unknown (BUI-28 r15): true
// when the draft's stored warnings include prior_contact_unknown.
func (s *Server) ownerWordsRecipients(ctx context.Context, channel string, target json.RawMessage, priorContactUnknown bool) []map[string]any {
	out := []map[string]any{}
	if len(target) == 0 || s.Store == nil {
		return out
	}
	switch channel {
	case "email":
		var t mailcompose.Target
		if json.Unmarshal(target, &t) != nil {
			return out
		}
		for _, f := range []struct {
			field string
			addrs []string
		}{{"to", t.To}, {"cc", t.Cc}} {
			for _, a := range f.addrs {
				name, src := s.lookupIdentityDisplayName(ctx, "email", strings.ToLower(a))
				out = append(out, map[string]any{"field": f.field, "address": a, "name": name, "name_source": src, "prior_contact_unknown": priorContactUnknown})
			}
		}
	case "whatsapp":
		var t struct {
			ChatJID    string `json:"chat_jid"`
			IsGroup    bool   `json:"is_group"`
			HandleKind string `json:"handle_kind"`
		}
		if json.Unmarshal(target, &t) != nil || t.ChatJID == "" {
			return out
		}
		info := s.waRecipientView(ctx, t.ChatJID, t.IsGroup, t.HandleKind)
		out = append(out, info.ownerWordsMap(priorContactUnknown))
	}
	return out
}
