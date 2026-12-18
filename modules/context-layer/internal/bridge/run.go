package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/selfchat"
	"github.com/example-org/ai-context-layer/internal/store"
)

// ErrNotPaired means the session has no linked device. Worker mode returns it
// instead of showing a QR code: pairing is a manual `context pair` run.
var ErrNotPaired = errors.New("whatsapp session is not paired; run `context pair` as the context-worker user")

// Vitals is what the heartbeat needs from the bridge: no ids, no content.
type Vitals interface {
	SetConnected(source string, connected bool)
	Landed(source string)
}

func (r *Runner) setConnected(c bool) {
	if r.Vitals != nil {
		r.Vitals.SetConnected("whatsapp", c)
	}
}

func (r *Runner) landed() {
	if r.Vitals != nil {
		r.Vitals.Landed("whatsapp")
	}
}

// Runner is the long-lived WhatsApp bridge.
type Runner struct {
	Store        *store.Store
	SessionDir   string
	OfflineAlert time.Duration
	// Pair lets an unpaired session show a QR code. Only `context pair` sets
	// it. With Pair false the runner never produces a QR code or pairing
	// string anywhere: not stdout, not a log, not a file.
	Pair bool
	// QRTTY, when set together with Pair, also receives an ASCII rendering of
	// the QR code. The caller must pass an interactive terminal, never a pipe
	// or the journal.
	QRTTY io.Writer
	// PairedHook, if set, runs once when the phone confirms the pairing.
	PairedHook func()
	// Vitals, if set, receives the connected flag and the time of the last
	// landed message for the worker heartbeat. It carries no content.
	Vitals Vitals
	// Names, if set, resolves chat titles (local whatsmeow store first, then
	// a rate-limited, cached GetGroupInfo for a group on a live message). The
	// worker shares it with the processor task's title backfill, which reads
	// local names only. Names are data: never logged or templated.
	Names *ChatNames

	// MS-04 hooks, all optional and all nil in a pairing run. Attach hands the
	// connected whatsmeow client to the dispatcher (the bridge itself never
	// sends) and Detach withdraws it. OnConnected runs when the session is up.
	// Signals receives a fatal ban or disconnect event after the bridge has
	// stopped reconnecting. ReconnectMax is the number of consecutive failed
	// automatic reconnects before the bridge stops and alerts (default 10).
	// SelfChat, if set (MS-05), receives a landed reply to an approval message
	// from the account's own phone. The bridge reports facts only.
	SelfChat selfchat.Handler

	Attach       func(c *whatsmeow.Client)
	Detach       func()
	OnConnected  func(ctx context.Context)
	Signals      func(ctx context.Context, s Signal)
	ReconnectMax int

	// noReconnect is set by a fatal signal or after the reconnect limit: no
	// automatic reconnect follows.
	noReconnect atomic.Bool

	started       time.Time
	lastConnected time.Time
	// refused counts live refusals per message hash (quarantine.go).
	refused refusalTracker
}

