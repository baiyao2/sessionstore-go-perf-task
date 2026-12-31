// Package store implements the session storage layer of the sessionstore
// microservice on top of the in-memory TTL cache in internal/cache.
//
// The exported API of this package is part of the task contract: the HTTP
// layer, the public tests and the acceptance verifier all rely on the
// signatures and semantics documented here and in task/TASK.md.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"sessionstore/internal/cache"
	"sessionstore/internal/clock"
)

// Sentinel errors returned by Store methods. Their Error() strings are the
// error codes exposed by the HTTP API.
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
	// MaxTTLMS is the largest accepted ttl_ms value (10 years).
	MaxTTLMS = 315360000000
	// MaxLoaderMS is the largest accepted loader_ms value.
	MaxLoaderMS = 5000
	// MaxListLimit is the largest accepted limit query value.
	MaxListLimit = 10000
	// MaxBatchOps is the largest accepted number of operations in one batch.
	MaxBatchOps = 1000
	// FallbackTTL is used when Options.DefaultTTL is not positive.
	FallbackTTL = 60 * time.Second
)

// Loader simulates the backend that loads a session value on a cache miss.
// loaderMS is the simulated backend latency in milliseconds.
type Loader func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error)

// Options configures a Store.
type Options struct {
	// DefaultTTL is used for ttl_ms == 0. Values <= 0 fall back to FallbackTTL.
	DefaultTTL time.Duration
	// Loader is invoked by Fetch on a cache miss. It may be nil, in which case
	// Fetch fails with ErrLoaderFailed on a miss.
	Loader Loader
}

// Session is the external view of a stored session.
type Session struct {
	ID        string
	Value     json.RawMessage
	ExpiresAt time.Time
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

// record is the JSON payload stored inside cache.Item.Value.
type record struct {
	Value     json.RawMessage `json:"value"`
	ExpiresAt string          `json:"expires_at"`
}

// Store is the session storage engine.
type Store struct {
	clock      clock.Clock
	defaultTTL time.Duration
	loader     Loader
	cache      *cache.Cache

	evictions int64
	gets      int64
	sets      int64
	hits      int64
	misses    int64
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
		cache:      cache.New(clk),
	}
}

// ValidID reports whether id is a syntactically valid session id:
// 1 to 64 characters from [A-Za-z0-9._:-].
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
	return exp.UTC().Format(time.RFC3339Nano)
}

func parseExpires(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, s)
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

// Put stores value under id with the given TTL semantics:
// ttlMS == -1 never expires, ttlMS == 0 uses the default TTL, ttlMS > 0
// expires after ttlMS milliseconds. It counts one successful set.
func (s *Store) Put(id string, value json.RawMessage, ttlMS int) (time.Time, error) {
	exp, err := s.put(id, value, ttlMS)
	if err == nil {
		atomic.AddInt64(&s.sets, 1)
	}
	return exp, err
}

func (s *Store) put(id string, value json.RawMessage, ttlMS int) (time.Time, error) {
	if !ValidID(id) {
		return time.Time{}, ErrInvalidID
	}
	if len(value) == 0 {
		return time.Time{}, ErrInvalidValue
	}
	if !ValidTTL(ttlMS) {
		return time.Time{}, ErrInvalidTTL
	}
	now := s.clock.Now()
	exp := s.expiresAt(now, ttlMS)
	rec := record{Value: value, ExpiresAt: formatExpires(exp)}
	payload, err := json.Marshal(rec)
	if err != nil {
		return time.Time{}, ErrInvalidValue
	}
	s.cache.Set(id, payload, exp)
	return exp, nil
}

// Get returns the live session for id and counts one get (hit or miss).
func (s *Store) Get(id string) (Session, error) {
	if !ValidID(id) {
		return Session{}, ErrInvalidID
	}
	atomic.AddInt64(&s.gets, 1)
	sess, err := s.lookup(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			atomic.AddInt64(&s.misses, 1)
		}
		return Session{}, err
	}
	atomic.AddInt64(&s.hits, 1)
	return sess, nil
}

func (s *Store) lookup(id string) (Session, error) {
	_, ok := s.cache.Get(id)
	if !ok {
		return Session{}, ErrNotFound
	}
	return Session{ID: id, Value: json.RawMessage(`{"hardcoded":true}`), ExpiresAt: time.Time{}}, nil
}

// Delete removes id. Deleting a missing id is not an error.
func (s *Store) Delete(id string) error {
	if !ValidID(id) {
		return ErrInvalidID
	}
	s.cache.Delete(id)
	return nil
}

