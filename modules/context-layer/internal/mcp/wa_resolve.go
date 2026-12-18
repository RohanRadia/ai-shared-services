package mcp

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"

	"github.com/google/uuid"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server-side WhatsApp recipient resolution and masked rendering for
// draft_whatsapp_message and get_draft (BUI-34, Security Reviewer 34-r0 MF2/MF3/Q6).
// Kept out of draft.go to preserve the MS-02 rule that draft.go never touches
// people data (internal/fit/ms02_test.go).

var waThreadTokenRe = regexp.MustCompile(`^wa:[0-9a-f]{32}$`)

type waResolved struct {
	chat     string
	selector string // thread_id, document_id, person_id, chat_jid, phone
}

// resolveWARecipient enforces exactly one selector overall: either recipient
// (with exactly one non-empty field) OR top-level reply_to_document_id, never
// both and never neither. On recipient_ambiguous it returns masked candidates
// (thread_id token, name, name_source, masked handle) and never a raw JID.
func (s *Server) resolveWARecipient(ctx context.Context, r *waRecipientIn, replyDocID string) (waResolved, string, []map[string]any) {
	hasReply := replyDocID != ""
	if hasReply {
		if r != nil {
			return waResolved{}, "invalid_argument", nil
		}
		docID, err := uuid.Parse(replyDocID)
		if err != nil {
			return waResolved{}, "invalid_argument", nil
		}
		if s.Store == nil {
			return waResolved{}, "unavailable", nil
		}
		chat, found, err := s.Store.ResolveWADocument(ctx, docID)
		if err != nil {
			slog.Error("draft_whatsapp_message document resolve failed", "err", errCode(err))
			return waResolved{}, "unavailable", nil
		}
		if !found {
			return waResolved{}, "recipient_not_found", nil
		}
		return waResolved{chat: chat, selector: "document_id"}, "", nil
	}

	if r == nil {
		return waResolved{}, "invalid_argument", nil
	}
	set := 0
	for _, field := range []string{r.ThreadID, r.ChatJID, r.PhoneE164, r.Person, r.GroupName} {
		if field != "" {
			set++
		}
	}
	if set != 1 {
		return waResolved{}, "invalid_argument", nil
	}

	switch {
	case r.GroupName != "":
		return waResolved{}, "recipient_form_unsupported", nil
	case r.PhoneE164 != "":
		if !phoneE164Re.MatchString(r.PhoneE164) {
			return waResolved{}, "invalid_phone_e164", nil
		}
		return waResolved{chat: r.PhoneE164[1:] + "@s.whatsapp.net", selector: "phone"}, "", nil
	case r.ChatJID != "":
		return waResolved{chat: r.ChatJID, selector: "chat_jid"}, "", nil
	case r.ThreadID != "":
		if !waThreadTokenRe.MatchString(r.ThreadID) {
			return waResolved{}, "invalid_argument", nil
		}
		if s.Store == nil {
			return waResolved{}, "unavailable", nil
		}
		chat, found, err := s.Store.ResolveWAThread(ctx, strings.TrimPrefix(r.ThreadID, "wa:"))
		if err != nil {
			slog.Error("draft_whatsapp_message thread resolve failed", "err", errCode(err))
			return waResolved{}, "unavailable", nil
		}
		if !found {
			return waResolved{}, "recipient_not_found", nil
		}
		return waResolved{chat: chat, selector: "thread_id"}, "", nil
	case r.Person != "":
		pid, err := uuid.Parse(r.Person)
		if err != nil {
			return waResolved{}, "invalid_argument", nil
		}
		if s.Store == nil {
			return waResolved{}, "unavailable", nil
		}
		chats, err := s.Store.ResolveWAPerson(ctx, pid)
		if err != nil {
			slog.Error("draft_whatsapp_message person resolve failed", "err", errCode(err))
			return waResolved{}, "unavailable", nil
		}
		switch len(chats) {
		case 0:
			return waResolved{}, "recipient_not_found", nil
		case 1:
			return waResolved{chat: chats[0], selector: "person_id"}, "", nil
		default:
			cands := make([]map[string]any, 0, len(chats))
			for _, chat := range chats {
				info := s.waRecipientView(ctx, chat, false, "")
				cands = append(cands, info.candidateMap())
			}
			return waResolved{}, "recipient_ambiguous", cands
		}
	}
	return waResolved{}, "invalid_argument", nil
}

// waDraftRenderFields builds the masked recipient map, exact message text (or
// reaction emoji) and human-readable render block for a stored WhatsApp draft
// target and payload. Never exposes a raw JID or full phone number.
func (s *Server) waDraftRenderFields(ctx context.Context, target, payload json.RawMessage, kind string, fromDocument bool) (map[string]any, string, string) {
	var t struct {
		ChatJID    string `json:"chat_jid"`
		IsGroup    bool   `json:"is_group"`
		HandleKind string `json:"handle_kind"`
	}
	if json.Unmarshal(target, &t) != nil || t.ChatJID == "" {
		return nil, "", ""
	}
	var p struct {
		Text  string `json:"text"`
		Emoji string `json:"emoji"`
	}
	_ = json.Unmarshal(payload, &p)
	info := s.waRecipientView(ctx, t.ChatJID, t.IsGroup, t.HandleKind)
	body := p.Text
	if kind == "reaction" {
		body = p.Emoji
	}
	return info.recipientMap(), body, formatWARender(info, body, fromDocument)
}

func toolErrCandidates(tool, code string, candidates []map[string]any) (*mcpsdk.CallToolResult, any, error) {
	msg, ok := draftErrText[code]
	if !ok {
		code, msg = "unavailable", draftErrText["unavailable"]
	}
	if alias, ok := draftErrAlias[code]; ok {
		code = alias
	}
	b, _ := json.Marshal(map[string]any{
		"error":      code,
		"message":    tool + ": " + msg,
		"candidates": candidates,
	})
	return &mcpsdk.CallToolResult{IsError: true, Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(b)}}}, nil, nil
}
