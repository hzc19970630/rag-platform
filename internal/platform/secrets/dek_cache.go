package secrets

import (
	"container/list"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

const (
	defaultDEKTTL   = 60 * time.Second
	maxDEKCacheSize = 256
)

type cachedDEK struct {
	key       string
	dek       []byte
	expiresAt time.Time
}

// dekCache is a strictly O(1) bounded LRU+TTL cache backed by container/list.
// Expired entries are removed from both the map and linked list on access so
// memory stays strictly bounded at maxDEKCacheSize even under constant expiry.
type dekCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]*list.Element
	order   *list.List
}

func newDEKCache(ttl time.Duration) *dekCache {
	if ttl <= 0 {
		ttl = defaultDEKTTL
	}
	return &dekCache{
		ttl:     ttl,
		entries: make(map[string]*list.Element, 32),
		order:   list.New(),
	}
}

func (c *dekCache) get(key string, now time.Time) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*cachedDEK)
	if now.After(entry.expiresAt) {
		clear(entry.dek)
		entry.dek = nil
		c.order.Remove(elem)
		delete(c.entries, key)
		return nil, false
	}
	c.order.MoveToBack(elem)
	out := make([]byte, len(entry.dek))
	copy(out, entry.dek)
	return out, true
}

func (c *dekCache) set(key string, dek []byte, now time.Time) {
	if c == nil || len(dek) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	stored := make([]byte, len(dek))
	copy(stored, dek)
	if elem, exists := c.entries[key]; exists {
		entry := elem.Value.(*cachedDEK)
		clear(entry.dek)
		entry.dek = stored
		entry.expiresAt = now.Add(c.ttl)
		c.order.MoveToBack(elem)
		return
	}
	for len(c.entries) >= maxDEKCacheSize && c.order.Len() > 0 {
		oldest := c.order.Front()
		evicted := oldest.Value.(*cachedDEK)
		clear(evicted.dek)
		evicted.dek = nil
		c.order.Remove(oldest)
		delete(c.entries, evicted.key)
	}
	elem := c.order.PushBack(&cachedDEK{
		key:       key,
		dek:       stored,
		expiresAt: now.Add(c.ttl),
	})
	c.entries[key] = elem
}

func dekCacheKey(profile cryptoagile.Profile, provider, keyID string, wrapped []byte) string {
	return string(profile) + "|" + provider + "|" + keyID + "|" + cryptoagile.DigestHex(profile, wrapped)
}
