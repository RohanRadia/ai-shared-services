// Package wadispatch is the logical WhatsApp dispatcher (MS-04). It lives inside
// the one worker process, next to the bridge that owns the whatsmeow session; it
// is not a separate unit or service account (F04 / D9, residual R-VM). It is the
// only package in the repository that calls SendMessage (FF-DD-WA-6,
// internal/fit/ms04_test.go), and it is inert: RunOnce does nothing at all
// unless the whatsapp control row is enabled, and no test or default
// configuration connects to WhatsApp (the tests use a fake Client).
//
// Order of one send, each step a gate that fails closed:
//
//  1. control enabled (database row; default disabled), not halted by a ban or
//     logout signal, client attached and connected
//  2. a write-ahead message id, then outbox_claim (kill switch, content hash,
//     class A gate, caps 30/day 6/hour 3 per 10 minutes, all repeated there;
//     Store.OutboxClaim also re-asks class A eligibility of the exact handle)
//  3. the claimed row is validated (class, chat, text), the test-window allowlist
//     (migration 046) is asked again, and an identical body that already went to
//     another chat is refused
//  4. human-like path: presence available, MarkRead (a reply only), composing, a
//     jitter of 2 to 8 seconds scaled by the text length, paused. Never two sends
//     at once
//  5. the control row, the halt flag, a fresh row-locked re-read of the claimed
//     row's state (outbox_dispatch_check; lock released when the check statement
//     ends, not held through the provider call) and the context are checked once
//     more, immediately before the provider call
//  6. one SendMessage with SendRequestExtra{ID} read from the claimed row. Never
//     retried: a failure that may have reached the server is unknown, and only
//     the echo coming back through the bridge resolves it
//  7. the outbox row is marked sent and the dispatcher's own copy is landed with
//     insert-if-absent and the stable outbox hash, then linked to its row
//
// There are no quiet hours (Round 104, the owner t299u): an approved row is sent as
// soon as every gate above passes, at any hour.
//
// Logs carry codes and counts only: never a JID, number, message id, push name or
// text.
package wadispatch

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	mrand "math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata" // keep Europe/London loadable on a minimal image (other packages use it)
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testwindow"
)

// Channel is the outbox channel this dispatcher serves.
const Channel = "whatsapp"

// Result codes of RunOnce that are not outbox states.
const (
	CodeDisabled     = "channel_disabled"
	CodeHalted       = "channel_halted"
	CodeNotConnected = "not_connected"
	CodeSent         = "sent"
	CodeUnknown      = "unknown"
	CodeFailed       = "failed"
)

// Fault points (crash injection in tests).
const (
	PointAfterClaim = "after_claim" // claimed, nothing sent
	PointBeforeSend = "before_send" // every re-check passed, provider call next
	PointAfterSend  = "after_send"  // the provider acknowledged, outbox not yet marked
	PointAfterMark  = "after_mark"  // marked sent, own copy not yet landed
)

// MaxTextRunes is the longest body a draft can carry (the approval preview shows
// the whole body and is limited to 4,000 characters, C-10).
const MaxTextRunes = 4000

