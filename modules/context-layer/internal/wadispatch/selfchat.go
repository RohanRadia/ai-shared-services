package wadispatch

// MS-05: owner approval over the WhatsApp self-chat. Two jobs, both inert by
// default and both free of customer-facing sends:
//
//   - PreviewOnce renders each draft that needs approval (internal/selfchat) and
//     sends the preview to the account's own chat, with a write-ahead message id
//     recorded in the outbox as an approval_preview row first;
//   - HandleSelfChat receives a landed reply that quotes such a preview, parses an
//     exact "YES xxxx" or "NO xxxx", and calls the SQL approve or reject function
//     with the whole C-10 evidence set. The database decides. A short
//     acknowledgement goes back to the self chat.
//
// Neither runs unless the whatsapp control row is enabled (default disabled) and
// a client is attached. There are no quiet hours (Round 104): previews, replies
// and the approved send itself go out at any hour.
// The only SendMessage call in this file is sendSelf, to the account's own JID.
// Logs carry codes and counts only: never a JID, message id, hash or text.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/selfchat"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testwindow"
)

// SelfChatDB is the dispatcher's self-chat database surface (*store.Store on the
// context_dispatcher role). The Dispatcher's Self field is nil until the wiring
// sets it, which leaves previews and replies inert.
type SelfChatDB interface {
	ControlEnabled(ctx context.Context, channel string) (bool, error)
	RecordSelf(ctx context.Context, userPart string) (bool, error)
	PreviewPending(ctx context.Context, limit int) ([]store.PreviewDraft, error)
	PreviewCreate(ctx context.Context, draftID, providerID, shownHash, chatJID string) (store.PreviewResult, error)
	AckCreate(ctx context.Context, draftID, providerID, chatJID string) (store.PreviewRow, bool, error)
	PreviewCancel(ctx context.Context, id string) (bool, error)
	PreviewLookup(ctx context.Context, providerID string) (store.PreviewRef, bool, error)
	// ClassAStillEligibleDraft is the YES-time re-check of a class A draft (S1).
	ClassAStillEligibleDraft(ctx context.Context, channel, kind string, target json.RawMessage) bool
	ApproveSelfChat(ctx context.Context, draftID, contentSHA256 string, ev store.SelfChatEvidence) (store.ApprovalResult, error)
	RejectSelfChat(ctx context.Context, draftID, contentSHA256 string, ev store.SelfChatEvidence) (store.ApprovalResult, error)
}

// SetSelfLID records the LID of the linked account (whatsmeow Store.LID), so a
// self-chat that arrives under the LID form is still the owner's own chat.
func (d *Dispatcher) SetSelfLID(lid types.JID) {
	d.cmu.Lock()
	d.selfLID = lid.User
	d.cmu.Unlock()
	d.selfDone.Store(false)
}

func (d *Dispatcher) selfUsers() []string {
	d.cmu.RLock()
	defer d.cmu.RUnlock()
	var out []string
	if d.self.User != "" {
		out = append(out, d.self.User)
	}
	if d.selfLID != "" {
		out = append(out, d.selfLID)
	}
	return out
}

func (d *Dispatcher) isSelfUser(u string) bool {
	if u == "" {
		return false
	}
	for _, s := range d.selfUsers() {
		if s == u {
			return true
		}
	}
	return false
}

// SelfIdentity implements selfchat.Handler.
func (d *Dispatcher) SelfIdentity() (users []string, bridgeDevice int, ok bool) {
	users = d.selfUsers()
	d.cmu.RLock()
	defer d.cmu.RUnlock()
	return users, d.bdev, len(users) > 0 && d.client != nil
}

// recordSelf writes the owner's user parts to the outbox once per attach, so a
// draft addressed to the owner's own chat is refused at creation (AC3). It needs
// no control row: it sends nothing.
func (d *Dispatcher) recordSelf(ctx context.Context) error {
	if d.Self == nil || d.selfDone.Load() {
		return nil
	}
	users := d.selfUsers()
	if len(users) == 0 {
		return nil
	}
	for _, u := range users {
		if _, err := d.Self.RecordSelf(ctx, u); err != nil {
			return fmt.Errorf("record self: %w", err)
		}
	}
	d.selfDone.Store(true)
	return nil
}

// PreviewResult is what one PreviewOnce did.
type PreviewResult struct {
	Code    string // "" when it ran
	Sent    int
	Refused int
}

// Result codes of PreviewOnce.
const CodeSelfChatOff = "self_chat_off"

var errSelfRefused = errors.New("self-chat send refused locally")

