package bridge

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// Chat titles (SA-14.11 c). A chat name is untrusted data written by other
// people: it is stored in payload.WhatsApp.ChatName and documents.title as
// data only. It is never logged, never used as a format string and never
// templated into a prompt.

// ContactLookup is the part of the local whatsmeow contacts store the
// resolver reads (client.Store.Contacts). It is the session database on the
// persistent disk: no network.
type ContactLookup interface {
	GetContact(ctx context.Context, user types.JID) (types.ContactInfo, error)
}

// LIDLookup maps a LID chat to its phone JID in the local store
// (client.Store.LIDs), so a contact saved under the phone JID is found.
type LIDLookup interface {
	GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error)
}

// GroupInfoFetcher is the one network call the resolver may make
// (*whatsmeow.Client). It is used only by Resolve, on a cache miss for a
// group, at most once per MinInterval. LocalName never calls it.
type GroupInfoFetcher interface {
	GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error)
}

const (
	// DefaultTitleTTL is how long a fetched group name is trusted before
	// GetGroupInfo may be asked again.
	DefaultTitleTTL = 24 * time.Hour
	// DefaultFetchInterval bounds GetGroupInfo to one call per second.
	DefaultFetchInterval = time.Second
	// DefaultMissTTL is how long a failed or empty GetGroupInfo answer is
	// remembered, so one broken group is not asked about on every message.
	DefaultMissTTL = time.Hour
)

type titleEntry struct {
	name    string
	expires time.Time
}

// ChatNames resolves chat titles. One value is shared by the bridge (which
// sets the local stores and the fetcher when it connects, and feeds it names
// from history sync and group events) and the processor task's title
// backfill (which reads LocalName only). It is safe for concurrent use.
type ChatNames struct {
	TTL         time.Duration
	MissTTL     time.Duration
	MinInterval time.Duration
	Now         func() time.Time

	mu       sync.Mutex
	contacts ContactLookup
	lids     LIDLookup
	fetcher  GroupInfoFetcher
	cache    map[types.JID]titleEntry
	next     time.Time // earliest time of the next GetGroupInfo call
	ready    chan struct{}
	isReady  bool
}

// NewChatNames returns a resolver with the default TTLs and rate.
func NewChatNames() *ChatNames {
	return &ChatNames{ready: make(chan struct{})}
}

func (c *ChatNames) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *ChatNames) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return DefaultTitleTTL
}

func (c *ChatNames) missTTL() time.Duration {
	if c.MissTTL > 0 {
		return c.MissTTL
	}
	return DefaultMissTTL
}

func (c *ChatNames) interval() time.Duration {
	if c.MinInterval > 0 {
		return c.MinInterval
	}
	return DefaultFetchInterval
}

func (c *ChatNames) init() {
	if c.cache == nil {
		c.cache = make(map[types.JID]titleEntry)
	}
	if c.ready == nil {
		c.ready = make(chan struct{})
	}
}

// Attach sets the local stores and the group fetcher. The bridge calls it
// once the session is open; the first call closes Ready. Any argument may be
// nil (then that lookup is skipped).
func (c *ChatNames) Attach(contacts ContactLookup, lids LIDLookup, fetcher GroupInfoFetcher) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()
	c.contacts, c.lids, c.fetcher = contacts, lids, fetcher
	if !c.isReady {
		c.isReady = true
		close(c.ready)
	}
}

// Ready is closed once the bridge has attached the local store.
func (c *ChatNames) Ready() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()
	return c.ready
}

