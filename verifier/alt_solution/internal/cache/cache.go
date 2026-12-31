// Package cache is an alternative TTL cache implementation for sessionstore.
// It stores entries in a sync.Map for lock-free reads and shards only the
// expiration index: 64 independently locked indexed min-heaps. Overwrites and
// deletes stay O(log n) with no heap garbage, and statistics peek at each
// shard's heap top instead of scanning entries.
package cache

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const numShards = 64

// Entry is the external view of a cached session.
type Entry struct {
	ID        string
	Value     json.RawMessage
	ExpiresAt time.Time
	ExpStr    string
}

type node struct {
	Value     json.RawMessage
	ExpiresAt time.Time
	ExpStr    string
}

type expiryItem struct {
	expiresAt time.Time
	id        string
}

type shard struct {
	mu  sync.Mutex
	exp []expiryItem
	idx map[string]int
}

// Cache stores entries in a sync.Map and tracks expirations in sharded heaps.
type Cache struct {
	entries sync.Map
	shards  [numShards]shard
	total   atomic.Int64
	evicted atomic.Int64
}

// New returns an empty cache.
func New() *Cache {
	c := &Cache{}
	for i := range c.shards {
		c.shards[i].exp = make([]expiryItem, 0, 16)
		c.shards[i].idx = make(map[string]int, 16)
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

func isExpired(exp, now time.Time) bool {
	return !exp.IsZero() && !now.Before(exp)
}

func (s *shard) swap(i, j int) {
	s.exp[i], s.exp[j] = s.exp[j], s.exp[i]
	s.idx[s.exp[i].id] = i
	s.idx[s.exp[j].id] = j
}

func (s *shard) siftUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if !s.exp[i].expiresAt.Before(s.exp[p].expiresAt) {
			break
		}
		s.swap(i, p)
		i = p
	}
}

func (s *shard) siftDown(i int) {
	n := len(s.exp)
	for {
		l := 2*i + 1
		if l >= n {
			return
		}
		m := l
		if r := l + 1; r < n && s.exp[r].expiresAt.Before(s.exp[l].expiresAt) {
			m = r
		}
		if !s.exp[m].expiresAt.Before(s.exp[i].expiresAt) {
			return
		}
		s.swap(i, m)
		i = m
	}
}

func (s *shard) heapPush(id string, exp time.Time) {
	s.exp = append(s.exp, expiryItem{expiresAt: exp, id: id})
	s.idx[id] = len(s.exp) - 1
	s.siftUp(len(s.exp) - 1)
}

func (s *shard) heapRemoveAt(i int) {
	id := s.exp[i].id
	n := len(s.exp) - 1
	if i != n {
		s.swap(i, n)
	}
	s.exp = s.exp[:n]
	delete(s.idx, id)
	if i < n {
		s.siftDown(i)
		s.siftUp(i)
	}
}

func (s *shard) heapPop() expiryItem {
	top := s.exp[0]
	s.heapRemoveAt(0)
	return top
}

func (s *shard) removeIfPresent(id string) {
	if pos, ok := s.idx[id]; ok {
		s.heapRemoveAt(pos)
	}
}

// Get returns the live entry for id, lazily deleting expired entries.
func (c *Cache) Get(id string, now time.Time) (Entry, bool) {
	v, ok := c.entries.Load(id)
	if !ok {
		return Entry{}, false
	}
	n := v.(*node)
	if !isExpired(n.ExpiresAt, now) {
		return Entry{ID: id, Value: n.Value, ExpiresAt: n.ExpiresAt, ExpStr: n.ExpStr}, true
	}
	s := &c.shards[shardIndex(id)]
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok = c.entries.Load(id)
	if !ok {
		return Entry{}, false
	}
	n = v.(*node)
	if isExpired(n.ExpiresAt, now) {
		if c.entries.CompareAndDelete(id, n) {
			c.total.Add(-1)
			c.evicted.Add(1)
			s.removeIfPresent(id)
		}
		return Entry{}, false
	}
	return Entry{ID: id, Value: n.Value, ExpiresAt: n.ExpiresAt, ExpStr: n.ExpStr}, true
}

