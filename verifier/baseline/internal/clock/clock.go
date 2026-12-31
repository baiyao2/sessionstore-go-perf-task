// Package clock provides an injectable time source for sessionstore.
//
// All TTL and expiration decisions in the service must use the injected Clock
// so tests and benchmarks can control time deterministically.
package clock

import (
	"sync"
	"time"
)

// Clock is the time source used for TTL and expiration decisions.
type Clock interface {
	Now() time.Time
}

// Real is the wall-clock implementation used by the server binary.
type Real struct{}

// Now returns the current wall-clock time.
func (Real) Now() time.Time { return time.Now() }

// Fake is a controllable clock for tests. It records how many times Now was
// called, which lets tests observe work that scales with the number of entries.
type Fake struct {
	mu    sync.Mutex
	now   time.Time
	calls int64
}

// NewFake returns a Fake clock set to t (UTC).
func NewFake(t time.Time) *Fake {
	return &Fake{now: t.UTC()}
}

// Now returns the current fake time and increments the call counter.
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	f.calls++
	t := f.now
	f.mu.Unlock()
	return t
}

// Advance moves the fake clock forward by d.
func (f *Fake) Advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

// Set moves the fake clock to t (UTC).
func (f *Fake) Set(t time.Time) {
	f.mu.Lock()
	f.now = t.UTC()
	f.mu.Unlock()
}

// Calls returns the number of Now calls observed so far.
func (f *Fake) Calls() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// ResetCalls resets the Now call counter to zero.
func (f *Fake) ResetCalls() {
	f.mu.Lock()
	f.calls = 0
	f.mu.Unlock()
}
