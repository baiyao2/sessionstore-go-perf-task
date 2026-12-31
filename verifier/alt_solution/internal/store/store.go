// Package store implements the session storage layer for the alternative
// solution. It keeps structured entries in a sync.Map-backed cache and uses a
// WaitGroup-based single-flight table for concurrent fetch coalescing.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"sessionstore/internal/cache"
	"sessionstore/internal/clock"
)

// Sentinel errors returned by Store methods.
var (
	ErrNotFound        = errors.New("not_found")
	ErrInvalidID       = errors.New("invalid_id")
	ErrInvalidTTL      = errors.New("invalid_ttl")
	ErrInvalidValue    = errors.New("invalid_value")
	ErrInvalidLoaderMS = errors.New("invalid_loader_ms")
	ErrLoaderFailed    = errors.New("loader_failed")
)

// Limits and defaults shared by the store and the HTTP layer.
const (
	MaxTTLMS     = 315360000000
	MaxLoaderMS  = 5000
	MaxListLimit = 10000
	MaxBatchOps  = 1000
	FallbackTTL  = 60 * time.Second
)

// Loader simulates the backend that loads a session value on a cache miss.
type Loader func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error)

// Options configures a Store.
type Options struct {
	DefaultTTL time.Duration
	Loader     Loader
}

// Session is the external view of a stored session.
type Session struct {
	ID        string
	Value     json.RawMessage
	ExpiresAt time.Time
}

// Entry additionally carries the preformatted expires_at string.
type Entry struct {
	ID           string
	Value        json.RawMessage
	ExpiresAt    time.Time
	ExpiresAtStr string
}

// Stats is the payload returned by GET /v1/stats.
type Stats struct {
	Items     int   `json:"items"`
	Expired   int   `json:"expired"`
	Evictions int64 `json:"evictions"`
	Gets      int64 `json:"gets"`
	Sets      int64 `json:"sets"`
	Hits      int64 `json:"hits"`
	Misses    int64 `json:"misses"`
}

// BatchOp is one operation in a POST /v1/sessions/batch request.
type BatchOp struct {
	Op    string          `json:"op"`
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value,omitempty"`
	TTLMS int             `json:"ttl_ms,omitempty"`
}

// BatchResult is one result in a POST /v1/sessions/batch response.
type BatchResult struct {
	Op        string          `json:"op"`
	ID        string          `json:"id"`
	OK        bool            `json:"ok"`
	Error     string          `json:"error,omitempty"`
	Value     json.RawMessage `json:"value,omitempty"`
	ExpiresAt string          `json:"expires_at,omitempty"`
}

type call struct {
	wg   sync.WaitGroup
	sess Entry
	err  error
}

// Store is the session storage engine.
type Store struct {
	clock      clock.Clock
	defaultTTL time.Duration
	loader     Loader
	cache      *cache.Cache

	gets   atomic.Int64
	sets   atomic.Int64
	hits   atomic.Int64
	misses atomic.Int64

	mu    sync.Mutex
	calls map[string]*call
}

// New returns an empty Store using clk for all time decisions.
func New(clk clock.Clock, opts Options) *Store {
	if clk == nil {
		clk = clock.Real{}
	}
	ttl := opts.DefaultTTL
	if ttl <= 0 {
		ttl = FallbackTTL
	}
	return &Store{
		clock:      clk,
		defaultTTL: ttl,
		loader:     opts.Loader,
		cache:      cache.New(),
		calls:      make(map[string]*call),
	}
}

// ValidID reports whether id is a syntactically valid session id.
func ValidID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == ':' || c == '-':
		default:
			return false
		}
	}
	return true
}

// ValidTTL reports whether ttlMS is -1 (never expires) or in [0, MaxTTLMS].
func ValidTTL(ttlMS int) bool {
	return ttlMS == -1 || (ttlMS >= 0 && ttlMS <= MaxTTLMS)
}

func formatExpires(exp time.Time) string {
	if exp.IsZero() {
		return ""
	}
	var buf [40]byte
	return string(exp.UTC().AppendFormat(buf[:0], time.RFC3339Nano))
}

func (s *Store) expiresAt(now time.Time, ttlMS int) time.Time {
	switch {
	case ttlMS == -1:
		return time.Time{}
	case ttlMS == 0:
		return now.Add(s.defaultTTL)
	default:
		return now.Add(time.Duration(ttlMS) * time.Millisecond)
	}
}