// Put inserts or overwrites an entry.
func (c *Cache) Put(id string, value json.RawMessage, exp time.Time, expStr string) {
	s := &c.shards[shardIndex(id)]
	s.mu.Lock()
	if v, ok := c.entries.Load(id); ok {
		if old := v.(*node); !old.ExpiresAt.IsZero() {
			s.removeIfPresent(id)
		}
		c.entries.Store(id, &node{Value: value, ExpiresAt: exp, ExpStr: expStr})
	} else {
		c.entries.Store(id, &node{Value: value, ExpiresAt: exp, ExpStr: expStr})
		c.total.Add(1)
	}
	if !exp.IsZero() {
		s.heapPush(id, exp)
	}
	s.mu.Unlock()
}

// Delete removes id and reports whether it was present.
func (c *Cache) Delete(id string) bool {
	s := &c.shards[shardIndex(id)]
	s.mu.Lock()
	v, ok := c.entries.LoadAndDelete(id)
	if ok {
		c.total.Add(-1)
		if n := v.(*node); !n.ExpiresAt.IsZero() {
			s.removeIfPresent(id)
		}
	}
	s.mu.Unlock()
	return ok
}

// Touch updates the expiration of a live entry.
func (c *Cache) Touch(id string, now, exp time.Time, expStr string) (Entry, bool) {
	s := &c.shards[shardIndex(id)]
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := c.entries.Load(id)
	if !ok {
		return Entry{}, false
	}
	n := v.(*node)
	if isExpired(n.ExpiresAt, now) {
		if c.entries.CompareAndDelete(id, n) {
			c.total.Add(-1)
			c.evicted.Add(1)
			s.removeIfPresent(id)
		}
		return Entry{}, false
	}
	if !n.ExpiresAt.IsZero() {
		s.removeIfPresent(id)
	}
	nn := &node{Value: n.Value, ExpiresAt: exp, ExpStr: expStr}
	c.entries.Store(id, nn)
	if !exp.IsZero() {
		s.heapPush(id, exp)
	}
	return Entry{ID: id, Value: nn.Value, ExpiresAt: nn.ExpiresAt, ExpStr: nn.ExpStr}, true
}

// Sweep removes all expired entries from the expiry heaps.
func (c *Cache) Sweep(now time.Time) int {
	removed := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		n := 0
		for len(s.exp) > 0 && !s.exp[0].expiresAt.After(now) {
			top := s.heapPop()
			v, ok := c.entries.Load(top.id)
			if !ok {
				continue
			}
			en := v.(*node)
			if en.ExpiresAt.IsZero() || !en.ExpiresAt.Equal(top.expiresAt) || !isExpired(en.ExpiresAt, now) {
				continue
			}
			if c.entries.CompareAndDelete(top.id, en) {
				c.total.Add(-1)
				n++
			}
		}
		s.mu.Unlock()
		removed += n
	}
	if removed > 0 {
		c.evicted.Add(int64(removed))
	}
	return removed
}

// Snapshot returns live entries matching prefix.
func (c *Cache) Snapshot(prefix string, now time.Time) []Entry {
	out := make([]Entry, 0, 64)
	c.entries.Range(func(k, v any) bool {
		id := k.(string)
		if prefix != "" && !strings.HasPrefix(id, prefix) {
			return true
		}
		n := v.(*node)
		if isExpired(n.ExpiresAt, now) {
			return true
		}
		out = append(out, Entry{ID: id, Value: n.Value, ExpiresAt: n.ExpiresAt, ExpStr: n.ExpStr})
		return true
	})
	return out
}

// Counts returns live and stale entry counts using the expiry heap tops only.
func (c *Cache) Counts(now time.Time) (live int, stale int) {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		var popped []expiryItem
		for len(s.exp) > 0 && !s.exp[0].expiresAt.After(now) {
			top := s.heapPop()
			v, ok := c.entries.Load(top.id)
			if !ok {
				continue
			}
			n := v.(*node)
			if n.ExpiresAt.IsZero() || !n.ExpiresAt.Equal(top.expiresAt) || !isExpired(n.ExpiresAt, now) {
				continue
			}
			popped = append(popped, top)
			stale++
		}
		for _, it := range popped {
			s.heapPush(it.id, it.expiresAt)
		}
		s.mu.Unlock()
	}
	live = int(c.total.Load()) - stale
	if live < 0 {
		live = 0
	}
	return live, stale
}

// Evictions returns the cumulative number of expired entries removed.
func (c *Cache) Evictions() int64 { return c.evicted.Load() }
