package gcpsecret

import (
	"context"
	"errors"
	"sync"
	"time"
)

// RefreshInterval is the least time between two reads of the same secret
// after the first. It bounds how often a failing login can cause a re-read.
const RefreshInterval = 15 * time.Minute

// ErrRefreshTooSoon is returned by Refresh when the secret was read less than
// RefreshInterval ago. The caller keeps using the cached value.
var ErrRefreshTooSoon = errors.New("secret was refreshed recently")

// Cache holds secret payloads in process memory only. Nothing is written to
// disk, an environment file, or a log. A secret is read once, on first use
// (so once per process start), and again only through Refresh after an
// authentication failure, at most once per RefreshInterval.
type Cache struct {
	fetch func(context.Context, string) ([]byte, error)
	now   func() time.Time
	every time.Duration

	mu      sync.Mutex
	entries map[string]entry
}

type entry struct {
	value []byte
	at    time.Time
}

// NewCache returns a cache over fetch. A nil fetch uses Fetch.
func NewCache(fetch func(context.Context, string) ([]byte, error)) *Cache {
	if fetch == nil {
		fetch = Fetch
	}
	return &Cache{fetch: fetch, now: time.Now, every: RefreshInterval, entries: map[string]entry{}}
}

// Default is the process-wide cache used by the worker.
var Default = NewCache(nil)

// Get returns the cached value, reading the secret on first use.
func (c *Cache) Get(ctx context.Context, resource string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[resource]; ok {
		return append([]byte(nil), e.value...), nil
	}
	return c.load(ctx, resource)
}

// Refresh re-reads the secret after an authentication failure. Inside
// RefreshInterval of the last read it returns ErrRefreshTooSoon and leaves
// the cached value alone, so a wrong password cannot become a read loop.
func (c *Cache) Refresh(ctx context.Context, resource string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[resource]; ok && c.now().Sub(e.at) < c.every {
		return append([]byte(nil), e.value...), ErrRefreshTooSoon
	}
	return c.load(ctx, resource)
}

// c.mu is held.
func (c *Cache) load(ctx context.Context, resource string) ([]byte, error) {
	v, err := c.fetch(ctx, resource)
	if err != nil {
		return nil, err
	}
	c.entries[resource] = entry{value: append([]byte(nil), v...), at: c.now()}
	return v, nil
}