// Client is the part of *whatsmeow.Client the dispatcher uses. A test supplies a
// fake; nothing in a test ever connects to WhatsApp.
type Client interface {
	IsConnected() bool
	SendPresence(ctx context.Context, state types.Presence) error
	SendChatPresence(ctx context.Context, jid types.JID, state types.ChatPresence, media types.ChatPresenceMedia) error
	MarkRead(ctx context.Context, ids []types.MessageID, timestamp time.Time, chat, sender types.JID, receiptTypeExtra ...types.ReceiptType) error
	SendMessage(ctx context.Context, to types.JID, message *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
}

// DB is the dispatcher's database surface (*store.Store on the context_dispatcher
// role, with SetClassAEligibility set: the dispatcher role cannot read the corpus).
type DB interface {
	ControlEnabled(ctx context.Context, channel string) (bool, error)
	ControlTrip(ctx context.Context, channel, code string) (bool, error)
	OutboxClaim(ctx context.Context, channel, providerID string, lease time.Duration) (store.OutboxClaimRow, error)
	OutboxDispatchCheck(ctx context.Context, draftID string) (string, error)
	MarkSent(ctx context.Context, id, providerChatJID string) error
	MarkUnknown(ctx context.Context, id, code string) error
	MarkFailed(ctx context.Context, id, code string) error
	WhatsAppRefuseDuplicate(ctx context.Context, id string) (bool, error)
	ReapStale(ctx context.Context) (int, error)
	ExpireDue(ctx context.Context) (int, error)
	WhatsAppReconcileList(ctx context.Context, limit int) ([]store.WAReconcileRow, error)
	ResolveUnknownSent(ctx context.Context, id, method, actor string) error
	// Migration 046: the test-window allowlist (testwindow.Checker).
	TestWindowEnforced(ctx context.Context) (bool, error)
	TestAllowlistHas(ctx context.Context, kind, value string) (bool, error)
}

// Lander is the writer-role half: the dispatcher's own copy of a message it sent
// (insert-if-absent, so it can never overwrite the echo's payload) and the raw
// link on the outbox row.
type Lander interface {
	LandIfAbsent(ctx context.Context, source, sourceID string, payload []byte, hash string, receivedAt time.Time, prio store.Priority) (store.LandResult, error)
	OutboxLinkRaw(ctx context.Context, providerID, rawItemID, chatJID, method string) (bool, error)
}

// Dispatcher sends approved WhatsApp rows. Create it as a struct literal; use
// Attach and Detach to hand it the bridge's connected client. RunOnce holds a
// lock, so a second caller waits: no parallel sends.
type Dispatcher struct {
	DB    DB
	Land  Lander
	Lease time.Duration
	Now   func() time.Time
	// Sleep waits d or until ctx ends (false). Rand returns [0,1). Tests replace
	// both so no test waits.
	Sleep func(ctx context.Context, d time.Duration) bool
	Rand  func() float64
	// ID chooses the write-ahead message id (default NewMessageID); a test
	// supplies a fixed one to land an echo before the claim.
	ID func() string
	// Fault is called at the named points; a test panics from it to model a crash.
	Fault func(point string)

	mu        sync.Mutex // one send at a time
	cmu       sync.RWMutex
	client    Client
	self      types.JID // the linked account's own JID, set by Attach
	halted    atomic.Bool
	announced atomic.Bool

	// MS-05 (selfchat.go). Self is the self-chat approval surface; nil leaves
	// previews and replies inert. bdev is this bridge's own device id, selfLID the
	// LID user part of the linked account. Both are set under cmu.
	Self     SelfChatDB
	bdev     int
	selfLID  string
	selfDone atomic.Bool // the owner's user parts are recorded for this attach
	smu      sync.Mutex  // one self-chat message at a time (not the customer send lock)
	skipped  map[string]struct{}
}

// Result is what one RunOnce did. ID is the outbox row id (never logged here).
type Result struct {
	Code string
	ID   string
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Dispatcher) fault(p string) {
	if d.Fault != nil {
		d.Fault(p)
	}
}

func (d *Dispatcher) lease() time.Duration {
	if d.Lease > 0 {
		return d.Lease
	}
	return 5 * time.Minute
}

func (d *Dispatcher) sleep(ctx context.Context, t time.Duration) bool {
	if d.Sleep != nil {
		return d.Sleep(ctx, t)
	}
	tm := time.NewTimer(t)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-tm.C:
		return true
	}
}

func (d *Dispatcher) rnd() float64 {
	if d.Rand != nil {
		return d.Rand()
	}
	return mrand.Float64()
}

// Attach hands the dispatcher the connected client (bridge.Runner.Attach) and
// the linked account's own JID, and Detach withdraws them. A draft to the owner's
// own chat is refused (MS-02 refuses it at draft time too). A new client has not
// announced presence yet.
func (d *Dispatcher) Attach(c Client, self types.JID) {
	d.cmu.Lock()
	d.client, d.self, d.bdev, d.selfLID = c, self.ToNonAD(), int(self.Device), ""
	d.cmu.Unlock()
	d.announced.Store(false)
	d.selfDone.Store(false)
}

// Detach withdraws the client.
func (d *Dispatcher) Detach() {
	d.cmu.Lock()
	d.client, d.self, d.bdev, d.selfLID = nil, types.JID{}, 0, ""
	d.cmu.Unlock()
	d.announced.Store(false)
	d.selfDone.Store(false)
}