// Remember records a name learned without a network call (history sync,
// a group-info event, a joined-group event). An empty name is ignored.
func (c *ChatNames) Remember(chat types.JID, name string) {
	if c == nil {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" || chat.IsEmpty() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()
	c.cache[chat.ToNonAD()] = titleEntry{name: name, expires: c.now().Add(c.ttl())}
}

// LocalName returns the title from local data only: the in-memory cache
// (history sync, group events, earlier fetches) and, for a person, the
// whatsmeow contacts store. It never calls GetGroupInfo, so the backfill can
// use it freely.
func (c *ChatNames) LocalName(ctx context.Context, chat types.JID) (string, bool) {
	if c == nil || chat.IsEmpty() {
		return "", false
	}
	chat = chat.ToNonAD()
	c.mu.Lock()
	c.init()
	e, hit := c.cache[chat]
	contacts, lids := c.contacts, c.lids
	now := c.now()
	c.mu.Unlock()
	if hit && now.Before(e.expires) && e.name != "" {
		return e.name, true
	}
	if chat.Server == types.GroupServer || contacts == nil {
		return "", false
	}
	if name := contactName(ctx, contacts, chat); name != "" {
		return name, true
	}
	if chat.Server == types.HiddenUserServer && lids != nil {
		if pn, err := lids.GetPNForLID(ctx, chat); err == nil && !pn.IsEmpty() {
			if name := contactName(ctx, contacts, pn); name != "" {
				return name, true
			}
		}
	}
	return "", false
}

// SenderIdentity returns, from local data only, the phone JID a LID sender
// maps to (empty when the sender is not a LID, the mapping is unknown, or the
// result is not a phone JID) and the sender's address-book name (never the
// push name). The processor has no WhatsApp client, so the bridge captures
// these at land time. The results are personal data: never log them.
func (c *ChatNames) SenderIdentity(ctx context.Context, sender types.JID) (pn, name string) {
	if c == nil || sender.IsEmpty() {
		return "", ""
	}
	sender = sender.ToNonAD()
	c.mu.Lock()
	contacts, lids := c.contacts, c.lids
	c.mu.Unlock()
	phone := sender
	if sender.Server == types.HiddenUserServer && lids != nil {
		if got, err := lids.GetPNForLID(ctx, sender); err == nil && got.Server == types.DefaultUserServer {
			pn = got.ToNonAD().String()
			phone = got.ToNonAD()
		}
	}
	if contacts == nil {
		return pn, ""
	}
	for _, j := range []types.JID{sender, phone} {
		if info, err := contacts.GetContact(ctx, j); err == nil && info.Found {
			for _, s := range []string{info.FullName, info.FirstName, info.BusinessName} {
				if s = strings.TrimSpace(s); s != "" {
					return pn, s
				}
			}
		}
	}
	return pn, ""
}

func contactName(ctx context.Context, contacts ContactLookup, jid types.JID) string {
	info, err := contacts.GetContact(ctx, jid)
	if err != nil || !info.Found {
		return ""
	}
	for _, s := range []string{info.FullName, info.FirstName, info.BusinessName, info.PushName} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

// Resolve is LocalName, then, for a group only and only on a miss,
// GetGroupInfo. The call is made at most once per MinInterval across all
// chats; when the token is not available Resolve returns "" at once instead
// of waiting, so the message handler is never held up. A fetched name is
// cached for TTL (at least 24h); a failure or an empty name is cached for
// MissTTL. The backfill must not call Resolve.
func (c *ChatNames) Resolve(ctx context.Context, chat types.JID) string {
	if c == nil || chat.IsEmpty() {
		return ""
	}
	if name, ok := c.LocalName(ctx, chat); ok {
		return name
	}
	chat = chat.ToNonAD()
	if chat.Server != types.GroupServer {
		return ""
	}
	c.mu.Lock()
	c.init()
	now := c.now()
	if e, hit := c.cache[chat]; hit && now.Before(e.expires) {
		// A remembered miss: do not ask again before it expires.
		c.mu.Unlock()
		return e.name
	}
	fetcher := c.fetcher
	if fetcher == nil || now.Before(c.next) {
		c.mu.Unlock()
		return ""
	}
	c.next = now.Add(c.interval())
	c.mu.Unlock()

	info, err := fetcher.GetGroupInfo(ctx, chat)
	name := ""
	if err == nil && info != nil {
		name = strings.TrimSpace(info.Name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if name != "" {
		c.cache[chat] = titleEntry{name: name, expires: c.now().Add(c.ttl())}
	} else {
		c.cache[chat] = titleEntry{expires: c.now().Add(c.missTTL())}
	}
	return name
}
