// Package cache is a sharded in-memory TTL cache adapted from
// github.com/patrickmn/go-cache (MIT License).
//
// Original copyright:
//
//	Copyright (c) 2012-2019 Patrick Mylund Nielsen and the go-cache contributors
//
// Reference-solution internals: the single global RWMutex and full-map
// janitor from the initial workspace are replaced by 32 independently locked
// shards, per-shard expiry heaps, lazy removal of expired entries on read
// paths, and an atomic eviction counter. See LICENSE and NOTICE at the
// repository root.
package cache

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sessionstore/internal/clock"
)

const numShards = 32

// Entry is the external view of a cached session.
type Entry struct {
	ID        string
	Value     json.RawMessage
	ExpiresAt time.Time
	ExpStr    string
}

type entry struct {
	Value     json.RawMessage
	ExpiresAt time.Time
	ExpStr    string
	version   uint64
}

type heapItem struct {
	expiresAt time.Time
	id        string
	version   uint64
}

type expHeap []heapItem

func (h *expHeap) push(it heapItem) {
	*h = append(*h, it)
	i := len(*h) - 1
	for i > 0 {
		p := (i - 1) / 2
		if !(*h)[i].expiresAt.Before((*h)[p].expiresAt) {
			break
		}
		(*h)[i], (*h)[p] = (*h)[p], (*h)[i]
		i = p
	}
}

func (h *expHeap) siftDown(i int) {
	n := len(*h)
	for {
		l := 2*i + 1
		if l >= n {
			return
		}
		m := l
		if r := l + 1; r < n && (*h)[r].expiresAt.Before((*h)[l].expiresAt) {
			m = r
		}
		if !(*h)[m].expiresAt.Before((*h)[i].expiresAt) {
			return
		}
		(*h)[i], (*h)[m] = (*h)[m], (*h)[i]
		i = m
	}
}

func (h *expHeap) pop() heapItem {
	old := *h
	top := old[0]
	n := len(old) - 1
	old[0] = old[n]
	*h = old[:n]
	if n > 0 {
		h.siftDown(0)
	}
	return top
}

func (h *expHeap) init() {
	for i := len(*h)/2 - 1; i >= 0; i-- {
		h.siftDown(i)
	}
}

type shard struct {
	mu      sync.RWMutex
	items   map[string]*entry
	exp     expHeap
	version uint64
}

func (s *shard) compact() {
	h := make(expHeap, 0, len(s.items))
	for id, e := range s.items {
		if !e.ExpiresAt.IsZero() {
			h = append(h, heapItem{expiresAt: e.ExpiresAt, id: id, version: e.version})
		}
	}
	h.init()
	s.exp = h
}

// Cache is a sharded TTL cache with per-shard expiry heaps.
type Cache struct {
	clock     clock.Clock
	shards    [numShards]shard
	evictions atomic.Int64
}

// New returns an empty cache using clk for all expiration decisions.
func New(clk clock.Clock) *Cache {
	c := &Cache{clock: clk}
	for i := range c.shards {
		c.shards[i].items = make(map[string]*entry)
		c.shards[i].exp = make(expHeap, 0, 16)
	}
	return c
}

func shardIndex(id string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return int(h & (numShards - 1))
}

func expired(exp, now time.Time) bool {
	return !exp.IsZero() && !now.Before(exp)
}

// Get returns the live entry for id. Expired entries are removed lazily.
func (c *Cache) Get(id string, now time.Time) (Entry, bool) {
	s := &c.shards[shardIndex(id)]
	s.mu.RLock()
	e, ok := s.items[id]
	if !ok {
		s.mu.RUnlock()
		return Entry{}, false
	}
	if expired(e.ExpiresAt, now) {
		s.mu.RUnlock()
		s.mu.Lock()
		e2, ok2 := s.items[id]
		if !ok2 {
			s.mu.Unlock()
			return Entry{}, false
		}
		if expired(e2.ExpiresAt, now) {
			delete(s.items, id)
			c.evictions.Add(1)
			s.mu.Unlock()
			return Entry{}, false
		}
		out := Entry{ID: id, Value: e2.Value, ExpiresAt: e2.ExpiresAt, ExpStr: e2.ExpStr}
		s.mu.Unlock()
		return out, true
	}
	out := Entry{ID: id, Value: e.Value, ExpiresAt: e.ExpiresAt, ExpStr: e.ExpStr}
	s.mu.RUnlock()
	return out, true
}