func (d *Dispatcher) cur() Client {
	d.cmu.RLock()
	defer d.cmu.RUnlock()
	return d.client
}

func (d *Dispatcher) selfJID() types.JID {
	d.cmu.RLock()
	defer d.cmu.RUnlock()
	return d.self
}

// Halted reports whether a fatal signal stopped sending for this process.
func (d *Dispatcher) Halted() bool { return d.halted.Load() }

// trips are the signal kinds that disable the channel (v2.1 section 3.4). The
// strings are the store.Trip* codes and bridge.Signal* kinds.
var trips = map[string]string{
	"temporary_ban":   store.TripTemporaryBan,
	"logged_out":      store.TripLoggedOut,
	"client_outdated": store.TripClientOutdated,
	"stream_replaced": store.TripStreamReplaced,
	"bad_user_agent":  store.TripBadUserAgent,
}

// Guard is bridge.Runner.Signals: a ban, logout, outdated client, replaced
// stream or rejected user agent halts sending for this process at once and trips
// the persisted kill switch, so a restart does not resume it. It never
// reconnects and never re-pairs. It uses a context that survives cancellation:
// the trip must reach the database.
func (d *Dispatcher) Guard(ctx context.Context, kind string) {
	code, ok := trips[kind]
	if !ok {
		return
	}
	d.halted.Store(true)
	fc, cancel := finishCtx(ctx)
	defer cancel()
	if _, err := d.DB.ControlTrip(fc, Channel, code); err != nil {
		slog.Error("whatsapp_trip_failed", "signal", kind)
		return
	}
	slog.Error("whatsapp_channel_tripped", "signal", kind)
}

// Announce sends SendPresence(available) once per connection (AC8), and only
// while the channel is enabled: a disabled channel makes no network call at all.
// The bridge calls it when the session comes up; RunOnce calls it before a send
// if it has not yet.
func (d *Dispatcher) Announce(ctx context.Context) {
	c := d.cur()
	if c == nil || d.announced.Load() || d.halted.Load() {
		return
	}
	if on, err := d.DB.ControlEnabled(ctx, Channel); err != nil || !on {
		return
	}
	if err := c.SendPresence(ctx, types.PresenceAvailable); err != nil {
		slog.Warn("whatsapp presence failed")
		return
	}
	d.announced.Store(true)
}

// Delay is the typing wait for a body of n characters: about 30 to 60 ms per
// character (r picks the point in that range), clamped to 2 to 8 seconds.
func Delay(n int, r float64) time.Duration {
	if r < 0 || r >= 1 || math.IsNaN(r) {
		r = 0.5
	}
	per := 30 + 30*r
	d := time.Duration(float64(n)*per) * time.Millisecond
	if d < 2*time.Second {
		return 2 * time.Second
	}
	if d > 8*time.Second {
		return 8 * time.Second
	}
	return d
}

// NewMessageID returns a WhatsApp-style message id, chosen before the claim so
// it is written ahead of the provider call. It is not derived from anything.
func NewMessageID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("wadispatch: no entropy")
	}
	return "3EB0" + strings.ToUpper(hex.EncodeToString(b[:]))
}

// RunOnce makes at most one send attempt. It never blocks on a closed gate: it
// reports why it did nothing.
func (d *Dispatcher) RunOnce(ctx context.Context) (Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	// 1. The kill switch. Disabled means nothing is claimed and nothing is called.
	on, err := d.DB.ControlEnabled(ctx, Channel)
	if err != nil {
		return Result{}, fmt.Errorf("control: %w", err)
	}
	if !on {
		return Result{Code: CodeDisabled}, nil
	}
	if d.halted.Load() {
		return Result{Code: CodeHalted}, nil
	}
	c := d.cur()
	if c == nil || !c.IsConnected() {
		return Result{Code: CodeNotConnected}, nil
	}
	// 2. Write-ahead id, then the claim (repeats kill switch, hash, gate, caps and
	// the class A eligibility of the exact handle).
	mid := NewMessageID()
	if d.ID != nil {
		mid = d.ID()
	}
	row, err := d.DB.OutboxClaim(ctx, Channel, mid, d.lease())
	if err != nil {
		return Result{}, fmt.Errorf("claim: %w", err)
	}
	if row.Code != "ok" {
		return Result{Code: row.Code}, nil
	}
	d.fault(PointAfterClaim)
	return d.send(ctx, c, row, mid)
}

func finishCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

func (d *Dispatcher) fail(ctx context.Context, row store.OutboxClaimRow, code string) (Result, error) {
	fc, cancel := finishCtx(ctx)
	defer cancel()
	if err := d.DB.MarkFailed(fc, row.ID, code); err != nil {
		return Result{ID: row.ID}, fmt.Errorf("mark failed: %w", err)
	}
	slog.Warn("whatsapp send failed", "code", code)
	return Result{Code: CodeFailed, ID: row.ID}, nil
}

// plan is a validated row.
type plan struct {
	kind     string
	chat     types.JID
	chatStr  string
	isGroup  bool
	text     string
	emoji    string
	quoteID  string
	quoteSnd types.JID
	quoteMe  bool
	quoteTxt string
}

type rowTarget struct {
	ChatJID string `json:"chat_jid"`
	IsGroup bool   `json:"is_group"`
	Quote   *struct {
		MessageID string `json:"message_id"`
		SenderJID string `json:"sender_jid"`
		FromMe    bool   `json:"from_me"`
		Text      string `json:"text"`
	} `json:"quote"`
}

type rowBody struct {
	Text  string `json:"text"`
	Emoji string `json:"emoji"`
}

// errCode is a validation failure carrying the allow-listed result code.
type errCode string

func (e errCode) Error() string { return string(e) }

// parse validates a claimed row. Only class A, B, E and G can be sent: class C is
// never approved and no row can hold it, but a row that says so is refused here
// too (AC6). The chat must be a 1:1 or group chat; status, broadcast and
// newsletter JIDs are refused, as is the owner's own chat unless the row was
// approved through approve_with_owner_words (BUI-28 r11b, Security Reviewer ruling b;
// outbox_claim enforces the same rule in SQL, migration 062).
func (d *Dispatcher) parse(row store.OutboxClaimRow) (plan, error) {
	switch row.RiskClass {
	case "A", "B", "E", "G":
	default:
		return plan{}, errCode("policy_blocked")
	}
	if row.Kind != "message" && row.Kind != "reply" && row.Kind != "reaction" {
		return plan{}, errCode("policy_blocked")
	}
	var t rowTarget
	var b rowBody
	if json.Unmarshal(row.Target, &t) != nil || json.Unmarshal(row.Payload, &b) != nil {
		return plan{}, errCode("render_failed")
	}
	jid, err := types.ParseJID(t.ChatJID)
	if err != nil || jid.User == "" || jid.Device != 0 {
		return plan{}, errCode("invalid_recipient")
	}
	switch jid.Server {
	case types.DefaultUserServer, types.HiddenUserServer:
		if t.IsGroup {
			return plan{}, errCode("invalid_recipient")
		}
	case types.GroupServer:
		if !t.IsGroup {
			return plan{}, errCode("invalid_recipient")
		}
	default:
		return plan{}, errCode("invalid_recipient")
	}
	if jid.Server != types.GroupServer && d.isSelfUser(jid.User) && !row.OwnerWords() {
		return plan{}, errCode("policy_blocked")
	}
	p := plan{kind: row.Kind, chat: jid, chatStr: jid.String(), isGroup: t.IsGroup}
	if t.Quote != nil {
		p.quoteID, p.quoteMe, p.quoteTxt = t.Quote.MessageID, t.Quote.FromMe, t.Quote.Text
		if t.Quote.SenderJID != "" {
			s, err := types.ParseJID(t.Quote.SenderJID)
			if err != nil {
				return plan{}, errCode("invalid_recipient")
			}
			p.quoteSnd = s
		}
	}
	switch row.Kind {
	case "message":
		if err := checkText(b.Text); err != nil {
			return plan{}, err
		}
		p.text = b.Text
	case "reply":
		if err := checkText(b.Text); err != nil {
			return plan{}, err
		}
		if !validID(p.quoteID) || (p.isGroup && p.quoteSnd.IsEmpty()) {
			return plan{}, errCode("render_failed")
		}
		p.text = b.Text
	case "reaction":
		if !validID(p.quoteID) || (p.isGroup && !p.quoteMe && p.quoteSnd.IsEmpty()) || !validEmoji(b.Emoji) {
			return plan{}, errCode("render_failed")
		}
		p.emoji = b.Emoji
	}
	return p, nil
}

