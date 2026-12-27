package commands

import (
	"sync"
	"time"
)

// ifaceCacheTTL bounds how long a rendered interface resolution is reused.
// Combined with the small capacity this keeps memory dereferenced to a
// handful of string-only method tables.
const ifaceCacheTTL = 5 * time.Minute

// ifaceLRU is a small in-memory LRU cache for rendered interface metadata.
// It avoids repeated calls to packages.Load (which invokes the Go toolchain
// and takes several seconds) when the same interface is resolved multiple
// times within a single MCP server session.
//
// Entries hold only rendered method metadata and package strings — never
// *types.Package/*types.Interface graphs — and expire after ifaceCacheTTL.
type ifaceLRU struct {
	mu    sync.Mutex
	cap   int
	ttl   time.Duration
	keys  []string
	items map[string]ifaceCacheEntry
}

type ifaceCacheEntry struct {
	value   resolvedIface
	expires time.Time
}

func newIfaceLRU(cap int) *ifaceLRU {
	if cap < 1 {
		cap = 1
	}
	return &ifaceLRU{
		cap:   cap,
		ttl:   ifaceCacheTTL,
		keys:  make([]string, 0, cap),
		items: make(map[string]ifaceCacheEntry, cap),
	}
}

// get returns the cached value and true if found and unexpired, promoting it
// to most-recent.
func (c *ifaceLRU) get(key string) (resolvedIface, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.items[key]
	if !ok {
		return resolvedIface{}, false
	}
	if c.ttl > 0 && !entry.expires.IsZero() && time.Now().After(entry.expires) {
		delete(c.items, key)
		for i, k := range c.keys {
			if k == key {
				c.keys = append(c.keys[:i], c.keys[i+1:]...)
				break
			}
		}
		return resolvedIface{}, false
	}
	c.promote(key)
	return entry.value, true
}

// set stores a value, evicting the least-recently-used entry if at capacity.
func (c *ifaceLRU) set(key string, v resolvedIface) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expires := time.Time{}
	if c.ttl > 0 {
		expires = time.Now().Add(c.ttl)
	}
	if _, ok := c.items[key]; ok {
		c.promote(key)
		c.items[key] = ifaceCacheEntry{value: v, expires: expires}
		return
	}
	if len(c.keys) >= c.cap {
		evict := c.keys[0]
		c.keys = c.keys[1:]
		delete(c.items, evict)
	}
	c.keys = append(c.keys, key)
	c.items[key] = ifaceCacheEntry{value: v, expires: expires}
}

// clear drops every cached entry (called after source writes).
func (c *ifaceLRU) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys = c.keys[:0]
	c.items = make(map[string]ifaceCacheEntry, c.cap)
}

// promote moves key to the end of the keys slice (most-recently-used position).
// Must be called with c.mu held.
func (c *ifaceLRU) promote(key string) {
	for i, k := range c.keys {
		if k == key {
			c.keys = append(c.keys[:i], c.keys[i+1:]...)
			c.keys = append(c.keys, key)
			return
		}
	}
}
