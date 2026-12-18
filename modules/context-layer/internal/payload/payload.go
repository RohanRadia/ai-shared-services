// Package payload is the JSON written into raw_items by each connector.
// Processing reads these types back. Connectors and the processor share them
// so a WhatsApp event and a replayed row take the same path.
package payload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// Address is an email mailbox.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// Email is one IMAP message. Mailbox and UID are stored for debugging.
// ContentHash ignores them so the same message seen in two folders is one row.
type Email struct {
	MessageID   string    `json:"message_id"`
	Subject     string    `json:"subject"`
	From        []Address `json:"from,omitempty"`
	To          []Address `json:"to,omitempty"`
	Cc          []Address `json:"cc,omitempty"`
	Date        time.Time `json:"date"`
	InReplyTo   string    `json:"in_reply_to,omitempty"`
	References  []string  `json:"references,omitempty"`
	Body        string    `json:"body"`
	Mailbox     string    `json:"mailbox,omitempty"`
	UIDValidity uint32    `json:"uid_validity,omitempty"`
	UID         uint32    `json:"uid,omitempty"`

	// ReplyTo and HeadersCaptured are enrichment for the send policy (MS-02): a
	// reply whose Reply-To differs from From is never class A. They are left out
	// of ContentHash (like the WhatsApp sender enrichment), so landing a message
	// that already exists is still a no-op (invariant 2). HeadersCaptured is true
	// when the puller read the Reply-To header (present or absent); a message
	// landed before this field existed has it false, and "unknown" is never
	// treated as "absent".
	ReplyTo         []Address `json:"reply_to,omitempty"`
	HeadersCaptured bool      `json:"headers_captured,omitempty"`

	// Bcc is the Bcc header where the mailbox copy has one (a Sent copy). It is
	// kept only so context purge --email matches a Bcc address (with Reply-To);
	// it is enrichment, left out of ContentHash, and never copied into document
	// metadata.
	Bcc []Address `json:"bcc,omitempty"`

	// OutboxRef is the private X-Context-Outbox header (a draft id) the mail
	// dispatcher writes into every message it sends (MS-03). It is the fallback
	// join key if a server rewrites the Message-ID (FF-DD-ML-7). Like ReplyTo it
	// is enrichment and is left out of ContentHash.
	OutboxRef string `json:"outbox_ref,omitempty"`
}

