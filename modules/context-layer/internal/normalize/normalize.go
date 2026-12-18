// Package normalize turns landed payloads into documents.
package normalize

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/waid"
)

// Owner is the set of email addresses that belong to the account owner.
type Owner struct {
	Emails map[string]bool
}

// IsOwner reports whether email belongs to the owner.
func (o Owner) IsOwner(email string) bool {
	return o.Emails[strings.ToLower(strings.TrimSpace(email))]
}

// Email normalises an IMAP payload.
type Email struct{ Owner Owner }

func (Email) source() string { return "email" }

// Normalize implements ingest.Normalizer.
func (n Email) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	var msg payload.Email
	if err := json.Unmarshal(raw, &msg); err != nil {
		return store.Document{}, nil, err
	}
	thread := threadID(msg)
	meta, err := json.Marshal(map[string]any{
		"message_id":  msg.MessageID,
		"in_reply_to": msg.InReplyTo,
		"references":  msg.References,
		"mailbox":     msg.Mailbox,
		"from":        msg.From,
		"to":          msg.To,
		"cc":          msg.Cc,
		// Send policy input (MS-02): headers_captured false means Reply-To was
		// not read, which the policy treats as unknown, never as absent.
		"reply_to":         msg.ReplyTo,
		"headers_captured": msg.HeadersCaptured,
	})
	if err != nil {
		return store.Document{}, nil, err
	}
	doc := store.Document{
		Kind:       "email",
		ThreadID:   thread,
		Title:      msg.Subject,
		Body:       msg.Body,
		OccurredAt: msg.Date,
		Metadata:   meta,
	}
	var ids []store.Identity
	add := func(addr payload.Address, primary bool) {
		email := strings.ToLower(strings.TrimSpace(addr.Email))
		if email == "" {
			return
		}
		ids = append(ids, store.Identity{
			Kind:       "email",
			Value:      email,
			Display:    firstNonEmpty(addr.Name, email),
			Confidence: 1,
			Confirmed:  n.Owner.IsOwner(email),
			Source:     "email",
			Primary:    primary,
		})
	}
	// The document is about the other person. Prefer a non-owner sender,
	// then a non-owner recipient.
	primarySet := false
	for _, addr := range msg.From {
		if !n.Owner.IsOwner(addr.Email) {
			add(addr, true)
			primarySet = true
			break
		}
	}
	if !primarySet {
		for _, addr := range append(append([]payload.Address{}, msg.To...), msg.Cc...) {
			if !n.Owner.IsOwner(addr.Email) {
				add(addr, true)
				primarySet = true
				break
			}
		}
	}
	for _, addr := range msg.From {
		add(addr, false)
	}
	for _, addr := range msg.To {
		add(addr, false)
	}
	for _, addr := range msg.Cc {
		add(addr, false)
	}
	return doc, dedupeIdentities(ids), nil
}

func threadID(msg payload.Email) string {
	if len(msg.References) > 0 && msg.References[0] != "" {
		return strings.Trim(msg.References[0], "<>")
	}
	if msg.InReplyTo != "" {
		return strings.Trim(msg.InReplyTo, "<>")
	}
	if msg.MessageID != "" {
		return strings.Trim(msg.MessageID, "<>")
	}
	return msg.SourceID()
}

// WhatsApp normalises a landed chat message.
//
// For a message not from the owner it also describes how the sender may be
// joined to an existing contact (doc.Join). The decision is made by the store
// inside Finish, never here, and fails closed: see store.joinSender.
type WhatsApp struct{}

// Normalize implements ingest.Normalizer.
func (WhatsApp) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	var msg payload.WhatsApp
	if err := json.Unmarshal(raw, &msg); err != nil {
		return store.Document{}, nil, err
	}
	// An echoed own reaction (no text) and an approval preview echo are linked
	// to their outbox row at landing and get no searchable document.
	if msg.Suppressed || msg.ReactionTargetID != "" {
		return store.Document{}, nil, store.ErrNoDocument
	}
	meta, err := json.Marshal(map[string]any{
		"chat_jid":            msg.ChatJID,
		"sender_jid":          msg.SenderJID,
		"sender_alt":          msg.SenderAlt,
		"sender_pn":           msg.SenderPN,
		"sender_contact_name": msg.SenderContactName,
		"push_name":           msg.PushName,
		"from_me":             msg.FromMe,
		"is_group":            msg.IsGroup,
	})
	if err != nil {
		return store.Document{}, nil, err
	}
	title := msg.ChatName
	if title == "" {
		title = msg.PushName
	}
	if title == "" {
		title = msg.ChatJID
	}
	doc := store.Document{
		Kind:       "message",
		ThreadID:   msg.ChatJID,
		Title:      title,
		Body:       msg.Text,
		OccurredAt: msg.Timestamp,
		Metadata:   meta,
	}
	// Name order for a person created from WhatsApp (CardDAV FN wins later,
	// on the merged person): address-book name, then push name. The push
	// name is a display hint only: it is never a merge key and never confirms.
	display := firstNonEmpty(msg.SenderContactName, msg.PushName)
	var ids []store.Identity
	if msg.SenderJID != "" && !msg.FromMe {
		ids = append(ids, store.Identity{
			Kind:       waid.IdentityKind(msg.SenderJID),
			Value:      msg.SenderJID,
			Display:    firstNonEmpty(display, msg.SenderJID),
			Confidence: 0.6,
			Confirmed:  false,
			Source:     "whatsapp",
			Primary:    true,
		})
	}
	if msg.SenderAlt != "" && !msg.FromMe {
		ids = append(ids, store.Identity{
			Kind:       waid.IdentityKind(msg.SenderAlt),
			Value:      msg.SenderAlt,
			Display:    firstNonEmpty(display, msg.SenderAlt),
			Confidence: 0.4,
			Confirmed:  false,
			Source:     "whatsapp",
		})
	}
	if msg.SenderJID != "" && !msg.FromMe {
		phone, status := waid.Resolve(msg.SenderJID, msg.SenderAlt, msg.SenderPN)
		join := &store.SenderJoin{
			SenderKind:  waid.IdentityKind(msg.SenderJID),
			SenderValue: msg.SenderJID,
			Phone:       phone,
		}
		if msg.SenderAlt != "" {
			join.AltKind, join.AltValue = waid.IdentityKind(msg.SenderAlt), msg.SenderAlt
		}
		if status == waid.StatusConflict || status == waid.StatusMalformed {
			join.Refusal = string(status)
		}
		doc.Join = join
	}
	return doc, ids, nil
}