// PreviewOnce sends the approval preview of each draft that needs one (at most
// three per call). There are no quiet hours: a preview goes out at any hour.
func (d *Dispatcher) PreviewOnce(ctx context.Context) (PreviewResult, error) {
	if d.Self == nil {
		return PreviewResult{Code: CodeSelfChatOff}, nil
	}
	d.smu.Lock()
	defer d.smu.Unlock()
	on, err := d.Self.ControlEnabled(ctx, Channel)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("control: %w", err)
	}
	if !on {
		return PreviewResult{Code: CodeDisabled}, nil
	}
	if d.halted.Load() {
		return PreviewResult{Code: CodeHalted}, nil
	}
	if c := d.cur(); c == nil || !c.IsConnected() {
		return PreviewResult{Code: CodeNotConnected}, nil
	}
	if err := d.recordSelf(ctx); err != nil {
		return PreviewResult{}, err
	}
	self := d.selfJID()
	if self.IsEmpty() {
		return PreviewResult{Code: CodeNotConnected}, nil
	}
	drafts, err := d.Self.PreviewPending(ctx, 3)
	if err != nil {
		return PreviewResult{}, fmt.Errorf("pending: %w", err)
	}
	var res PreviewResult
	for _, dr := range drafts {
		if _, no := d.skipped[dr.ID]; no {
			continue
		}
		text, err := selfchat.Render(selfchat.Draft{
			ID: dr.ID, Channel: dr.Channel, Kind: dr.Kind, RiskClass: dr.RiskClass, Hash: dr.ContentSHA256,
			ExpiresAt: dr.ExpiresAt, Target: dr.Target, Payload: dr.Payload,
		})
		if err != nil {
			// Not approvable in the chat (over 4,000 characters, a control or bidi
			// character, a shape it cannot show). Remember it for this process so
			// it is not retried every poll; the draft simply expires.
			d.skip(dr.ID)
			res.Refused++
			slog.Warn("whatsapp preview refused", "reason", previewReason(err))
			continue
		}
		mid := NewMessageID()
		pv, err := d.Self.PreviewCreate(ctx, dr.ID, mid, dr.ContentSHA256, self.String())
		if err != nil {
			return res, fmt.Errorf("preview create: %w", err)
		}
		if !pv.OK {
			res.Refused++
			slog.Warn("whatsapp preview not created", "code", pv.Code)
			continue
		}
		switch err := d.sendSelf(ctx, pv.Row, text); {
		case err == nil:
			res.Sent++
		case errors.Is(err, errSelfRefused):
			// A definite local refusal: nothing left the process. Cancel the row so
			// the next pass may try again (the SQL bounds the tries per draft).
			fc, cancel := finishCtx(ctx)
			_, _ = d.Self.PreviewCancel(fc, pv.Row.ID)
			cancel()
		default:
			// Possibly delivered: never resent. The row stays; the owner can still
			// approve if the message arrived, and the draft expires if not.
			slog.Warn("whatsapp preview outcome unknown")
		}
	}
	return res, nil
}

func (d *Dispatcher) skip(id string) {
	if d.skipped == nil {
		d.skipped = map[string]struct{}{}
	}
	if len(d.skipped) > 1000 {
		d.skipped = map[string]struct{}{}
	}
	d.skipped[id] = struct{}{}
}

func previewReason(err error) string {
	switch {
	case errors.Is(err, selfchat.ErrBodyTooLong):
		return "body_too_long"
	case errors.Is(err, selfchat.ErrUnsafe):
		return "unsafe_text"
	default:
		return "not_renderable"
	}
}

// sendSelf is the only provider call in the self-chat path. It sends text to the
// account's own chat and nowhere else, with the write-ahead id of the preview or
// acknowledgement row, after re-reading the control row and the halt flag. It is
// never retried. A nil return means the provider accepted it; errSelfRefused means
// nothing was sent; any other error may have reached the server.
func (d *Dispatcher) sendSelf(ctx context.Context, pv store.PreviewRow, text string) error {
	c := d.cur()
	self := d.selfJID()
	if c == nil || self.IsEmpty() || !c.IsConnected() || d.halted.Load() || ctx.Err() != nil {
		return errSelfRefused
	}
	if on, err := d.Self.ControlEnabled(ctx, Channel); err != nil || !on {
		return errSelfRefused
	}
	// Round 84 (migration 046): the owner's own chat is never on the test-window allowlist, so
	// while the window is enforced (or unreadable) no preview or acknowledgement is sent.
	if !testwindow.SelfChat(ctx, d.DB) {
		return errSelfRefused
	}
	_, err := c.SendMessage(ctx, self, &waE2E.Message{Conversation: proto.String(text)},
		whatsmeow.SendRequestExtra{ID: types.MessageID(pv.ProviderID)})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn), errors.Is(err, whatsmeow.ErrClientIsNil):
		return errSelfRefused
	}
	return err
}