func validID(id string) bool {
	if len(id) < 4 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if r < '!' || r > '~' {
			return false
		}
	}
	return true
}

func validEmoji(s string) bool {
	if s == "" || len(s) > 32 || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || isBidi(r) {
			return false
		}
	}
	return true
}

func isBidi(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x200E, r == 0x200F, r == 0x061C:
		return true
	}
	return false
}

// checkText refuses an empty or oversize body and any control or bidi character
// other than a newline or tab. Nothing is stripped: the body sent is the body
// that was hashed and approved.
func checkText(s string) error {
	if strings.TrimSpace(s) == "" || !utf8.ValidString(s) {
		return errCode("render_failed")
	}
	if utf8.RuneCountInString(s) > MaxTextRunes {
		return errCode("message_too_large")
	}
	for _, r := range s {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || isBidi(r) {
			return errCode("render_failed")
		}
	}
	return nil
}

// build renders the protobuf for a plan.
func (d *Dispatcher) build(p plan) *waE2E.Message {
	switch p.kind {
	case "reaction":
		key := &waCommon.MessageKey{RemoteJID: proto.String(p.chatStr), FromMe: proto.Bool(p.quoteMe), ID: proto.String(p.quoteID)}
		if p.isGroup && !p.quoteMe {
			key.Participant = proto.String(p.quoteSnd.String())
		}
		return &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
			Key: key, Text: proto.String(p.emoji), SenderTimestampMS: proto.Int64(d.now().UnixMilli()),
		}}
	case "reply":
		part := p.quoteSnd
		if part.IsEmpty() {
			part = p.chat
		}
		ci := &waE2E.ContextInfo{StanzaID: proto.String(p.quoteID), Participant: proto.String(part.String())}
		if p.quoteTxt != "" {
			ci.QuotedMessage = &waE2E.Message{Conversation: proto.String(p.quoteTxt)}
		}
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(p.text), ContextInfo: ci}}
	}
	return &waE2E.Message{Conversation: proto.String(p.text)}
}

