package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"sessionstore/internal/clock"
	"sessionstore/internal/store"
)

func TestPublicStore_ClockBoundary(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clk := clock.NewFake(t0)
	st := store.New(clk, store.Options{DefaultTTL: 30 * time.Second})

	exp, err := st.Put("s1", json.RawMessage(`{"a":1}`), 100)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if !exp.Equal(t0.Add(100 * time.Millisecond)) {
		t.Fatalf("expires_at = %v, want %v", exp, t0.Add(100*time.Millisecond))
	}
	if _, err := st.Get("s1"); err != nil {
		t.Fatalf("get at t0: %v", err)
	}
	clk.Advance(99 * time.Millisecond)
	if _, err := st.Get("s1"); err != nil {
		t.Fatalf("get at t0+99ms: %v", err)
	}
	clk.Advance(time.Millisecond)
	if _, err := st.Get("s1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get at expires_at: err = %v, want ErrNotFound", err)
	}
}

func TestPublicStore_SweepAndStats(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	st := store.New(clk, store.Options{DefaultTTL: time.Minute})
	if _, err := st.Put("s1", json.RawMessage(`1`), 50); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put("s2", json.RawMessage(`2`), 100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put("s3", json.RawMessage(`3`), -1); err != nil {
		t.Fatal(err)
	}
	clk.Advance(60 * time.Millisecond)
	got := st.Stats()
	if got.Items != 2 || got.Expired != 1 || got.Evictions != 0 {
		t.Fatalf("stats after expiry = %+v, want items=2 expired=1 evictions=0", got)
	}
	if n := st.Sweep(); n != 1 {
		t.Fatalf("sweep = %d, want 1", n)
	}
	got = st.Stats()
	if got.Items != 2 || got.Expired != 0 || got.Evictions != 1 {
		t.Fatalf("stats after sweep = %+v, want items=2 expired=0 evictions=1", got)
	}
	if n := st.Sweep(); n != 0 {
		t.Fatalf("second sweep = %d, want 0", n)
	}
}

func TestPublicStore_ExportedAPI(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	st := store.New(clk, store.Options{DefaultTTL: time.Minute})
	for _, id := range []string{"b", "a", "ab"} {
		if _, err := st.Put(id, json.RawMessage(`{"id":"`+id+`"}`), -1); err != nil {
			t.Fatalf("put %s: %v", id, err)
		}
	}
	if _, err := st.Touch("missing", 1000); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("touch missing: %v", err)
	}
	if _, err := st.Touch("a", 500); err != nil {
		t.Fatalf("touch a: %v", err)
	}
	if err := st.Delete("missing"); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	if err := st.Delete("bad id!"); !errors.Is(err, store.ErrInvalidID) {
		t.Fatalf("delete invalid id: %v", err)
	}
	list := st.List("a", 0)
	if len(list) != 2 || list[0].ID != "a" || list[1].ID != "ab" {
		t.Fatalf("list prefix a = %+v", list)
	}
	if _, err := st.Put("x", json.RawMessage(`1`), -2); !errors.Is(err, store.ErrInvalidTTL) {
		t.Fatalf("put invalid ttl: %v", err)
	}
}

func TestPublicStore_ApplyBatch(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	st := store.New(clk, store.Options{DefaultTTL: time.Minute})
	results := st.ApplyBatch([]store.BatchOp{
		{Op: "set", ID: "k1", Value: json.RawMessage(`{"v":1}`), TTLMS: -1},
		{Op: "get", ID: "k1"},
		{Op: "delete", ID: "k1"},
		{Op: "get", ID: "k1"},
		{Op: "bogus", ID: "k1"},
	})
	if len(results) != 5 {
		t.Fatalf("results = %d, want 5", len(results))
	}
	if !results[0].OK || !results[1].OK || !results[2].OK || results[3].OK || results[4].OK {
		t.Fatalf("unexpected ok flags: %+v", results)
	}
	if results[3].Error != "not_found" || results[4].Error != "invalid_op" {
		t.Fatalf("unexpected errors: %+v", results)
	}
}

func TestPublicStore_FetchWithLoader(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	calls := 0
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"loaded":"` + id + `"}`), nil
	}
	st := store.New(clk, store.Options{DefaultTTL: time.Minute, Loader: loader})
	sess, loaded, err := st.Fetch(context.Background(), "f1", 1000, 0)
	if err != nil || !loaded || calls != 1 {
		t.Fatalf("first fetch: loaded=%v calls=%d err=%v", loaded, calls, err)
	}
	if string(sess.Value) != `{"loaded":"f1"}` {
		t.Fatalf("value = %s", sess.Value)
	}
	_, loaded, err = st.Fetch(context.Background(), "f1", 1000, 0)
	if err != nil || loaded || calls != 1 {
		t.Fatalf("second fetch: loaded=%v calls=%d err=%v", loaded, calls, err)
	}
}
