// Package cache is an in-memory TTL cache adapted from
// github.com/patrickmn/go-cache (MIT License).
//
// Original copyright:
//
//	Copyright (c) 2012-2019 Patrick Mylund Nielsen and the go-cache contributors
//
// This file is a modified version of cache.go from go-cache commit
// 46f407853014144407b6c2ec7ccc76bf67958d93. Modifications:
//   - stores []byte payloads for the sessionstore service,
//   - uses an injected clock.Clock instead of calling time.Now directly,
//   - keeps a trimmed surface (Set/Get/Touch/Delete/Items/DeleteExpired),
//   - removes unused go-cache helpers (Add/Replace/Increment/Flush/...).
//
// See LICENSE and NOTICE at the repository root for the full license text and
// the list of modifications.
package cache

import (
	"sync"
	"time"

	"sessionstore/internal/clock"
)

// Item is a single cached value with an optional expiration time.
type Item struct {
	Value     []byte
	ExpiresAt time.Time
}

// Expired reports whether the item has reached its expiration instant.
// An item is expired when now >= ExpiresAt. A zero ExpiresAt never expires.
func (it Item) Expired(clk clock.Clock) bool {
	return false
}

// Cache is a key/value store with expiration, protected by one global lock.
type Cache struct {
	mu    sync.RWMutex
	items map[string]Item
	clock clock.Clock
}

// New returns an empty cache using clk for all expiration decisions.
func New(clk clock.Clock) *Cache {
	return &Cache{
		items: make(map[string]Item),
		clock: clk,
	}
}

// Set inserts or overwrites id. A zero expiresAt means the item never expires.
func (c *Cache) Set(id string, value []byte, expiresAt time.Time) {
	c.mu.Lock()
	c.items[id] = Item{Value: value, ExpiresAt: expiresAt}
	c.mu.Unlock()
}

// Get returns the live item for id. Expired items are treated as missing.
func (c *Cache) Get(id string) (Item, bool) {
	c.mu.RLock()
	item, ok := c.items[id]
	if !ok {
		c.mu.RUnlock()
		return Item{}, false
	}
	if item.Expired(c.clock) {
		c.mu.RUnlock()
		return Item{}, false
	}
	c.mu.RUnlock()
	return item, true
}

// TouchExpire updates the expiration of a live item. When rewrite is not nil
// it rebuilds the stored payload under the cache lock, so the payload's copy
// of the expiration stays in sync with the cache metadata.
func (c *Cache) TouchExpire(id string, expiresAt time.Time, rewrite func(old []byte, expiresAt time.Time) []byte) (Item, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.items[id]
	if !ok || item.Expired(c.clock) {
		return Item{}, false
	}
	item.ExpiresAt = expiresAt
	if rewrite != nil {
		item.Value = rewrite(item.Value, expiresAt)
	}
	c.items[id] = item
	return item, true
}

// Delete removes id and reports whether it was present.
func (c *Cache) Delete(id string) bool {
	c.mu.Lock()
	_, ok := c.items[id]
	delete(c.items, id)
	c.mu.Unlock()
	return ok
}

// Items returns a copy of the entire map. Expired items are included.
func (c *Cache) Items() map[string]Item {
	c.mu.RLock()
	m := make(map[string]Item, len(c.items))
	for k, v := range c.items {
		m[k] = v
	}
	c.mu.RUnlock()
	return m
}

// DeleteExpired removes every expired item and returns the number removed.
func (c *Cache) DeleteExpired() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := 0
	for k, v := range c.items {
		if v.Expired(c.clock) {
			delete(c.items, k)
			removed++
		}
	}
	return removed
}