// Run connects and blocks until ctx is cancelled.
//
// Live messages are written to raw_items before the handler returns. The
// client is in SynchronousAck mode, and a failed handler returns false, which
// makes whatsmeow skip the receipt. WhatsApp then redelivers. History-sync
// blobs are landed message by message before the handler returns; whatsmeow
// deletes the blob after dispatch, and the phone only sends it once, at pairing.
func (r *Runner) Run(ctx context.Context) error {
	if r.OfflineAlert <= 0 {
		r.OfflineAlert = 10 * 24 * time.Hour
	}
	r.started = time.Now()
	if err := ValidateSessionDir(r.SessionDir); err != nil {
		return err
	}
	// One client per session file. Two linked-device connections on the same
	// keys would corrupt the ratchet state.
	unlock, err := LockSession(r.SessionDir)
	if err != nil {
		return err
	}
	defer unlock()
	// A pairing QR that outlived a killed `context pair` is deleted here.
	RemoveQR(r.SessionDir)
	defer RemoveQR(r.SessionDir)

	container, err := OpenSession(ctx, r.SessionDir)
	if err != nil {
		return err
	}
	defer container.Close()

	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("whatsapp device: %w", err)
	}
	applyCompanion()

	client := whatsmeow.NewClient(device, newQuietLogger("whatsmeow"))
	client.EnableAutoReconnect = true
	client.SynchronousAck = true
	if !r.Pair {
		r.installClientHooks(ctx, client)
		defer func() {
			if r.Detach != nil {
				r.Detach()
			}
		}()
	}
	client.AddEventHandlerWithSuccessStatus(func(evt any) bool {
		return r.onEvent(ctx, client, evt)
	})
	if r.Names != nil && !r.Pair {
		// The pair run lands history only (names from the blob itself) and
		// never asks the server about groups.
		r.Names.Attach(client.Store.Contacts, client.Store.LIDs, client)
	}

	// qrOutcome is set only on a pairing run: it carries the end of the QR
	// channel (nil on success, ErrPairTimeout or ErrPairFailed otherwise).
	var qrOutcome chan error
	if client.Store.ID == nil {
		if !r.Pair {
			slog.Error("whatsapp_not_paired")
			if r.Store != nil {
				_ = r.Store.RecordFailure(ctx, "whatsapp", "whatsapp_not_paired")
			}
			return ErrNotPaired
		}
		qrChan, err := client.GetQRChannel(ctx)
		if err != nil {
			return fmt.Errorf("qr channel: %w", err)
		}
		qrOutcome = make(chan error, 1)
		go func() { qrOutcome <- r.showQR(ctx, qrChan) }()
	}

	if err := client.Connect(); err != nil {
		return fmt.Errorf("whatsapp connect: %w", err)
	}
	defer client.Disconnect()

	healthCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go r.healthLoop(healthCtx, client)

	if qrOutcome != nil {
		// SA-447: a pairing run whose codes ran out returns the error, so
		// `context pair` exits non-zero and a supervisor loop starts over.
		if err := awaitPair(ctx, qrOutcome); err != nil {
			r.setConnected(false)
			slog.Warn("whatsapp pairing ended without a scan")
			return err
		}
	} else {
		<-ctx.Done()
	}
	r.setConnected(false)
	slog.Info("whatsapp bridge shutting down")
	return nil
}

func (r *Runner) onEvent(ctx context.Context, client *whatsmeow.Client, evt any) bool {
	if sig, ok := onSignalEvent(evt); ok {
		if _, isLogout := evt.(*events.LoggedOut); !isLogout {
			r.signal(ctx, sig)
			return true
		}
		// A logout keeps its existing handling below, then signals too.
		defer r.signal(ctx, sig)
	}
	switch v := evt.(type) {
	case *events.Connected:
		r.lastConnected = time.Now()
		r.setConnected(true)
		slog.Info("whatsapp connected")
		_ = r.Store.RecordSuccess(ctx, "whatsapp", 0)
		if r.OnConnected != nil {
			go r.OnConnected(ctx)
		}
		return true
	case *events.Disconnected:
		r.setConnected(false)
		slog.Warn("whatsapp disconnected")
		return true
	case *events.PairSuccess:
		// The linked device id is a JID: not logged. The QR is no longer useful.
		RemoveQR(r.SessionDir)
		slog.Info("whatsapp_paired")
		if r.PairedHook != nil {
			r.PairedHook()
		}
		return true
	case *events.LoggedOut:
		r.setConnected(false)
		slog.Error("whatsapp_logged_out", "reason", int(v.Reason))
		_ = r.Store.RecordFailure(ctx, "whatsapp", fmt.Sprintf("whatsapp_logged_out (reason %d)", v.Reason))
		return true
	case *events.Message:
		msg := inbound(v, false, r.chatTitle(ctx, v.Info.Chat))
		r.enrichSender(ctx, &msg, v.Info.Sender)
		err := r.landInbound(ctx, v, msg, store.PriorityLive)
		if err != nil {
			// Not acked (redelivered) until refused LiveRefusalLimit times,
			// then quarantined and acked. Chat kind and message hash only in
			// logs: no JID, no message id, no error text (SA-446).
			return r.refuseLive(ctx, v.Info.Chat, v.Info.ID, err)
		}
		r.refused.forget(MessageHash(v.Info.ID))
		r.landed()
		return true
	case *events.HistorySync:
		if err := r.landHistory(ctx, client, v); err != nil {
			slog.Error("whatsapp_history_land_failed", "kind", ErrKind(err))
			_ = r.Store.RecordFailure(ctx, "whatsapp", "whatsapp_history_land_failed: "+ErrKind(err))
			return false
		}
		return true
	case *events.GroupInfo:
		// A rename seen live: no network call needed.
		if v.Name != nil {
			r.Names.Remember(v.JID, v.Name.Name)
		}
		return true
	case *events.JoinedGroup:
		r.Names.Remember(v.JID, v.GroupInfo.Name)
		return true
	case *events.UndecryptableMessage:
		// Returning false would stop whatsmeow asking the sender to retry.
		// The sender, chat and message id are not logged.
		slog.Warn("whatsapp_undecryptable")
		return true
	default:
		return true
	}
}

