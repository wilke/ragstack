package identity

import (
	"container/list"
	"context"
	"crypto/sha256"
	"sync"
	"time"
)

// Authenticator verifies a bearer credential. *Verifier and *Cache both do.
type Authenticator interface {
	Authenticate(ctx context.Context, credential string) (Identity, error)
}

// Cache defaults (python/ragstack/identity/cache.py).
const (
	DefaultCacheTTL = 300 * time.Second
	DefaultCacheMax = 10_000
)

// Cache is a short-TTL, bounded LRU in front of an Authenticator: a port of
// python/ragstack/identity/cache.py (CachingIdentityProvider), with the same
// three properties.
//
//   - Only successes are cached. A refusal or an ErrUnavailable is never
//     remembered: the next request asks again.
//   - The key is SHA-256 of the whole credential, never the credential and
//     never a field parsed out of it before verification (a forged token
//     carrying a victim's tokenid lands on its own entry and fails there).
//   - Expiry is checked against the wall clock on every hit, so an entry is
//     never served past min(stored + TTL, the token's own expiry).
//
// Safe for concurrent use. Two concurrent misses for one credential both
// verify (as two Python coroutines would); the second store overwrites the
// first with an equal identity.
type Cache struct {
	inner Authenticator
	ttl   time.Duration
	max   int
	now   func() time.Time

	mu      sync.Mutex
	order   *list.List // front = most recently used
	entries map[[sha256.Size]byte]*list.Element
}

type cacheEntry struct {
	key       [sha256.Size]byte
	goodUntil time.Time
	identity  Identity
}

// NewCache wraps inner. ttl <= 0 disables caching (every call verifies);
// max < 1 is 1; now nil is time.Now.
func NewCache(inner Authenticator, ttl time.Duration, max int, now func() time.Time) *Cache {
	if max < 1 {
		max = 1
	}
	if now == nil {
		now = time.Now
	}
	return &Cache{inner: inner, ttl: ttl, max: max, now: now, order: list.New(),
		entries: map[[sha256.Size]byte]*list.Element{}}
}

func expired(id Identity, now time.Time) bool {
	return id.ExpiresAt != nil && !id.ExpiresAt.After(now)
}

// Authenticate returns the cached identity of credential, or verifies it.
func (c *Cache) Authenticate(ctx context.Context, credential string) (Identity, error) {
	if c.ttl <= 0 {
		return c.inner.Authenticate(ctx, credential)
	}
	key := sha256.Sum256([]byte(credential))
	now := c.now()
	c.mu.Lock()
	if el, ok := c.entries[key]; ok {
		e := el.Value.(*cacheEntry)
		if e.goodUntil.After(now) && !expired(e.identity, now) {
			c.order.MoveToFront(el)
			id := e.identity
			c.mu.Unlock()
			return id, nil
		}
		c.order.Remove(el)
		delete(c.entries, key)
	}
	c.mu.Unlock()

	id, err := c.inner.Authenticate(ctx, credential)
	if err != nil {
		return Identity{}, err
	}
	now = c.now()
	if expired(id, now) {
		// Belt and braces: never cache — or return — something already dead.
		return Identity{}, invalid("credential expired")
	}
	goodUntil := now.Add(c.ttl)
	if id.ExpiresAt != nil && id.ExpiresAt.Before(goodUntil) {
		goodUntil = *id.ExpiresAt
	}
	c.mu.Lock()
	if el, ok := c.entries[key]; ok {
		e := el.Value.(*cacheEntry)
		e.goodUntil, e.identity = goodUntil, id
		c.order.MoveToFront(el)
	} else {
		c.entries[key] = c.order.PushFront(&cacheEntry{key: key, goodUntil: goodUntil, identity: id})
	}
	for len(c.entries) > c.max {
		last := c.order.Back()
		c.order.Remove(last)
		delete(c.entries, last.Value.(*cacheEntry).key)
	}
	c.mu.Unlock()
	return id, nil
}

// Clear drops every entry.
func (c *Cache) Clear() {
	c.mu.Lock()
	c.order.Init()
	clear(c.entries)
	c.mu.Unlock()
}

// Len is the number of entries (tests).
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