func (d *Dispatcher) send(ctx context.Context, c Client, row store.OutboxClaimRow, mid string) (Result, error) {
	if row.ProviderID != mid {
		return d.fail(ctx, row, "send_failed")
	}
	p, err := d.parse(row)
	if err != nil {
		var ec errCode
		if errors.As(err, &ec) {
			return d.fail(ctx, row, string(ec))
		}
		return d.fail(ctx, row, "render_failed")
	}
	// Round 84 / t422u (migration 046): the test-window allowlist, checked here as well as in
	// outbox_claim. Only a 1:1 message or reply to an exact allowlisted JID/LID passes; a group,
	// the owner's own chat, a reaction or a lookup error is refused before any network call.
	if !testwindow.WhatsApp(ctx, d.DB, p.kind, p.isGroup, d.isSelfUser(p.chat.User), p.chatStr) {
		return d.fail(ctx, row, testwindow.CodeNotAllowlisted)
	}
	// An identical folded body (24+ chars) to the same chat within the dedupe
	// window (duplicate_body) or to a 3rd distinct chat within 24 h
	// (broadcast_body) is refused before any network call (not a send failure:
	// it does not count toward the trip).
	if refused, err := d.DB.WhatsAppRefuseDuplicate(ctx, row.ID); err != nil {
		return d.fail(ctx, row, "send_failed")
	} else if refused {
		slog.Warn("whatsapp send refused", "code", "duplicate_or_broadcast_body")
		return Result{Code: CodeFailed, ID: row.ID}, nil
	}

	// Human-like path (v2.1 section 3.3). Every call here is best effort: a failure
	// is logged by code and the send continues; none of them is a provider send.
	d.Announce(ctx)
	if p.kind == "reply" {
		sender := p.quoteSnd
		if sender.IsEmpty() {
			sender = p.chat
		}
		if err := c.MarkRead(ctx, []types.MessageID{types.MessageID(p.quoteID)}, d.now(), p.chat, sender); err != nil {
			slog.Warn("whatsapp mark read failed")
		}
	}
	typed := p.kind != "reaction"
	if typed {
		if err := c.SendChatPresence(ctx, p.chat, types.ChatPresenceComposing, types.ChatPresenceMediaText); err != nil {
			slog.Warn("whatsapp composing failed")
		}
	}
	n := utf8.RuneCountInString(p.text)
	waited := d.sleep(ctx, Delay(n, d.rnd()))
	if typed {
		pc, cancel := finishCtx(ctx)
		if err := c.SendChatPresence(pc, p.chat, types.ChatPresencePaused, types.ChatPresenceMediaText); err != nil {
			slog.Warn("whatsapp paused failed")
		}
		cancel()
	}
	if !waited {
		return d.fail(ctx, row, "send_failed") // shutting down: nothing was sent
	}

	// The last gate before the provider call.
	if d.halted.Load() {
		return d.fail(ctx, row, "channel_disabled")
	}
	on, err := d.DB.ControlEnabled(ctx, Channel)
	if err != nil || !on {
		return d.fail(ctx, row, "channel_disabled")
	}
	if ctx.Err() != nil {
		return d.fail(ctx, row, "send_failed")
	}
	// Fresh row-locked re-read of the claimed row immediately before the provider call (BUI-29; lock released when the check returns).
	state, err := d.DB.OutboxDispatchCheck(ctx, row.ID)
	if err != nil {
		res, _ := d.fail(ctx, row, "send_failed")
		return res, fmt.Errorf("dispatch check: %w", err)
	}
	if state != "sending" {
		if state == "" {
			state = "empty"
		}
		code := "dispatch_recheck_" + state
		slog.Warn("whatsapp send aborted", "code", code)
		return Result{Code: code, ID: row.ID}, nil
	}
	d.fault(PointBeforeSend)

	// The provider call. Exactly one attempt, with the write-ahead id read from the
	// claimed row.
	resp, err := c.SendMessage(ctx, p.chat, d.build(p), whatsmeow.SendRequestExtra{ID: types.MessageID(row.ProviderID)})
	if err != nil {
		return d.outcome(ctx, row, err)
	}
	d.fault(PointAfterSend)
	fc, cancel := finishCtx(ctx)
	defer cancel()
	// The chat recorded is the one the row was addressed to, never resp.Chat: an
	// echo under the LID form must land under this chat (FF-DD-WA-3).
	if err := d.DB.MarkSent(fc, row.ID, p.chatStr); err != nil {
		return Result{ID: row.ID}, fmt.Errorf("mark sent: %w", err)
	}
	d.fault(PointAfterMark)
	d.landOwn(fc, row.ProviderID, p, resp.Timestamp)
	return Result{Code: CodeSent, ID: row.ID}, nil
}

// outcome maps a send error to a state. A definite local refusal is failed;
// anything that may have reached the server is unknown and never retried.
func (d *Dispatcher) outcome(ctx context.Context, row store.OutboxClaimRow, err error) (Result, error) {
	fc, cancel := finishCtx(ctx)
	defer cancel()
	switch {
	case errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn), errors.Is(err, whatsmeow.ErrClientIsNil):
		return d.fail(ctx, row, "not_connected")
	case errors.Is(err, whatsmeow.ErrRecipientNotOnWhatsApp):
		return d.fail(ctx, row, "not_on_whatsapp")
	case errors.Is(err, whatsmeow.ErrBroadcastListUnsupported), errors.Is(err, whatsmeow.ErrUnknownServer), errors.Is(err, whatsmeow.ErrRecipientADJID):
		return d.fail(ctx, row, "invalid_recipient")
	case errors.Is(err, whatsmeow.ErrNoPermissionInGroup), errors.Is(err, whatsmeow.ErrNotInGroup):
		return d.fail(ctx, row, "provider_refused")
	}
	code := "provider_error"
	switch {
	case errors.Is(err, whatsmeow.ErrMessageTimedOut), errors.Is(err, whatsmeow.ErrIQTimedOut):
		code = "ack_timeout"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		code = "timeout"
	}
	if merr := d.DB.MarkUnknown(fc, row.ID, code); merr != nil {
		return Result{ID: row.ID}, fmt.Errorf("mark unknown: %w", merr)
	}
	slog.Warn("whatsapp send outcome unknown", "code", code)
	return Result{Code: CodeUnknown, ID: row.ID}, nil
}