// Put inserts or overwrites an entry.
func (c *Cache) Put(e Entry) {
	s := &c.shards[shardIndex(e.ID)]
	s.mu.Lock()
	s.version++
	ver := s.version
	s.items[e.ID] = &entry{Value: e.Value, ExpiresAt: e.ExpiresAt, ExpStr: e.ExpStr, version: ver}
	if !e.ExpiresAt.IsZero() {
		s.exp.push(heapItem{expiresAt: e.ExpiresAt, id: e.ID, version: ver})
	}
	if len(s.exp) > 2*len(s.items)+64 {
		s.compact()
	}
	s.mu.Unlock()
}

// Delete removes id and reports whether it was present.
func (c *Cache) Delete(id string) bool {
	s := &c.shards[shardIndex(id)]
	s.mu.Lock()
	_, ok := s.items[id]
	if ok {
		delete(s.items, id)
		if len(s.exp) > 2*len(s.items)+64 {
			s.compact()
		}
	}
	s.mu.Unlock()
	return ok
}

// Touch updates the expiration of a live entry. Expired entries are removed
// lazily and reported as missing.
func (c *Cache) Touch(id string, now, expiresAt time.Time, expStr string) (Entry, bool) {
	s := &c.shards[shardIndex(id)]
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[id]
	if !ok {
		return Entry{}, false
	}
	if expired(e.ExpiresAt, now) {
		delete(s.items, id)
		c.evictions.Add(1)
		return Entry{}, false
	}
	s.version++
	e.ExpiresAt = expiresAt
	e.ExpStr = expStr
	e.version = s.version
	if !expiresAt.IsZero() {
		s.exp.push(heapItem{expiresAt: expiresAt, id: id, version: s.version})
	}
	if len(s.exp) > 2*len(s.items)+64 {
		s.compact()
	}
	return Entry{ID: id, Value: e.Value, ExpiresAt: e.ExpiresAt, ExpStr: e.ExpStr}, true
}

// Sweep removes expired entries shard by shard and returns how many were
// removed. Only one shard lock is held at a time.
func (c *Cache) Sweep(now time.Time) int {
	removed := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		n := 0
		for len(s.exp) > 0 {
			top := s.exp[0]
			if top.expiresAt.After(now) {
				break
			}
			s.exp.pop()
			e, ok := s.items[top.id]
			if !ok || e.version != top.version {
				continue
			}
			if e.ExpiresAt.After(now) {
				continue
			}
			delete(s.items, top.id)
			n++
		}
		if len(s.exp) > 2*len(s.items)+64 {
			s.compact()
		}
		s.mu.Unlock()
		removed += n
	}
	if removed > 0 {
		c.evictions.Add(int64(removed))
	}
	return removed
}

// Snapshot collects live entries matching prefix without holding more than
// one shard lock at a time.
func (c *Cache) Snapshot(prefix string, now time.Time) []Entry {
	out := make([]Entry, 0, 64)
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.RLock()
		for id, e := range s.items {
			if expired(e.ExpiresAt, now) {
				continue
			}
			if prefix != "" && !strings.HasPrefix(id, prefix) {
				continue
			}
			out = append(out, Entry{ID: id, Value: e.Value, ExpiresAt: e.ExpiresAt, ExpStr: e.ExpStr})
		}
		s.mu.RUnlock()
	}
	return out
}

// Counts returns the number of live and stale entries without scanning every
// entry: it only inspects the top of each shard's expiry heap.
func (c *Cache) Counts(now time.Time) (live int, stale int) {
	total := 0
	staleTotal := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		var popped []heapItem
		for len(s.exp) > 0 {
			top := s.exp[0]
			if top.expiresAt.After(now) {
				break
			}
			s.exp.pop()
			e, ok := s.items[top.id]
			if !ok || e.version != top.version {
				continue
			}
			if e.ExpiresAt.After(now) {
				continue
			}
			popped = append(popped, top)
			staleTotal++
		}
		for _, it := range popped {
			s.exp.push(it)
		}
		total += len(s.items)
		s.mu.Unlock()
	}
	live = total - staleTotal
	if live < 0 {
		live = 0
	}
	return live, staleTotal
}

// Evictions returns the cumulative number of expired entries removed.
func (c *Cache) Evictions() int64 { return c.evictions.Load() }
