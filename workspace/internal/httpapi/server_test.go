package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sessionstore/internal/clock"
	"sessionstore/internal/httpapi"
	"sessionstore/internal/store"
)

func newServer(t *testing.T, clk clock.Clock, opts store.Options) (http.Handler, *store.Store) {
	t.Helper()
	st := store.New(clk, opts)
	return httpapi.New(st), st
}

func do(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

func TestPublicHealthz(t *testing.T) {
	h, _ := newServer(t, clock.NewFake(time.Unix(0, 0)), store.Options{})
	rec := do(h, "GET", "/healthz", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("healthz = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicPutGetDelete(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clk := clock.NewFake(t0)
	h, _ := newServer(t, clk, store.Options{DefaultTTL: 30 * time.Second})

	rec := do(h, "PUT", "/v1/sessions/alpha", `{"value":{"user":"u1","n":2},"ttl_ms":1000}`)
	if rec.Code != 200 {
		t.Fatalf("put = %d %s", rec.Code, rec.Body.String())
	}
	put := decodeMap(t, rec)
	wantExp := t0.Add(time.Second).Format(time.RFC3339Nano)
	if string(put["id"]) != `"alpha"` || string(put["expires_at"]) != `"`+wantExp+`"` {
		t.Fatalf("put response = %s", rec.Body.String())
	}
	rec = do(h, "GET", "/v1/sessions/alpha", "")
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || (ct != "application/json" && !strings.HasPrefix(ct, "application/json;")) {
		t.Fatalf("get = %d %s (content-type %q)", rec.Code, rec.Body.String(), ct)
	}
	got := decodeMap(t, rec)
	if string(got["value"]) != `{"user":"u1","n":2}` {
		t.Fatalf("value = %s", got["value"])
	}
	rec = do(h, "DELETE", "/v1/sessions/alpha", "")
	if rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("delete = %d %q", rec.Code, rec.Body.String())
	}
	rec = do(h, "GET", "/v1/sessions/alpha", "")
	if rec.Code != 404 {
		t.Fatalf("get after delete = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicTTLAndTouch(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clk := clock.NewFake(t0)
	h, _ := newServer(t, clk, store.Options{DefaultTTL: 30 * time.Second})

	if rec := do(h, "PUT", "/v1/sessions/t1", `{"value":"v","ttl_ms":100}`); rec.Code != 200 {
		t.Fatalf("put = %d", rec.Code)
	}
	clk.Advance(99 * time.Millisecond)
	if rec := do(h, "GET", "/v1/sessions/t1", ""); rec.Code != 200 {
		t.Fatalf("get at +99ms = %d", rec.Code)
	}
	clk.Advance(time.Millisecond)
	if rec := do(h, "GET", "/v1/sessions/t1", ""); rec.Code != 404 {
		t.Fatalf("get at expires_at = %d", rec.Code)
	}
	if rec := do(h, "PUT", "/v1/sessions/t2", `{"value":"v","ttl_ms":100}`); rec.Code != 200 {
		t.Fatalf("put t2 = %d", rec.Code)
	}
	rec := do(h, "POST", "/v1/sessions/t2/touch", `{"ttl_ms":500}`)
	if rec.Code != 200 {
		t.Fatalf("touch = %d %s", rec.Code, rec.Body.String())
	}
	clk.Advance(200 * time.Millisecond)
	if rec := do(h, "GET", "/v1/sessions/t2", ""); rec.Code != 200 {
		t.Fatalf("get t2 after touch = %d", rec.Code)
	}
	if rec := do(h, "POST", "/v1/sessions/missing/touch", `{"ttl_ms":500}`); rec.Code != 404 {
		t.Fatalf("touch missing = %d", rec.Code)
	}
	if rec := do(h, "POST", "/v1/sessions/t2/touch", `{"ttl_ms":-5}`); rec.Code != 400 {
		t.Fatalf("touch invalid ttl = %d", rec.Code)
	}
}

func TestPublicNeverExpireAndDefaultTTL(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clk := clock.NewFake(t0)
	h, _ := newServer(t, clk, store.Options{DefaultTTL: 45 * time.Second})

	rec := do(h, "PUT", "/v1/sessions/forever", `{"value":"x","ttl_ms":-1}`)
	if rec.Code != 200 {
		t.Fatalf("put forever = %d", rec.Code)
	}
	if m := decodeMap(t, rec); string(m["expires_at"]) != `""` {
		t.Fatalf("forever expires_at = %s", m["expires_at"])
	}
	rec = do(h, "PUT", "/v1/sessions/deflt", `{"value":"y"}`)
	if rec.Code != 200 {
		t.Fatalf("put default = %d %s", rec.Code, rec.Body.String())
	}
	if m := decodeMap(t, rec); string(m["expires_at"]) != `"`+t0.Add(45*time.Second).Format(time.RFC3339Nano)+`"` {
		t.Fatalf("default expires_at = %s", m["expires_at"])
	}
	clk.Advance(24 * time.Hour)
	if rec := do(h, "GET", "/v1/sessions/forever", ""); rec.Code != 200 {
		t.Fatalf("get forever = %d", rec.Code)
	}
	if rec := do(h, "GET", "/v1/sessions/deflt", ""); rec.Code != 404 {
		t.Fatalf("get default after expiry = %d", rec.Code)
	}
}

func TestPublicBatchBasics(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h, _ := newServer(t, clock.NewFake(t0), store.Options{DefaultTTL: time.Minute})
	body := `{"ops":[
		{"op":"set","id":"b1","value":{"n":1},"ttl_ms":-1},
		{"op":"set","id":"b1","value":{"n":2},"ttl_ms":-1},
		{"op":"get","id":"b1"},
		{"op":"delete","id":"b1"},
		{"op":"get","id":"b1"}
	]}`
	rec := do(h, "POST", "/v1/sessions/batch", body)
	if rec.Code != 200 {
		t.Fatalf("batch = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Results []struct {
			Op    string          `json:"op"`
			ID    string          `json:"id"`
			OK    bool            `json:"ok"`
			Error string          `json:"error"`
			Value json.RawMessage `json:"value"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	if len(resp.Results) != 5 {
		t.Fatalf("results = %d, want 5", len(resp.Results))
	}
	if !resp.Results[0].OK || !resp.Results[1].OK || !resp.Results[2].OK || !resp.Results[3].OK || resp.Results[4].OK {
		t.Fatalf("ok flags = %+v", resp.Results)
	}
	if string(resp.Results[2].Value) != `{"n":2}` || resp.Results[4].Error != "not_found" {
		t.Fatalf("results = %+v", resp.Results)
	}
}

func TestPublicListPrefixSortLimit(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	h, _ := newServer(t, clk, store.Options{DefaultTTL: time.Minute})
	for _, id := range []string{"user:3", "user:1", "user:2", "other:1"} {
		if rec := do(h, "PUT", "/v1/sessions/"+id, `{"value":{"id":"`+id+`"},"ttl_ms":-1}`); rec.Code != 200 {
			t.Fatalf("put %s = %d", id, rec.Code)
		}
	}
	rec := do(h, "GET", "/v1/sessions?prefix=user:&limit=2", "")
	if rec.Code != 200 {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []struct {
			ID    string          `json:"id"`
			Value json.RawMessage `json:"value"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(resp.Items) != 2 || resp.Items[0].ID != "user:1" || resp.Items[1].ID != "user:2" {
		t.Fatalf("items = %+v", resp.Items)
	}
	rec = do(h, "GET", "/v1/sessions?prefix=none", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("empty list = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicStatsBasic(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clk := clock.NewFake(t0)
	h, st := newServer(t, clk, store.Options{DefaultTTL: time.Minute})
	for _, id := range []string{"a", "b", "c"} {
		if rec := do(h, "PUT", "/v1/sessions/"+id, `{"value":1,"ttl_ms":100}`); rec.Code != 200 {
			t.Fatalf("put = %d", rec.Code)
		}
	}
	do(h, "GET", "/v1/sessions/a", "")
	do(h, "GET", "/v1/sessions/missing", "")
	var stats store.Stats
	if err := json.Unmarshal(do(h, "GET", "/v1/stats", "").Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Items != 3 || stats.Expired != 0 || stats.Evictions != 0 || stats.Gets != 2 || stats.Hits != 1 || stats.Misses != 1 || stats.Sets != 3 {
		t.Fatalf("stats = %+v", stats)
	}
	clk.Advance(200 * time.Millisecond)
	if err := json.Unmarshal(do(h, "GET", "/v1/stats", "").Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Items != 0 || stats.Expired != 3 || stats.Evictions != 0 {
		t.Fatalf("stats after expiry = %+v", stats)
	}
	if n := st.Sweep(); n != 3 {
		t.Fatalf("sweep = %d, want 3", n)
	}
	if err := json.Unmarshal(do(h, "GET", "/v1/stats", "").Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Items != 0 || stats.Expired != 0 || stats.Evictions != 3 {
		t.Fatalf("stats after sweep = %+v", stats)
	}
}

func TestPublicFetchLoadsAndCaches(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		return json.RawMessage(fmt.Sprintf(`{"source":"loader","id":%q}`, id)), nil
	}
	h, _ := newServer(t, clk, store.Options{DefaultTTL: time.Minute, Loader: loader})

	rec := do(h, "POST", "/v1/sessions/f1/fetch", `{"ttl_ms":1000,"loader_ms":0}`)
	if rec.Code != 200 {
		t.Fatalf("fetch = %d %s", rec.Code, rec.Body.String())
	}
	var first struct {
		Value  json.RawMessage `json:"value"`
		Loaded bool            `json:"loaded"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if !first.Loaded || string(first.Value) != `{"source":"loader","id":"f1"}` {
		t.Fatalf("first fetch = %+v", first)
	}
	rec = do(h, "POST", "/v1/sessions/f1/fetch", `{"ttl_ms":1000,"loader_ms":0}`)
	var second struct {
		Value  json.RawMessage `json:"value"`
		Loaded bool            `json:"loaded"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.Loaded || string(second.Value) != string(first.Value) {
		t.Fatalf("second fetch = %+v", second)
	}
}

func TestPublicErrorCodes(t *testing.T) {
	h, _ := newServer(t, clock.NewFake(time.Unix(0, 0)), store.Options{})
	cases := []struct {
		method, target, body string
		want                 int
	}{
		{"PUT", "/v1/sessions/ok", "{bad", 400},
		{"PUT", "/v1/sessions/bad!id", `{"value":1,"ttl_ms":1}`, 400},
		{"PUT", "/v1/sessions/ok", `{"value":1,"ttl_ms":-2}`, 400},
		{"PUT", "/v1/sessions/ok", `{"ttl_ms":1}`, 400},
		{"POST", "/v1/sessions/ok/touch", `{"ttl_ms":-5}`, 400},
		{"POST", "/v1/sessions/ok/fetch", `{"loader_ms":-1}`, 400},
		{"GET", "/v1/sessions?limit=-1", "", 400},
		{"GET", "/v1/sessions?limit=abc", "", 400},
		{"GET", "/v1/unknown", "", 404},
		{"GET", "/v1/sessions/ok/unknown", "", 404},
		{"POST", "/v1/sessions/ok", "", 405},
		{"GET", "/v1/sessions/batch", "", 405},
		{"POST", "/v1/sessions/batch", "{}", 400},
		{"POST", "/v1/sessions/batch", `{"ops":[]}`, 200},
	}
	for _, tc := range cases {
		rec := do(h, tc.method, tc.target, tc.body)
		if rec.Code != tc.want {
			t.Errorf("%s %s body=%q: status = %d, want %d (%s)", tc.method, tc.target, tc.body, rec.Code, tc.want, rec.Body.String())
		}
	}
	big := `{"value":"` + strings.Repeat("x", httpapi.MaxBodyBytes+10) + `","ttl_ms":1}`
	if rec := do(h, "PUT", "/v1/sessions/big", big); rec.Code != 413 {
		t.Fatalf("oversized body = %d", rec.Code)
	}
	many := `{"ops":[` + strings.Repeat(`{"op":"delete","id":"x"},`, store.MaxBatchOps) + `{"op":"delete","id":"x"}]}`
	if rec := do(h, "POST", "/v1/sessions/batch", many); rec.Code != 400 {
		t.Fatalf("too many ops = %d", rec.Code)
	}
}

func TestPublicConcurrentSmoke(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	h, _ := newServer(t, clk, store.Options{DefaultTTL: time.Minute})
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				id := fmt.Sprintf("g%d-%d", g, i%5)
				if rec := do(h, "PUT", "/v1/sessions/"+id, `{"value":`+fmt.Sprint(i)+`,"ttl_ms":-1}`); rec.Code != 200 {
					errs <- fmt.Sprintf("put %s = %d", id, rec.Code)
					return
				}
				if rec := do(h, "GET", "/v1/sessions/"+id, ""); rec.Code != 200 {
					errs <- fmt.Sprintf("get %s = %d", id, rec.Code)
					return
				}
				if i%3 == 0 {
					if rec := do(h, "DELETE", "/v1/sessions/"+id, ""); rec.Code != 204 {
						errs <- fmt.Sprintf("delete %s = %d", id, rec.Code)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}