// landHistory lands one history-sync blob message by message. A message that
// cannot be landed is quarantined, never only logged: the blob is one-shot
// (quarantine.go). It returns an error only when a quarantine cannot be
// recorded or the context ends, and then stops.
func (r *Runner) landHistory(ctx context.Context, client *whatsmeow.Client, evt *events.HistorySync) error {
	if evt == nil || evt.Data == nil {
		return nil
	}
	var n, attempted, quarantined int
	refuse := func(h historyRefusal) error {
		quarantined++
		return r.quarantineHistory(ctx, h)
	}
	for _, conv := range evt.Data.GetConversations() {
		chat, chatErr := types.ParseJID(conv.GetID())
		chatKind := "unknown"
		name := ""
		if chatErr == nil {
			chatKind = ChatKind(chat)
			// History sync is a bulk path: the blob's own name, else the
			// local store. It never calls GetGroupInfo.
			name = conv.GetName()
			r.Names.Remember(chat, name)
			if name == "" {
				name, _ = r.Names.LocalName(ctx, chat)
			}
		}
		for i, hm := range conv.GetMessages() {
			web := hm.GetMessage()
			if web == nil {
				continue // an empty slot: nothing to land or refuse
			}
			attempted++
			ref := historyRefusal{
				chatKind: chatKind, keyID: types.MessageID(web.GetKey().GetID()),
				convID: conv.GetID(), timestamp: web.GetMessageTimestamp(), index: i,
				code: QuarantineKindParse,
			}
			if chatErr != nil {
				if err := refuse(ref); err != nil {
					return err
				}
				continue
			}
			parsed, err := client.ParseWebMessage(chat, web)
			if err != nil {
				// The parse error can quote a JID: kind and hash only.
				slog.Warn("whatsapp_history_parse_failed", "chat", chatKind, "msg_hash", MessageHash(ref.keyID))
				if err := refuse(ref); err != nil {
					return err
				}
				continue
			}
			msg := inbound(parsed, true, name)
			r.enrichSender(ctx, &msg, parsed.Info.Sender)
			if msg.MessageID == "" {
				if err := refuse(ref); err != nil {
					return err
				}
				continue
			}
			if err := r.landInbound(ctx, parsed, msg, store.PriorityWhatsAppHistory); err != nil {
				if ctx.Err() != nil {
					return err
				}
				slog.Error("whatsapp_history_message_land_failed", "chat", chatKind, "msg_hash", MessageHash(parsed.Info.ID), "kind", ErrKind(err))
				ref.keyID = parsed.Info.ID
				ref.code = quarantineCode(err)
				if err := refuse(ref); err != nil {
					return err
				}
				continue
			}
			r.landed()
			n++
		}
	}
	if quarantined > 0 && ingest.QuarantineHalts(quarantined, attempted) {
		// Landing went on (the blob cannot be fetched again); the halt makes
		// observe fail until the owner has reviewed the quarantine.
		slog.Error("whatsapp_quarantine_halt", "path", "history", "quarantined", quarantined, "attempted", attempted)
		msg := fmt.Sprintf("%s: %d of %d whatsapp history messages quarantined in one blob (limit %d, or %d%%); the rest of the blob was landed",
			ingest.ErrQuarantineHalt, quarantined, attempted, ingest.MaxQuarantinePerRun, ingest.MaxQuarantinePercent)
		if err := r.Store.HaltForQuarantine(ctx, "whatsapp", msg); err != nil {
			return err
		}
	}
	slog.Info("landed whatsapp history chunk", "messages", n, "quarantined", quarantined)
	return nil
}

