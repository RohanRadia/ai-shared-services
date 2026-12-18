package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/selfchat"
	"github.com/example-org/ai-context-layer/internal/store"
)

// This file is the bridge's half of the WhatsApp dispatcher (MS-04): the own-send
// join on the receive path, the ban and disconnect signals, the reconnect
// backoff and the companion metadata. The bridge never sends anything: the
// dispatcher (internal/wadispatch) is the only package that calls SendMessage.

// --- companion metadata (v2.1 section 3.2, AC7) ------------------------------------

// The companion presents itself as a desktop client. This is the default
// proposal of v2.1 section 3.2; MS-00 spike 7 (which needs a throwaway number)
// has not recorded a better verified label, so it is not changed here.
//
// DeviceProps is only sent at registration, i.e. when the phone links the
// device. Changing these values does not rename a device that is already
// linked: the phone keeps showing the name it was paired with ("context-layer")
// until a later, planned re-pair. That re-pair is a separate step with its own
// approval, never part of a deploy of this code and never during a temporary
// ban (docs/RUNBOOK.md, "Companion name").
const (
	CompanionOS      = "Windows"
	CompanionCountry = "GB"
)

// CompanionVersion is the OS version presented to the phone.
var CompanionVersion = [3]uint32{10, 0, 0}

// applyCompanion sets the process-wide whatsmeow registration properties. It
// does not call SetWAVersion (the library pins the web version, and spoofing it
// risks a 405) and does not touch WebSubPlatform (MS-00 spike 9 has not verified
// a better match).
func applyCompanion() {
	// Desktop platform asks the phone for a longer history sync. The phone
	// still decides how much to send, and it only does it at pairing.
	wastore.SetOSInfo(CompanionOS, CompanionVersion)
	wastore.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	wastore.DeviceProps.RequireFullSync = proto.Bool(true)
	if wastore.DeviceProps.HistorySyncConfig != nil {
		wastore.DeviceProps.HistorySyncConfig.FullSyncDaysLimit = proto.Uint32(365)
		wastore.DeviceProps.HistorySyncConfig.FullSyncSizeMbLimit = proto.Uint32(1024)
	}
	if ua := wastore.BaseClientPayload.UserAgent; ua != nil {
		ua.LocaleCountryIso31661Alpha2 = proto.String(CompanionCountry)
	}
}

// --- own-send join on the receive path (v2 section 10.2) ---------------------------

// ownJoin is what a from-me message that belongs to an outbox row needs at
// landing: the canonical chat, the stable hash and, after landing, the link.
type ownJoin struct {
	ref  store.OutboxRef
	hash string
}

// joinOwn consults the outbox for a message this account sent. It changes msg
// only when the message id is a write-ahead provider id: the chat becomes the
// chat the dispatcher addressed (so a LID-form echo does not make a second
// source id), an approval preview is suppressed and its text dropped, and an own
// reaction records its target. Every other message, including everything not
// from this account, returns (nil, nil) and is landed exactly as before.
// An error is a lookup failure: the caller must not ack, so redelivery retries.
func (r *Runner) joinOwn(ctx context.Context, evt *events.Message, msg *payload.WhatsApp) (*ownJoin, error) {
	if !msg.FromMe || msg.MessageID == "" || r.Store == nil {
		return nil, nil
	}
	ref, found, err := r.Store.OutboxLookupRef(ctx, msg.MessageID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	if ref.ChatJID != "" {
		msg.ChatJID = ref.ChatJID
	}
	switch ref.Kind {
	case "approval_preview":
		msg.Suppressed, msg.Text = true, ""
	case "reaction":
		// Whatever the echo looks like, a message that matches a reaction row
		// is a reaction and never a text document (FF-DD-WA-8): the marker is
		// set even when the library gave no key.
		msg.ReactionTargetID = "unspecified"
		if rm := evt.Message.GetReactionMessage(); rm != nil {
			if id := rm.GetKey().GetID(); id != "" {
				msg.ReactionTargetID = id
			}
			msg.ReactionEmoji = rm.GetText()
		}
	case "reply":
		if ci := evt.Message.GetExtendedTextMessage().GetContextInfo(); ci != nil {
			msg.QuotedID = ci.GetStanzaID()
			msg.QuotedSenderJID = ci.GetParticipant()
		}
	}
	return &ownJoin{ref: ref, hash: msg.OutboxHash(msg.ChatJID)}, nil
}

// landInbound lands one received message. A message that belongs to an outbox
// row (a message this account sent) lands under the outbox hash and is linked to
// its row; every other message lands exactly as before (Land / LandHistory).
func (r *Runner) landInbound(ctx context.Context, evt *events.Message, msg payload.WhatsApp, prio store.Priority) error {
	reply, err := r.selfChatReply(ctx, evt, &msg)
	if err != nil {
		return err
	}
	own, err := r.joinOwn(ctx, evt, &msg)
	if err != nil {
		return err
	}
	if own == nil {
		if prio == store.PriorityWhatsAppHistory {
			err = LandHistory(ctx, r.Store, msg)
		} else {
			err = Land(ctx, r.Store, msg)
		}
		if err != nil || reply == nil || prio == store.PriorityWhatsAppHistory {
			return err
		}
		return r.handleSelfChat(ctx, reply, msg)
	}
	if err := LandOwn(ctx, r.Store, msg, own.hash, prio); err != nil {
		return err
	}
	return r.linkOwn(ctx, own, msg)
}

// linkOwn records the raw row on the outbox row (idempotent, first link wins).
func (r *Runner) linkOwn(ctx context.Context, j *ownJoin, msg payload.WhatsApp) error {
	rawID, ok, err := r.Store.RawItemID(ctx, "whatsapp", msg.SourceID())
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("own message not found after landing")
	}
	_, err = r.Store.OutboxLinkRaw(ctx, msg.MessageID, rawID, msg.ChatJID, "echo")
	return err
}