// landOwn lands the dispatcher's own copy of a sent message and links it. It is
// best effort and idempotent: the echo coming back through the bridge lands the
// same row under the same key and hash, and whichever is second is a no-op.
func (d *Dispatcher) landOwn(ctx context.Context, providerID string, p plan, ts time.Time) {
	if d.Land == nil {
		return
	}
	if ts.IsZero() {
		ts = d.now()
	}
	msg := payload.WhatsApp{
		ChatJID: p.chatStr, MessageID: providerID, Timestamp: ts.UTC(), Text: p.text, FromMe: true, IsGroup: p.isGroup,
	}
	if me := d.selfJID(); !me.IsEmpty() {
		msg.SenderJID = me.String()
	}
	switch p.kind {
	case "reaction":
		msg.ReactionTargetID, msg.ReactionEmoji = p.quoteID, p.emoji
	case "reply":
		msg.QuotedID = p.quoteID
		if !p.quoteSnd.IsEmpty() {
			msg.QuotedSenderJID = p.quoteSnd.String()
		}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	res, err := d.Land.LandIfAbsent(ctx, "whatsapp", msg.SourceID(), raw, msg.OutboxHash(p.chatStr), ts, store.PriorityLive)
	if err != nil {
		slog.Warn("whatsapp own copy not landed")
		return
	}
	if _, err := d.Land.OutboxLinkRaw(ctx, providerID, res.ID.String(), p.chatStr, "write_ahead"); err != nil {
		slog.Warn("whatsapp own copy not linked")
	}
}

// Reconcile is the crash-recovery pass. It expires stale drafts, turns rows whose
// lease ran out into unknown (never retried), and settles from evidence: a row
// still sending or unknown whose echo already linked a raw item was delivered, so
// it becomes sent. A row with no echo stays unknown (an alert-worthy state the
// owner resolves); nothing is ever resent (FF-DD-WA-5).
func (d *Dispatcher) Reconcile(ctx context.Context) (resolved int, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, err := d.DB.ExpireDue(ctx); err != nil {
		return 0, fmt.Errorf("expire: %w", err)
	}
	if _, err := d.DB.ReapStale(ctx); err != nil {
		return 0, fmt.Errorf("reap: %w", err)
	}
	rows, err := d.DB.WhatsAppReconcileList(ctx, 20)
	if err != nil {
		return 0, fmt.Errorf("reconcile list: %w", err)
	}
	for _, r := range rows {
		switch r.State {
		case "sending":
			if err := d.DB.MarkSent(ctx, r.ID, ""); err != nil {
				return resolved, fmt.Errorf("resolve: %w", err)
			}
		case "unknown":
			if err := d.DB.ResolveUnknownSent(ctx, r.ID, "echo", "dispatcher"); err != nil {
				return resolved, fmt.Errorf("resolve: %w", err)
			}
		default:
			continue
		}
		resolved++
	}
	return resolved, nil
}

// Loop polls for an approved row and reconciles, until ctx ends. After a send it
// pauses 30 to 60 seconds, so two sends are never back to back (the SQL caps are
// the hard limit; this is the human pacing).
func (d *Dispatcher) Loop(ctx context.Context, poll, reconcile time.Duration) {
	if poll <= 0 {
		poll = 15 * time.Second
	}
	if reconcile <= 0 {
		reconcile = time.Minute
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	recon := time.NewTicker(reconcile)
	defer recon.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-recon.C:
			if _, err := d.Reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("whatsapp reconcile failed")
			}
		case <-tick.C:
			// MS-05: the owner's own user parts, then any approval previews. Both are
			// inert while the control row is disabled; there are no quiet hours.
			if err := d.recordSelf(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("whatsapp record self failed")
			}
			if _, err := d.PreviewOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("whatsapp preview failed")
			}
			res, err := d.RunOnce(ctx)
			if err == nil && res.Code != "" && res.Code != "none" && res.Code != CodeDisabled && res.Code != CodeNotConnected {
				slog.Info("whatsapp dispatch", "code", res.Code)
			}
			switch {
			case err != nil && !errors.Is(err, context.Canceled):
				slog.Warn("whatsapp dispatch failed")
			case res.Code == CodeSent || res.Code == CodeUnknown:
				if !d.sleep(ctx, time.Duration(30+30*d.rnd())*time.Second) {
					return
				}
			}
		}
	}
}