func (r *Runner) healthLoop(ctx context.Context, client *whatsmeow.Client) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.report(ctx, client)
		}
	}
}

func (r *Runner) report(ctx context.Context, client *whatsmeow.Client) {
	if client.IsConnected() {
		r.lastConnected = time.Now()
		_ = r.Store.RecordSuccess(ctx, "whatsapp", 0)
		return
	}
	since := r.offlineSince(ctx)
	offline := time.Since(since)
	msg := fmt.Sprintf("whatsapp disconnected for %s", offline.Round(time.Minute))
	if offline >= r.OfflineAlert {
		msg = fmt.Sprintf("whatsapp has been offline for %s; a linked device is unlinked after about 14 days without the primary phone", offline.Round(time.Hour))
		slog.Error(msg)
		_ = r.Store.RecordFailure(ctx, "whatsapp", msg)
		return
	}
	slog.Warn(msg)
	_ = r.Store.RecordStatus(ctx, "whatsapp", "disconnected", msg)
}

func (r *Runner) offlineSince(ctx context.Context) time.Time {
	since := r.started
	if !r.lastConnected.IsZero() {
		since = r.lastConnected
	}
	rows, err := r.Store.ListHealth(ctx)
	if err != nil {
		return since
	}
	for _, row := range rows {
		if row.Source == "whatsapp" && row.LastSuccessAt != nil && row.LastSuccessAt.Before(since) {
			since = *row.LastSuccessAt
		}
	}
	return since
}

// titleLookupTimeout bounds the one GetGroupInfo call a live message can
// make, so the handler (and the receipt) is never held for long.
const titleLookupTimeout = 10 * time.Second

func (r *Runner) chatTitle(ctx context.Context, chat types.JID) string {
	if r.Names == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, titleLookupTimeout)
	defer cancel()
	return r.Names.Resolve(ctx, chat)
}

// enrichSender attaches what the processor will need to join a sender to a
// contact: the phone JID for a LID sender and the address-book name. Local
// store only, no network, so the handler (and the receipt) is never held up.
func (r *Runner) enrichSender(ctx context.Context, msg *payload.WhatsApp, sender types.JID) {
	if r.Names == nil || msg.FromMe {
		return
	}
	msg.SenderPN, msg.SenderContactName = r.Names.SenderIdentity(ctx, sender)
}

func inbound(evt *events.Message, historical bool, chatName string) payload.WhatsApp {
	info := evt.Info
	alt := ""
	if !info.SenderAlt.IsEmpty() {
		alt = info.SenderAlt.String()
	}
	return payload.WhatsApp{
		ChatJID:    info.Chat.String(),
		ChatName:   chatName,
		SenderJID:  info.Sender.String(),
		SenderAlt:  alt,
		PushName:   info.PushName,
		MessageID:  string(info.ID),
		Timestamp:  info.Timestamp,
		Text:       textOf(evt.Message),
		FromMe:     info.IsFromMe,
		IsGroup:    info.IsGroup,
		Historical: historical,
	}
}

func textOf(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	if msg.GetConversation() != "" {
		return msg.GetConversation()
	}
	if ext := msg.GetExtendedTextMessage(); ext != nil && ext.GetText() != "" {
		return ext.GetText()
	}
	if img := msg.GetImageMessage(); img != nil && img.GetCaption() != "" {
		return img.GetCaption()
	}
	if vid := msg.GetVideoMessage(); vid != nil && vid.GetCaption() != "" {
		return vid.GetCaption()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		if doc.GetCaption() != "" {
			return doc.GetCaption()
		}
		if doc.GetFileName() != "" {
			return "[file] " + doc.GetFileName()
		}
	}
	switch {
	case msg.GetImageMessage() != nil:
		return "[image]"
	case msg.GetVideoMessage() != nil:
		return "[video]"
	case msg.GetProtocolMessage() != nil && msg.GetProtocolMessage().GetType() == waE2E.ProtocolMessage_REVOKE:
		return "[deleted]"
	case msg.GetAudioMessage() != nil:
		return "[audio]"
	case msg.GetStickerMessage() != nil:
		return "[sticker]"
	case msg.GetContactMessage() != nil:
		return "[contact]"
	case msg.GetLocationMessage() != nil:
		return "[location]"
	default:
		return ""
	}
}