// --- ban and disconnect signals (v2.1 section 3.4, AC2) ----------------------------

// Signal kinds. Each one, except a plain disconnect, trips the channel kill
// switch (wadispatch.Guard) and stops the automatic reconnect.
const (
	SignalTemporaryBan  = "temporary_ban"
	SignalLoggedOut     = "logged_out"
	SignalClientOutdate = "client_outdated"
	SignalStreamReplace = "stream_replaced"
	SignalBadUserAgent  = "bad_user_agent"
)

// Signal is a fatal connection event. Code is the WhatsApp reason code and
// Expire the ban length; neither is personal data.
type Signal struct {
	Kind   string
	Code   int
	Expire time.Duration
}

// signal records a fatal event: no further automatic reconnect, health error,
// an ERROR log line (the alert), and the hook (kill switch, dispatcher halt).
// It never re-pairs and never reconnects.
func (r *Runner) signal(ctx context.Context, s Signal) {
	r.noReconnect.Store(true)
	r.setConnected(false)
	slog.Error("whatsapp_channel_signal", "signal", s.Kind, "code", s.Code, "expire_s", int(s.Expire/time.Second))
	if r.Store != nil {
		_ = r.Store.RecordFailure(ctx, "whatsapp", fmt.Sprintf("whatsapp_%s (code %d)", s.Kind, s.Code))
	}
	if r.Signals != nil {
		r.Signals(ctx, s)
	}
}

// onSignalEvent maps a library event to a Signal. ok is false for any other event.
func onSignalEvent(evt any) (Signal, bool) {
	switch v := evt.(type) {
	case *events.TemporaryBan:
		return Signal{Kind: SignalTemporaryBan, Code: int(v.Code), Expire: v.Expire}, true
	case *events.LoggedOut:
		return Signal{Kind: SignalLoggedOut, Code: int(v.Reason)}, true
	case *events.ClientOutdated:
		return Signal{Kind: SignalClientOutdate, Code: int(events.ConnectFailureClientOutdated)}, true
	case *events.StreamReplaced:
		return Signal{Kind: SignalStreamReplace}, true
	case *events.ConnectFailure:
		if v.Reason == events.ConnectFailureBadUserAgent {
			return Signal{Kind: SignalBadUserAgent, Code: int(v.Reason)}, true
		}
	}
	return Signal{}, false
}

// --- reconnect backoff (v2.1 section 3.5, AC12) ------------------------------------

const (
	// DefaultReconnectMax is the number of consecutive failed reconnects after
	// which the bridge stops and alerts.
	DefaultReconnectMax = 10
	reconnectCap        = 15 * time.Minute
)

// ReconnectDelay is the wait before the next attempt after n consecutive
// failures: 2 s, 4 s, 8 s, ... capped at 15 minutes. n below 1 is 2 s.
func ReconnectDelay(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 20 {
		return reconnectCap
	}
	d := 2 * time.Second << (n - 1)
	if d > reconnectCap {
		return reconnectCap
	}
	return d
}

// reconnectExtra is how long the hook must itself wait so the total wait before
// the next attempt is ReconnectDelay(n). The library adds n*2 s after the hook
// returns, so the hook supplies only the difference.
func reconnectExtra(n int) time.Duration {
	d := ReconnectDelay(n) - time.Duration(n)*2*time.Second
	if d < 0 {
		return 0
	}
	return d
}