// Plaud normalises a transcript. Speaker names are stored as unconfirmed
// identities; the design report treats Plaud labels as hints, not facts.
type Plaud struct{}

// Normalize implements ingest.Normalizer.
func (Plaud) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	var msg payload.Plaud
	if err := json.Unmarshal(raw, &msg); err != nil {
		return store.Document{}, nil, err
	}
	meta, _ := json.Marshal(map[string]any{"speakers": msg.Speakers, "file_id": msg.FileID})
	doc := store.Document{
		Kind:       "transcript",
		ThreadID:   msg.FileID,
		Title:      msg.Title,
		Body:       msg.Transcript,
		OccurredAt: msg.RecordedAt,
		Metadata:   meta,
	}
	var ids []store.Identity
	for i, name := range msg.Speakers {
		name = strings.TrimSpace(name)
		if name == "" || strings.EqualFold(name, "speaker") {
			continue
		}
		ids = append(ids, store.Identity{
			Kind:       "plaud_speaker",
			Value:      strings.ToLower(name),
			Display:    name,
			Confidence: 0.3,
			Source:     "plaud",
			Primary:    i == 0,
		})
	}
	return doc, ids, nil
}

// Calendar normalises an event.
type Calendar struct{ Owner Owner }

// Normalize implements ingest.Normalizer.
func (n Calendar) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	var ev payload.Calendar
	if err := json.Unmarshal(raw, &ev); err != nil {
		return store.Document{}, nil, err
	}
	body := ev.Description
	if ev.Location != "" {
		if body != "" {
			body += "\n"
		}
		body += ev.Location
	}
	meta, _ := json.Marshal(map[string]any{"uid": ev.UID, "end": ev.End, "attendees": ev.Attendees, "location": ev.Location, "account": ev.Account, "calendar": ev.Calendar, "recurrence": ev.Recurrence, "instances": len(ev.Instances)})
	doc := store.Document{
		Kind:       "event",
		ThreadID:   ev.UID,
		Title:      ev.Summary,
		Body:       body,
		OccurredAt: ev.Start,
		Metadata:   meta,
	}
	var ids []store.Identity
	primary := true
	for _, email := range ev.Attendees {
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "" {
			continue
		}
		ids = append(ids, store.Identity{
			Kind: "email", Value: email, Display: email, Confidence: 1,
			Confirmed: n.Owner.IsOwner(email), Source: "calendar",
			Primary: primary && !n.Owner.IsOwner(email),
		})
		if !n.Owner.IsOwner(email) {
			primary = false
		}
	}
	return doc, dedupeIdentities(ids), nil
}

// Contact normalises an address-book card into a document and confirmed-looking
// handles. Cards come from the owner's own address book, so the link is
// unconfirmed until a later review still, but confidence is high.
type Contact struct{}

// Normalize implements ingest.Normalizer.
func (Contact) Normalize(raw json.RawMessage) (store.Document, []store.Identity, error) {
	var c payload.Contact
	if err := json.Unmarshal(raw, &c); err != nil {
		return store.Document{}, nil, err
	}
	var lines []string
	lines = append(lines, c.Emails...)
	lines = append(lines, c.Phones...)
	emails := c.Emails
	if emails == nil {
		emails = []string{}
	}
	phones := c.Phones
	if phones == nil {
		phones = []string{}
	}
	meta, _ := json.Marshal(map[string]any{"uid": c.UID, "emails": emails, "phones": phones, "account": c.Account, "address_book": c.AddressBook})
	doc := store.Document{
		Kind:       "contact",
		ThreadID:   c.UID,
		Title:      c.Name,
		Body:       strings.Join(lines, "\n"),
		OccurredAt: time.Now().UTC(),
		Metadata:   meta,
	}
	var ids []store.Identity
	for i, email := range c.Emails {
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "" {
			continue
		}
		ids = append(ids, store.Identity{
			Kind: "email", Value: email, Display: c.Name, Confidence: 0.9,
			Source: "contacts", Primary: i == 0,
		})
	}
	for _, phone := range c.Phones {
		phone = normalisePhone(phone)
		if phone == "" {
			continue
		}
		ids = append(ids, store.Identity{
			Kind: "phone", Value: phone, Display: c.Name, Confidence: 0.9,
			Source: "contacts",
		})
	}
	return doc, ids, nil
}

func dedupeIdentities(in []store.Identity) []store.Identity {
	seen := map[string]int{}
	var out []store.Identity
	for _, id := range in {
		key := id.Kind + "\x00" + strings.ToLower(id.Value)
		if i, ok := seen[key]; ok {
			if id.Primary {
				out[i].Primary = true
			}
			if id.Confirmed {
				out[i].Confirmed = true
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, id)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func normalisePhone(s string) string { return waid.NormalisePhone(s) }