// ContentHash is stable across UIDVALIDITY changes and folder copies.
func (e Email) ContentHash() (string, error) {
	canonical := struct {
		MessageID  string    `json:"message_id"`
		Subject    string    `json:"subject"`
		From       []Address `json:"from,omitempty"`
		To         []Address `json:"to,omitempty"`
		Cc         []Address `json:"cc,omitempty"`
		Date       time.Time `json:"date"`
		InReplyTo  string    `json:"in_reply_to,omitempty"`
		References []string  `json:"references,omitempty"`
		Body       string    `json:"body"`
	}{
		MessageID: e.MessageID, Subject: e.Subject, From: e.From, To: e.To, Cc: e.Cc,
		Date: e.Date.UTC(), InReplyTo: e.InReplyTo, References: e.References, Body: e.Body,
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// SourceID prefers the Message-ID so a UIDVALIDITY reset does not duplicate.
func (e Email) SourceID() string {
	if id := strings.Trim(e.MessageID, "<> \t"); id != "" {
		return "mid:" + id
	}
	return e.Mailbox + ":" + itoa(e.UIDValidity) + ":" + itoa(e.UID)
}

// WhatsApp is one landed message or history-sync message.
type WhatsApp struct {
	ChatJID    string    `json:"chat_jid"`
	ChatName   string    `json:"chat_name,omitempty"`
	SenderJID  string    `json:"sender_jid"`
	SenderAlt  string    `json:"sender_alt,omitempty"`
	PushName   string    `json:"push_name,omitempty"`
	MessageID  string    `json:"message_id"`
	Timestamp  time.Time `json:"timestamp"`
	Text       string    `json:"text"`
	FromMe     bool      `json:"from_me"`
	IsGroup    bool      `json:"is_group"`
	Historical bool      `json:"historical,omitempty"`

	// SenderPN is the phone JID whatsmeow's local store maps a LID sender to
	// (GetPNForLID), captured at land time because the processor has no
	// WhatsApp client. SenderContactName is the sender's name in the phone's
	// address book (never the push name). Both are enrichment: they are left
	// out of the content hash (see bridge.land) so adding them to a message
	// that already landed does not reset a finished row (invariant 2). Both
	// are personal data and are never logged.
	SenderPN          string `json:"sender_pn,omitempty"`
	SenderContactName string `json:"sender_contact_name,omitempty"`

	// MS-04 payload extension, all omitempty so a row that has none of them is
	// byte-identical to before (invariant 2). They are set only on a message the
	// dispatcher sent (its own copy, or the echo that joined an outbox row), so
	// the receive path for everyone else's messages is unchanged. None is in the
	// outbox content hash (OutboxHash).
	//
	// ReactionTargetID and ReactionEmoji identify an own reaction: such a row has
	// no text and gets no document. QuotedID and QuotedSenderJID are the message
	// a reply quotes. Suppressed marks an approval preview echo (no document, and
	// the text is not stored). MediaKind and MediaMime are a placeholder for a
	// later media task; nothing sets them yet.
	ReactionTargetID string `json:"reaction_target_id,omitempty"`
	ReactionEmoji    string `json:"reaction_emoji,omitempty"`
	QuotedID         string `json:"quoted_id,omitempty"`
	QuotedSenderJID  string `json:"quoted_sender_jid,omitempty"`
	Suppressed       bool   `json:"suppressed,omitempty"`
	MediaKind        string `json:"media_kind,omitempty"`
	MediaMime        string `json:"media_mime,omitempty"`
}

// OutboxHash is the explicit content hash of a message that belongs to an outbox
// row (v2 section 10.2): SHA-256 over chat JID, message id, from_me and text
// only. The dispatcher's own landing and the echo of the same message both use
// it, so whichever lands second is a true no-op, although timestamps and push
// names differ between them. chat is the canonical chat the outbox row was sent
// to, not whatever form the echo carried.
func (w WhatsApp) OutboxHash(chat string) string {
	b, _ := json.Marshal(struct {
		Chat   string `json:"chat_jid"`
		ID     string `json:"message_id"`
		FromMe bool   `json:"from_me"`
		Text   string `json:"text"`
	}{chat, w.MessageID, w.FromMe, w.Text})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// SourceID is stable for redelivery of the same WhatsApp message.
func (w WhatsApp) SourceID() string {
	return w.ChatJID + "/" + w.MessageID
}

// Plaud is one recording transcript. The v0 fetcher is a stub; the processor
// already knows this shape so a later client does not change the store.
type Plaud struct {
	FileID     string    `json:"file_id"`
	Title      string    `json:"title"`
	RecordedAt time.Time `json:"recorded_at"`
	Transcript string    `json:"transcript"`
	Speakers   []string  `json:"speakers,omitempty"`
}

// Calendar is one event.
type Calendar struct {
	UID         string    `json:"uid"`
	Summary     string    `json:"summary"`
	Description string    `json:"description,omitempty"`
	Location    string    `json:"location,omitempty"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end,omitempty"`
	Attendees   []string  `json:"attendees,omitempty"`
	// Account and Calendar are the origin (Option C brief 05). Attendees are
	// stored as received, without enrichment.
	Account    string `json:"account,omitempty"`
	Calendar   string `json:"calendar,omitempty"`
	Recurrence string `json:"recurrence,omitempty"`
	// Instances are the capped expansion of Recurrence (400 days, 1000 hits).
	Instances []time.Time `json:"instances,omitempty"`
}

// Contact is one address-book card.
type Contact struct {
	UID    string   `json:"uid"`
	Name   string   `json:"name"`
	Emails []string `json:"emails,omitempty"`
	Phones []string `json:"phones,omitempty"`
	// Account and AddressBook are the origin. PHOTO and other binary
	// properties are never stored.
	Account     string `json:"account,omitempty"`
	AddressBook string `json:"address_book,omitempty"`
}

func itoa(n uint32) string {
	return strconvFormat(n)
}

func strconvFormat(n uint32) string {
	if n == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