// reconnectHook is installed as whatsmeow's AutoReconnectHook (it runs after a
// failed automatic reconnect). It returns false, which ends the loop, on a fatal
// signal, after r.ReconnectMax consecutive failures (alert), or when ctx ends.
// The library resets its failure count on a successful connect, which resets the
// backoff. A TemporaryBan never reaches here: the library sets expectDisconnect
// on a 402 (asserted in own_test.go), and noReconnect covers the rest.
func (r *Runner) reconnectHook(ctx context.Context, failures func() int, sleep func(context.Context, time.Duration) bool) func(error) bool {
	max := r.ReconnectMax
	if max <= 0 {
		max = DefaultReconnectMax
	}
	return func(error) bool {
		n := failures()
		if r.noReconnect.Load() {
			return false
		}
		if n >= max {
			slog.Error("whatsapp_reconnect_gave_up", "failures", n)
			if r.Store != nil {
				_ = r.Store.RecordFailure(ctx, "whatsapp", fmt.Sprintf("whatsapp_reconnect_gave_up after %d failures", n))
			}
			r.setConnected(false)
			return false
		}
		if extra := reconnectExtra(n); extra > 0 && !sleep(ctx, extra) {
			return false
		}
		return !r.noReconnect.Load()
	}
}

func sleepCtxBool(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// installClientHooks wires the reconnect hook and hands the client to the
// dispatcher (if one is attached to this runner).
func (r *Runner) installClientHooks(ctx context.Context, client *whatsmeow.Client) {
	client.AutoReconnectHook = r.reconnectHook(ctx, func() int { return client.AutoReconnectErrors }, sleepCtxBool)
	if r.Attach != nil {
		r.Attach(client)
	}
}

// --- owner approval over the self-chat (MS-05, C-10) -------------------------------

// selfChatReply recognises a reply to an approval message: a message this
// account sent (from_me), in its own one-to-one chat, that quotes the id of an
// approval_preview outbox row. Such a message is landed as raw evidence with no
// text and is marked Suppressed, so the processor finishes it with no document
// (FF-DD-WA-7: no searchable document for an approval exchange). The returned
// facts go to the dispatcher after the landing; the bridge decides nothing.
// Any other self-chat message (a note to self) is returned as nil and lands
// exactly as before. An error is a lookup failure: the caller must not ack.
func (r *Runner) selfChatReply(ctx context.Context, evt *events.Message, msg *payload.WhatsApp) (*selfchat.Message, error) {
	if r.SelfChat == nil || r.Store == nil || !msg.FromMe || msg.IsGroup || evt == nil || evt.Message == nil {
		return nil, nil
	}
	users, bridgeDevice, ok := r.SelfChat.SelfIdentity()
	if !ok || !ownChat(evt.Info.Chat, users) {
		return nil, nil
	}
	ci := evt.Message.GetExtendedTextMessage().GetContextInfo()
	quoted := ci.GetStanzaID()
	if quoted == "" {
		return nil, nil
	}
	ref, found, err := r.Store.OutboxLookupRef(ctx, quoted)
	if err != nil {
		return nil, err
	}
	if !found || ref.Kind != "approval_preview" {
		return nil, nil
	}
	m := &selfchat.Message{
		MessageID: msg.MessageID, QuotedID: quoted, Text: msg.Text, FromMe: true, InSelfChat: true,
		SenderDevice: int(evt.Info.Sender.Device), BridgeDevice: bridgeDevice, At: msg.Timestamp,
		Forwarded: forwardedContext(ci) || forwardedContext(ci.GetQuotedMessage().GetExtendedTextMessage().GetContextInfo()),
	}
	msg.Suppressed, msg.Text, msg.QuotedID = true, "", quoted
	return m, nil
}

// forwardedContext reports a forwarded flag or a non-zero forwarding score on a
// message's context info (nil-safe). Forwarded messages are never approval
// evidence (Architect 61-r1 S2).
func forwardedContext(ci *waE2E.ContextInfo) bool {
	return ci != nil && (ci.GetIsForwarded() || ci.GetForwardingScore() > 0)
}

// ownChat reports whether chat is the account's own one-to-one chat (its phone or
// LID user part).
func ownChat(chat types.JID, users []string) bool {
	if chat.Server != types.DefaultUserServer && chat.Server != types.HiddenUserServer {
		return false
	}
	for _, u := range users {
		if u != "" && chat.User == u {
			return true
		}
	}
	return false
}

// handleSelfChat hands a landed reply to the dispatcher with the raw item id
// that evidences it. It runs only for a live message, after the landing is
// durable (land before act). A failure is returned so the message is not acked
// and redelivered; approval and rejection are one-time in SQL, so a retry cannot
// act twice.
func (r *Runner) handleSelfChat(ctx context.Context, m *selfchat.Message, msg payload.WhatsApp) error {
	id, ok, err := r.Store.RawItemID(ctx, "whatsapp", msg.SourceID())
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("self-chat reply not found after landing")
	}
	m.RawItemID = id
	return r.SelfChat.HandleSelfChat(ctx, *m)
}