// ackText is the acknowledgement for a decision, or "" when none is sent. A
// refusal is acknowledged only for the codes below, which tell the owner
// something they can act on; evidence refusals (not from the owner's device, no
// preview, reuse) are silent so the chat cannot be used to probe them.
func ackText(decision, prefix string, res store.ApprovalResult) string {
	if res.OK {
		if decision == "YES" {
			return fmt.Sprintf("Approved %s. It will be sent when sending is allowed.", prefix)
		}
		return fmt.Sprintf("Rejected %s.", prefix)
	}
	switch res.Code {
	case "hash_prefix_mismatch", "draft_expired", "already_terminal", "not_draft", "channel_disabled",
		"body_too_long", "recipient_is_self", "hash_mismatch", "class_a_gate_closed", "class_a_not_eligible", "card_only":
		return fmt.Sprintf("Not done (%s): %s.", prefix, res.Code)
	}
	return ""
}

// HandleSelfChat implements selfchat.Handler. m is a landed reply that quotes an
// approval message; the bridge has already stored it as suppressed evidence. Only
// an exact "YES xxxx" or "NO xxxx" is acted on; anything else is ignored. The
// function runs at any hour. A returned error means "redeliver".
func (d *Dispatcher) HandleSelfChat(ctx context.Context, m selfchat.Message) error {
	if d.Self == nil {
		return nil
	}
	decision, prefix, ok := selfchat.ParseReply(m.Text)
	if !ok || m.QuotedID == "" {
		return nil
	}
	if m.Forwarded {
		// A forwarded message is never approval evidence (Architect 61-r1 S2). Silent:
		// no decision, no acknowledgement, nothing burned.
		slog.Warn("whatsapp selfchat reply refused", "code", "forwarded")
		return nil
	}
	d.smu.Lock()
	defer d.smu.Unlock()
	ref, found, err := d.Self.PreviewLookup(ctx, m.QuotedID)
	if err != nil {
		return fmt.Errorf("preview lookup: %w", err)
	}
	if !found {
		return nil // quotes an acknowledgement or something that is not a preview
	}
	ev := store.SelfChatEvidence{
		Decision: decision, HashPrefix: prefix, FromMe: m.FromMe, InSelfChat: m.InSelfChat,
		SenderDevice: m.SenderDevice, BridgeDevice: m.BridgeDevice, QuotedPreviewID: m.QuotedID,
		EvidenceRawItemID: m.RawItemID, MessageAt: m.At,
	}
	var res store.ApprovalResult
	if decision == "YES" && ref.RiskClass == "A" && !d.Self.ClassAStillEligibleDraft(ctx, ref.Channel, ref.Kind, ref.Target) {
		// S1: a class A draft is re-checked when the owner says YES, not only at
		// claim time. A revoked confirmation, a removed card or a handle that is no
		// longer eligible is refused here: the draft stays a draft and nothing is
		// claimed. (A closed gate is refused in SQL, with the evidence unburned.)
		res = store.ApprovalResult{Code: "class_a_not_eligible"}
		slog.Info("whatsapp selfchat decision", "decision", decision, "ok", false, "code", res.Code)
		if text := ackText(decision, prefix, res); text != "" {
			d.acknowledge(ctx, ref.DraftID, text)
		}
		return nil
	}
	if decision == "YES" {
		res, err = d.Self.ApproveSelfChat(ctx, ref.DraftID, ref.ShownHash, ev)
	} else {
		res, err = d.Self.RejectSelfChat(ctx, ref.DraftID, ref.ShownHash, ev)
	}
	if err != nil {
		return fmt.Errorf("decide: %w", err)
	}
	slog.Info("whatsapp selfchat decision", "decision", decision, "ok", res.OK, "code", res.Code)
	if res.Code == "evidence_reused" {
		return nil // a redelivery of a reply already acted on: no second acknowledgement
	}
	if text := ackText(decision, prefix, res); text != "" {
		d.acknowledge(ctx, ref.DraftID, text)
	}
	return nil
}

// acknowledge sends the short reply to the self chat. Best effort: the decision
// stands whether or not this arrives.
func (d *Dispatcher) acknowledge(ctx context.Context, draftID, text string) {
	self := d.selfJID()
	if self.IsEmpty() {
		return
	}
	fc, cancel := finishCtx(ctx)
	defer cancel()
	mid := NewMessageID()
	row, ok, err := d.Self.AckCreate(fc, draftID, mid, self.String())
	if err != nil || !ok {
		return
	}
	switch err := d.sendSelf(fc, row, text); {
	case err == nil:
	case errors.Is(err, errSelfRefused):
		_, _ = d.Self.PreviewCancel(fc, row.ID)
	default:
		slog.Warn("whatsapp acknowledgement outcome unknown")
	}
}