func (s *Store) putEntry(id string, value json.RawMessage, ttlMS int, now time.Time) (Entry, error) {
	if !ValidID(id) {
		return Entry{}, ErrInvalidID
	}
	if len(value) == 0 || !json.Valid(value) {
		return Entry{}, ErrInvalidValue
	}
	if !ValidTTL(ttlMS) {
		return Entry{}, ErrInvalidTTL
	}
	exp := s.expiresAt(now, ttlMS)
	expStr := formatExpires(exp)
	s.cache.Put(id, value, exp, expStr)
	return Entry{ID: id, Value: value, ExpiresAt: exp, ExpiresAtStr: expStr}, nil
}

// PutEntry stores value under id and returns the stored entry.
func (s *Store) PutEntry(id string, value json.RawMessage, ttlMS int) (Entry, error) {
	e, err := s.putEntry(id, value, ttlMS, s.clock.Now())
	if err != nil {
		return Entry{}, err
	}
	s.sets.Add(1)
	return e, nil
}

// Put stores value under id and returns its expiration time.
func (s *Store) Put(id string, value json.RawMessage, ttlMS int) (time.Time, error) {
	e, err := s.PutEntry(id, value, ttlMS)
	if err != nil {
		return time.Time{}, err
	}
	return e.ExpiresAt, nil
}

// GetEntry returns the live entry for id and counts one get.
func (s *Store) GetEntry(id string) (Entry, error) {
	if !ValidID(id) {
		return Entry{}, ErrInvalidID
	}
	now := s.clock.Now()
	s.gets.Add(1)
	ce, ok := s.cache.Get(id, now)
	if !ok {
		s.misses.Add(1)
		return Entry{}, ErrNotFound
	}
	s.hits.Add(1)
	return Entry{ID: id, Value: ce.Value, ExpiresAt: ce.ExpiresAt, ExpiresAtStr: ce.ExpStr}, nil
}

// Get returns the live session for id.
func (s *Store) Get(id string) (Session, error) {
	e, err := s.GetEntry(id)
	if err != nil {
		return Session{}, err
	}
	return Session{ID: e.ID, Value: e.Value, ExpiresAt: e.ExpiresAt}, nil
}

// Delete removes id.
func (s *Store) Delete(id string) error {
	if !ValidID(id) {
		return ErrInvalidID
	}
	s.cache.Delete(id)
	return nil
}

// TouchEntry updates the expiration of a live session.
func (s *Store) TouchEntry(id string, ttlMS int) (Entry, error) {
	if !ValidID(id) {
		return Entry{}, ErrInvalidID
	}
	if !ValidTTL(ttlMS) {
		return Entry{}, ErrInvalidTTL
	}
	now := s.clock.Now()
	exp := s.expiresAt(now, ttlMS)
	expStr := formatExpires(exp)
	ce, ok := s.cache.Touch(id, now, exp, expStr)
	if !ok {
		return Entry{}, ErrNotFound
	}
	return Entry{ID: id, Value: ce.Value, ExpiresAt: ce.ExpiresAt, ExpiresAtStr: ce.ExpStr}, nil
}

// Touch updates the expiration of a live session.
func (s *Store) Touch(id string, ttlMS int) (time.Time, error) {
	e, err := s.TouchEntry(id, ttlMS)
	if err != nil {
		return time.Time{}, err
	}
	return e.ExpiresAt, nil
}

// FetchEntry returns the session for id, coalescing concurrent loads of the
// same key with a WaitGroup-based call table.
func (s *Store) FetchEntry(ctx context.Context, id string, ttlMS, loaderMS int) (Entry, bool, error) {
	if !ValidID(id) {
		return Entry{}, false, ErrInvalidID
	}
	if !ValidTTL(ttlMS) {
		return Entry{}, false, ErrInvalidTTL
	}
	if loaderMS < 0 || loaderMS > MaxLoaderMS {
		return Entry{}, false, ErrInvalidLoaderMS
	}
	now := s.clock.Now()
	if ce, ok := s.cache.Get(id, now); ok {
		return Entry{ID: id, Value: ce.Value, ExpiresAt: ce.ExpiresAt, ExpiresAtStr: ce.ExpStr}, false, nil
	}
	s.mu.Lock()
	if c, ok := s.calls[id]; ok {
		s.mu.Unlock()
		done := make(chan struct{})
		go func() {
			c.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
			if c.err != nil {
				return Entry{}, false, c.err
			}
			return c.sess, false, nil
		case <-ctx.Done():
			return Entry{}, false, ErrLoaderFailed
		}
	}
	c := new(call)
	c.wg.Add(1)
	s.calls[id] = c
	s.mu.Unlock()

	e, err := s.load(ctx, id, ttlMS, loaderMS)
	c.sess = e
	c.err = err
	s.mu.Lock()
	delete(s.calls, id)
	s.mu.Unlock()
	c.wg.Done()
	if err != nil {
		return Entry{}, false, err
	}
	return e, true, nil
}