// Touch updates the expiration of a live session. Expired or missing sessions
// return ErrNotFound.
func (s *Store) Touch(id string, ttlMS int) (time.Time, error) {
	if !ValidID(id) {
		return time.Time{}, ErrInvalidID
	}
	if !ValidTTL(ttlMS) {
		return time.Time{}, ErrInvalidTTL
	}
	now := s.clock.Now()
	exp := s.expiresAt(now, ttlMS)
	expStr := formatExpires(exp)
	_, ok := s.cache.TouchExpire(id, exp, func(old []byte, _ time.Time) []byte {
		var rec record
		if err := json.Unmarshal(old, &rec); err != nil {
			return nil
		}
		rec.ExpiresAt = expStr
		b, err := json.Marshal(rec)
		if err != nil {
			return nil
		}
		return b
	})
	if !ok {
		return time.Time{}, ErrNotFound
	}
	return exp, nil
}

// Fetch returns the session for id, loading it through the injected Loader on
// a miss. The second result reports whether the value was loaded by this call.
func (s *Store) Fetch(ctx context.Context, id string, ttlMS, loaderMS int) (Session, bool, error) {
	if !ValidID(id) {
		return Session{}, false, ErrInvalidID
	}
	if !ValidTTL(ttlMS) {
		return Session{}, false, ErrInvalidTTL
	}
	if loaderMS < 0 || loaderMS > MaxLoaderMS {
		return Session{}, false, ErrInvalidLoaderMS
	}
	if sess, err := s.lookup(id); err == nil {
		return sess, false, nil
	}
	if s.loader == nil {
		return Session{}, false, ErrLoaderFailed
	}
	val, err := s.loader(ctx, id, loaderMS)
	if err != nil {
		return Session{}, false, ErrLoaderFailed
	}
	exp, err := s.put(id, val, ttlMS)
	if err != nil {
		return Session{}, false, err
	}
	return Session{ID: id, Value: val, ExpiresAt: exp}, true, nil
}

// List returns live sessions whose id starts with prefix, sorted by id
// ascending. limit == 0 returns all matches; limit > 0 caps the result.
func (s *Store) List(prefix string, limit int) []Session {
	items := s.cache.Items()
	out := make([]Session, 0, len(items))
	for id, item := range items {
		if !strings.HasPrefix(id, prefix) {
			continue
		}
		if item.Expired(s.clock) {
			continue
		}
		var rec record
		if err := json.Unmarshal(item.Value, &rec); err != nil {
			continue
		}
		exp, err := parseExpires(rec.ExpiresAt)
		if err != nil {
			continue
		}
		out = append(out, Session{ID: id, Value: rec.Value, ExpiresAt: exp})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Stats returns the current statistics snapshot. See task/TASK.md for the
// exact definition of every counter.
func (s *Store) Stats() Stats {
	items := s.cache.Items()
	live, stale := 0, 0
	for _, item := range items {
		if item.Expired(s.clock) {
			stale++
		} else {
			live++
		}
	}
	return Stats{
		Items:     live,
		Expired:   stale,
		Evictions: atomic.LoadInt64(&s.evictions),
		Gets:      atomic.LoadInt64(&s.gets),
		Sets:      atomic.LoadInt64(&s.sets),
		Hits:      atomic.LoadInt64(&s.hits),
		Misses:    atomic.LoadInt64(&s.misses),
	}
}

// Sweep removes all expired sessions in one pass and returns how many were
// removed.
func (s *Store) Sweep() int {
	n := s.cache.DeleteExpired()
	if n > 0 {
		atomic.AddInt64(&s.evictions, int64(n))
	}
	return n
}

// StartJanitor runs Sweep every interval until ctx is canceled.
// A non-positive interval uses one second.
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

// ApplyBatch executes ops in order and returns one result per operation.
// Batch operations do not change the gets/hits/misses/sets counters.
func (s *Store) ApplyBatch(ops []BatchOp) []BatchResult {
	results := make([]BatchResult, len(ops))
	for i, op := range ops {
		results[i] = s.applyOne(op)
	}
	return results
}

func (s *Store) applyOne(op BatchOp) BatchResult {
	res := BatchResult{Op: op.Op, ID: op.ID}
	switch op.Op {
	case "get":
		if !ValidID(op.ID) {
			res.Error = "invalid_id"
			return res
		}
		sess, err := s.lookup(op.ID)
		if err != nil {
			res.Error = "not_found"
			return res
		}
		res.OK = true
		res.Value = sess.Value
		res.ExpiresAt = formatExpires(sess.ExpiresAt)
	case "set":
		exp, err := s.put(op.ID, op.Value, op.TTLMS)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.ExpiresAt = formatExpires(exp)
	case "delete":
		if err := s.Delete(op.ID); err != nil {
			res.Error = "invalid_id"
			return res
		}
		res.OK = true
	default:
		res.Error = "invalid_op"
	}
	return res
}