// Fetch returns the session for id, loading it on a miss.
func (s *Store) Fetch(ctx context.Context, id string, ttlMS, loaderMS int) (Session, bool, error) {
	e, loaded, err := s.FetchEntry(ctx, id, ttlMS, loaderMS)
	if err != nil {
		return Session{}, loaded, err
	}
	return Session{ID: e.ID, Value: e.Value, ExpiresAt: e.ExpiresAt}, loaded, nil
}

func (s *Store) load(ctx context.Context, id string, ttlMS, loaderMS int) (Entry, error) {
	if s.loader == nil {
		return Entry{}, ErrLoaderFailed
	}
	val, err := s.loader(ctx, id, loaderMS)
	if err != nil {
		return Entry{}, ErrLoaderFailed
	}
	if len(val) == 0 || !json.Valid(val) {
		return Entry{}, ErrInvalidValue
	}
	now := s.clock.Now()
	exp := s.expiresAt(now, ttlMS)
	expStr := formatExpires(exp)
	s.cache.Put(id, val, exp, expStr)
	return Entry{ID: id, Value: val, ExpiresAt: exp, ExpiresAtStr: expStr}, nil
}

// ListEntries returns live entries matching prefix sorted by id.
func (s *Store) ListEntries(prefix string, limit int) []Entry {
	now := s.clock.Now()
	entries := s.cache.Snapshot(prefix, now)
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]Entry, len(entries))
	for i := range entries {
		out[i] = Entry{ID: entries[i].ID, Value: entries[i].Value, ExpiresAt: entries[i].ExpiresAt, ExpiresAtStr: entries[i].ExpStr}
	}
	return out
}

// List returns live sessions matching prefix sorted by id.
func (s *Store) List(prefix string, limit int) []Session {
	entries := s.ListEntries(prefix, limit)
	out := make([]Session, len(entries))
	for i := range entries {
		out[i] = Session{ID: entries[i].ID, Value: entries[i].Value, ExpiresAt: entries[i].ExpiresAt}
	}
	return out
}

// Stats returns the current statistics snapshot.
func (s *Store) Stats() Stats {
	now := s.clock.Now()
	live, stale := s.cache.Counts(now)
	return Stats{
		Items:     live,
		Expired:   stale,
		Evictions: s.cache.Evictions(),
		Gets:      s.gets.Load(),
		Sets:      s.sets.Load(),
		Hits:      s.hits.Load(),
		Misses:    s.misses.Load(),
	}
}

// Sweep removes all expired sessions.
func (s *Store) Sweep() int {
	return s.cache.Sweep(s.clock.Now())
}

// StartJanitor runs Sweep every interval until ctx is canceled.
func (s *Store) StartJanitor(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Sweep()
			}
		}
	}()
}

// ApplyBatch executes ops in order.
func (s *Store) ApplyBatch(ops []BatchOp) []BatchResult {
	now := s.clock.Now()
	results := make([]BatchResult, len(ops))
	for i := range ops {
		results[i] = s.applyOne(ops[i], now)
	}
	return results
}

func (s *Store) applyOne(op BatchOp, now time.Time) BatchResult {
	res := BatchResult{Op: op.Op, ID: op.ID}
	switch op.Op {
	case "get":
		if !ValidID(op.ID) {
			res.Error = "invalid_id"
			return res
		}
		ce, ok := s.cache.Get(op.ID, now)
		if !ok {
			res.Error = "not_found"
			return res
		}
		res.OK = true
		res.Value = ce.Value
		res.ExpiresAt = ce.ExpStr
	case "set":
		if !ValidID(op.ID) {
			res.Error = "invalid_id"
			return res
		}
		if len(op.Value) == 0 || !json.Valid(op.Value) {
			res.Error = "invalid_value"
			return res
		}
		if !ValidTTL(op.TTLMS) {
			res.Error = "invalid_ttl"
			return res
		}
		exp := s.expiresAt(now, op.TTLMS)
		expStr := formatExpires(exp)
		s.cache.Put(op.ID, op.Value, exp, expStr)
		res.OK = true
		res.ExpiresAt = expStr
	case "delete":
		if !ValidID(op.ID) {
			res.Error = "invalid_id"
			return res
		}
		s.cache.Delete(op.ID)
		res.OK = true
	default:
		res.Error = "invalid_op"
	}
	return res
}
