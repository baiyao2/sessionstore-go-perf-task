// Package hiddenverify contains the acceptance tests for the sessionstore
// performance task. It lives outside the workspace and only uses the exported
// API of internal/store, internal/httpapi and internal/clock.
package hiddenverify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sessionstore/internal/clock"
	"sessionstore/internal/httpapi"
	"sessionstore/internal/store"
)

var testStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type env struct {
	t   *testing.T
	clk *clock.Fake
	st  *store.Store
	h   http.Handler
}

func withDefaultTTL(d time.Duration) func(*store.Options) {
	return func(o *store.Options) { o.DefaultTTL = d }
}

func newEnv(t *testing.T, loader store.Loader, opts ...func(*store.Options)) *env {
	t.Helper()
	return newEnvAt(t, testStart, loader, opts...)
}

func newEnvAt(t *testing.T, t0 time.Time, loader store.Loader, opts ...func(*store.Options)) *env {
	t.Helper()
	o := store.Options{DefaultTTL: 30 * time.Second, Loader: loader}
	for _, f := range opts {
		f(&o)
	}
	clk := clock.NewFake(t0)
	st := store.New(clk, o)
	return &env{t: t, clk: clk, st: st, h: httpapi.New(st)}
}

func (e *env) req(method, target, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return rec
}

func (e *env) put(id, value string, ttlMS int) *httptest.ResponseRecorder {
	return e.req("PUT", "/v1/sessions/"+id, fmt.Sprintf(`{"value":%s,"ttl_ms":%d}`, value, ttlMS))
}

func (e *env) get(id string) *httptest.ResponseRecorder {
	return e.req("GET", "/v1/sessions/"+id, "")
}

func (e *env) del(id string) *httptest.ResponseRecorder {
	return e.req("DELETE", "/v1/sessions/"+id, "")
}

func (e *env) touch(id string, ttlMS int) *httptest.ResponseRecorder {
	return e.req("POST", "/v1/sessions/"+id+"/touch", fmt.Sprintf(`{"ttl_ms":%d}`, ttlMS))
}

func (e *env) fetch(id string, ttlMS, loaderMS int) *httptest.ResponseRecorder {
	return e.req("POST", "/v1/sessions/"+id+"/fetch", fmt.Sprintf(`{"ttl_ms":%d,"loader_ms":%d}`, ttlMS, loaderMS))
}

func (e *env) list(query string) *httptest.ResponseRecorder {
	return e.req("GET", "/v1/sessions"+query, "")
}

func (e *env) stats() store.Stats {
	e.t.Helper()
	rec := e.req("GET", "/v1/stats", "")
	expectStatus(e.t, rec, 200)
	var s store.Stats
	decodeInto(e.t, rec, &s)
	return s
}

type sessionResp struct {
	ID        string          `json:"id"`
	Value     json.RawMessage `json:"value"`
	ExpiresAt string          `json:"expires_at"`
}

type fetchResp struct {
	Value     json.RawMessage `json:"value"`
	Loaded    bool            `json:"loaded"`
	ExpiresAt string          `json:"expires_at"`
}

type batchResultResp struct {
	Op        string          `json:"op"`
	ID        string          `json:"id"`
	OK        bool            `json:"ok"`
	Error     string          `json:"error"`
	Value     json.RawMessage `json:"value"`
	ExpiresAt string          `json:"expires_at"`
}

func decodeInto(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" && !strings.HasPrefix(ct, "application/json;") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
}

func expectStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, want, rec.Body.String())
	}
}

func expectError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	expectStatus(t, rec, wantStatus)
	var m map[string]string
	decodeInto(t, rec, &m)
	if m["error"] != wantCode {
		t.Fatalf("error = %q, want %q (body %s)", m["error"], wantCode, rec.Body.String())
	}
}

func fmtExp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func jsonEq(a, b []byte) bool {
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func TestHidden_PutGetRoundTrip(t *testing.T) {
	e := newEnv(t, nil)
	values := []string{
		`{"a":1,"b":[true,null,"x"]}`,
		`"str"`,
		`123`,
		`true`,
		`null`,
		`[1,2,3]`,
	}
	for i, v := range values {
		id := fmt.Sprintf("rt-%d", i)
		rec := e.put(id, v, -1)
		expectStatus(t, rec, 200)
		var pr struct {
			ID        string `json:"id"`
			ExpiresAt string `json:"expires_at"`
		}
		decodeInto(t, rec, &pr)
		if pr.ID != id || pr.ExpiresAt != "" {
			t.Fatalf("put response = %+v", pr)
		}
		rec = e.get(id)
		expectStatus(t, rec, 200)
		var sr sessionResp
		decodeInto(t, rec, &sr)
		if sr.ID != id || sr.ExpiresAt != "" || !jsonEq(sr.Value, []byte(v)) {
			t.Fatalf("get %s = %s, want value %s", id, rec.Body.String(), v)
		}
	}
}

func TestHidden_TTLBoundaryExact(t *testing.T) {
	e := newEnv(t, nil)
	rec := e.put("ttl-1", `{"v":1}`, 100)
	expectStatus(t, rec, 200)
	var pr struct {
		ExpiresAt string `json:"expires_at"`
	}
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != fmtExp(testStart.Add(100*time.Millisecond)) {
		t.Fatalf("expires_at = %q, want %q", pr.ExpiresAt, fmtExp(testStart.Add(100*time.Millisecond)))
	}
	e.clk.Advance(99 * time.Millisecond)
	expectStatus(t, e.get("ttl-1"), 200)
	e.clk.Advance(time.Millisecond)
	expectError(t, e.get("ttl-1"), 404, "not_found")

	expectStatus(t, e.put("ttl-2", `1`, 1), 200)
	expectStatus(t, e.get("ttl-2"), 200)
	e.clk.Advance(time.Millisecond)
	expectError(t, e.get("ttl-2"), 404, "not_found")
}

func TestHidden_NeverExpireTTLMinusOne(t *testing.T) {
	e := newEnv(t, nil)
	rec := e.put("forever", `{"v":"stay"}`, -1)
	expectStatus(t, rec, 200)
	var pr struct {
		ExpiresAt string `json:"expires_at"`
	}
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != "" {
		t.Fatalf("never-expire expires_at = %q, want empty", pr.ExpiresAt)
	}
	e.clk.Advance(1000 * time.Hour)
	rec = e.get("forever")
	expectStatus(t, rec, 200)
	var sr sessionResp
	decodeInto(t, rec, &sr)
	if sr.ExpiresAt != "" || !jsonEq(sr.Value, []byte(`{"v":"stay"}`)) {
		t.Fatalf("get forever = %s", rec.Body.String())
	}
	rec = e.touch("forever", -1)
	expectStatus(t, rec, 200)
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != "" {
		t.Fatalf("touch -1 expires_at = %q", pr.ExpiresAt)
	}
	st := e.stats()
	if st.Items != 1 || st.Expired != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestHidden_DefaultTTLWhenZero(t *testing.T) {
	e := newEnv(t, nil, withDefaultTTL(30*time.Second))
	rec := e.req("PUT", "/v1/sessions/def-1", `{"value":"x","ttl_ms":0}`)
	expectStatus(t, rec, 200)
	var pr struct {
		ExpiresAt string `json:"expires_at"`
	}
	decodeInto(t, rec, &pr)
	want := fmtExp(testStart.Add(30 * time.Second))
	if pr.ExpiresAt != want {
		t.Fatalf("ttl_ms=0 expires_at = %q, want %q", pr.ExpiresAt, want)
	}
	rec = e.req("PUT", "/v1/sessions/def-2", `{"value":"y"}`)
	expectStatus(t, rec, 200)
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != want {
		t.Fatalf("omitted ttl expires_at = %q, want %q", pr.ExpiresAt, want)
	}
	e.clk.Advance(29999 * time.Millisecond)
	expectStatus(t, e.get("def-1"), 200)
	e.clk.Advance(time.Millisecond)
	expectError(t, e.get("def-1"), 404, "not_found")
	expectError(t, e.get("def-2"), 404, "not_found")

	e2 := newEnv(t, nil, withDefaultTTL(0))
	rec = e2.put("fallback", `1`, 0)
	expectStatus(t, rec, 200)
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != fmtExp(testStart.Add(store.FallbackTTL)) {
		t.Fatalf("fallback expires_at = %q, want %q", pr.ExpiresAt, fmtExp(testStart.Add(store.FallbackTTL)))
	}
}

func TestHidden_TouchExtendsAndShrinks(t *testing.T) {
	e := newEnv(t, nil)
	expectStatus(t, e.put("t", `{"v":1}`, 1000), 200)
	e.clk.Advance(500 * time.Millisecond)
	rec := e.touch("t", 200)
	expectStatus(t, rec, 200)
	var pr struct {
		ID        string `json:"id"`
		ExpiresAt string `json:"expires_at"`
	}
	decodeInto(t, rec, &pr)
	want := fmtExp(testStart.Add(700 * time.Millisecond))
	if pr.ID != "t" || pr.ExpiresAt != want {
		t.Fatalf("touch response = %+v, want expires_at %s", pr, want)
	}
	e.clk.Advance(199 * time.Millisecond)
	expectStatus(t, e.get("t"), 200)
	e.clk.Advance(time.Millisecond)
	expectError(t, e.get("t"), 404, "not_found")
	expectError(t, e.touch("t", 100), 404, "not_found")

	expectStatus(t, e.put("t2", `2`, 100), 200)
	rec = e.touch("t2", 0)
	expectStatus(t, rec, 200)
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != fmtExp(e.clk.Now().Add(30*time.Second)) {
		t.Fatalf("touch default expires_at = %q", pr.ExpiresAt)
	}
	rec = e.touch("t2", -1)
	expectStatus(t, rec, 200)
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != "" {
		t.Fatalf("touch -1 expires_at = %q", pr.ExpiresAt)
	}
	e.clk.Advance(time.Hour)
	expectStatus(t, e.get("t2"), 200)
	expectError(t, e.touch("t2", -2), 400, "invalid_ttl")
	expectError(t, e.touch("missing", 100), 404, "not_found")
}

func TestHidden_ExpiredGetReturns404AndCountsMiss(t *testing.T) {
	e := newEnv(t, nil)
	expectStatus(t, e.put("x", `{"v":1}`, 50), 200)
	e.clk.Advance(50 * time.Millisecond)
	expectError(t, e.get("x"), 404, "not_found")
	st := e.stats()
	if st.Gets != 1 || st.Hits != 0 || st.Misses != 1 {
		t.Fatalf("stats after expired get = %+v", st)
	}
	if st.Items != 0 {
		t.Fatalf("items = %d, want 0", st.Items)
	}
	e.st.Sweep()
	st = e.stats()
	if st.Items != 0 || st.Expired != 0 || st.Evictions != 1 {
		t.Fatalf("stats after sweep = %+v", st)
	}
}

func TestHidden_DeleteIdempotent(t *testing.T) {
	e := newEnv(t, nil)
	expectStatus(t, e.put("d1", `1`, -1), 200)
	rec := e.del("d1")
	expectStatus(t, rec, 204)
	if rec.Body.Len() != 0 {
		t.Fatalf("delete body = %q, want empty", rec.Body.String())
	}
	expectError(t, e.get("d1"), 404, "not_found")
	expectStatus(t, e.del("d1"), 204)
	expectStatus(t, e.del("never-existed"), 204)
	expectError(t, e.del("bad@id"), 400, "invalid_id")
	st := e.stats()
	if st.Items != 0 || st.Expired != 0 || st.Evictions != 0 || st.Sets != 1 || st.Gets != 1 || st.Misses != 1 || st.Hits != 0 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestHidden_PutOverwriteResetsValueAndTTL(t *testing.T) {
	e := newEnv(t, nil)
	expectStatus(t, e.put("ow", `{"v":1}`, 1000), 200)
	e.clk.Advance(500 * time.Millisecond)
	rec := e.put("ow", `{"v":2}`, 100)
	expectStatus(t, rec, 200)
	var pr struct {
		ExpiresAt string `json:"expires_at"`
	}
	decodeInto(t, rec, &pr)
	if pr.ExpiresAt != fmtExp(testStart.Add(600*time.Millisecond)) {
		t.Fatalf("overwrite expires_at = %q", pr.ExpiresAt)
	}
	rec = e.get("ow")
	expectStatus(t, rec, 200)
	var sr sessionResp
	decodeInto(t, rec, &sr)
	if !jsonEq(sr.Value, []byte(`{"v":2}`)) || sr.ExpiresAt != fmtExp(testStart.Add(600*time.Millisecond)) {
		t.Fatalf("get after overwrite = %s", rec.Body.String())
	}
	e.clk.Advance(100 * time.Millisecond)
	expectError(t, e.get("ow"), 404, "not_found")
	e.st.Sweep()
	st := e.stats()
	if st.Items != 0 || st.Expired != 0 || st.Evictions != 1 || st.Sets != 2 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestHidden_StatsCountersExact(t *testing.T) {
	var calls atomic.Int64
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		calls.Add(1)
		return json.RawMessage(`{"loaded":"` + id + `"}`), nil
	}
	e := newEnv(t, loader)
	expectStatus(t, e.put("a", `1`, -1), 200)
	expectStatus(t, e.put("b", `2`, -1), 200)
	expectStatus(t, e.get("a"), 200)
	expectStatus(t, e.get("a"), 200)
	expectError(t, e.get("missing"), 404, "not_found")
	expectError(t, e.req("PUT", "/v1/sessions/badttl", `{"value":1,"ttl_ms":-2}`), 400, "invalid_ttl")
	expectError(t, e.get("bad@id"), 400, "invalid_id")
	expectStatus(t, e.touch("a", 1000), 200)
	expectStatus(t, e.del("b"), 204)
	rec := e.req("POST", "/v1/sessions/batch", `{"ops":[{"op":"set","id":"c","value":{"c":1},"ttl_ms":-1},{"op":"get","id":"c"}]}`)
	expectStatus(t, rec, 200)
	expectStatus(t, e.fetch("d", -1, 0), 200)
	st := e.stats()
	want := store.Stats{Items: 3, Expired: 0, Evictions: 0, Gets: 3, Sets: 2, Hits: 2, Misses: 1}
	if st != want {
		t.Fatalf("stats = %+v, want %+v", st, want)
	}
}

func TestHidden_StatsExpiredAndEvictionsAfterSweep(t *testing.T) {
	e := newEnv(t, nil)
	for i := 0; i < 12; i++ {
		expectStatus(t, e.put(fmt.Sprintf("s-%02d", i), `1`, 100), 200)
	}
	for i := 0; i < 4; i++ {
		expectStatus(t, e.put(fmt.Sprintf("m-%02d", i), `1`, 500), 200)
	}
	for i := 0; i < 4; i++ {
		expectStatus(t, e.put(fmt.Sprintf("n-%02d", i), `1`, -1), 200)
	}
	e.clk.Advance(200 * time.Millisecond)
	st := e.stats()
	if st.Items != 8 || st.Expired != 12 || st.Evictions != 0 {
		t.Fatalf("stats after expiry = %+v, want items=8 expired=12 evictions=0", st)
	}
	if n := e.st.Sweep(); n != 12 {
		t.Fatalf("sweep = %d, want 12", n)
	}
	st = e.stats()
	if st.Items != 8 || st.Expired != 0 || st.Evictions != 12 {
		t.Fatalf("stats after sweep = %+v, want items=8 expired=0 evictions=12", st)
	}
	if n := e.st.Sweep(); n != 0 {
		t.Fatalf("second sweep = %d, want 0", n)
	}
	st = e.stats()
	if st.Evictions != 12 {
		t.Fatalf("evictions after second sweep = %d, want 12", st.Evictions)
	}
	e.clk.Advance(400 * time.Millisecond)
	st = e.stats()
	if st.Items != 4 || st.Expired != 4 || st.Evictions != 12 {
		t.Fatalf("stats after second expiry = %+v", st)
	}
	if n := e.st.Sweep(); n != 4 {
		t.Fatalf("third sweep = %d, want 4", n)
	}
	st = e.stats()
	if st.Items != 4 || st.Expired != 0 || st.Evictions != 16 {
		t.Fatalf("final stats = %+v", st)
	}
}

func TestHidden_ListPrefixSortLimit(t *testing.T) {
	e := newEnv(t, nil)
	ids := []string{"b", "a", "ab", "abc", "ba", "a:1", "a-1"}
	for i, id := range ids {
		expectStatus(t, e.put(id, fmt.Sprintf(`{"i":%d}`, i), -1), 200)
	}
	expectStatus(t, e.put("exp", `{"i":99}`, 50), 200)
	e.clk.Advance(100 * time.Millisecond)

	parse := func(rec *httptest.ResponseRecorder) []sessionResp {
		t.Helper()
		expectStatus(t, rec, 200)
		var resp struct {
			Items []sessionResp `json:"items"`
		}
		decodeInto(t, rec, &resp)
		return resp.Items
	}
	all := parse(e.list(""))
	wantAll := []string{"a", "a-1", "a:1", "ab", "abc", "b", "ba"}
	if len(all) != len(wantAll) {
		t.Fatalf("list all len = %d, want %d: %+v", len(all), len(wantAll), all)
	}
	for i, id := range wantAll {
		if all[i].ID != id {
			t.Fatalf("list[%d] = %q, want %q", i, all[i].ID, id)
		}
	}
	prefixA := parse(e.list("?prefix=a"))
	wantA := []string{"a", "a-1", "a:1", "ab", "abc"}
	if len(prefixA) != len(wantA) {
		t.Fatalf("prefix a len = %d, want %d", len(prefixA), len(wantA))
	}
	for i, id := range wantA {
		if prefixA[i].ID != id {
			t.Fatalf("prefix a[%d] = %q, want %q", i, prefixA[i].ID, id)
		}
	}
	limited := parse(e.list("?prefix=a&limit=2"))
	if len(limited) != 2 || limited[0].ID != "a" || limited[1].ID != "a-1" {
		t.Fatalf("prefix a limit 2 = %+v", limited)
	}
	if got := parse(e.list("?prefix=a&limit=0")); len(got) != 5 {
		t.Fatalf("limit=0 len = %d, want 5", len(got))
	}
	if got := parse(e.list("?prefix=a&limit=100")); len(got) != 5 {
		t.Fatalf("limit=100 len = %d, want 5", len(got))
	}
	rec := e.list("?prefix=zzz")
	expectStatus(t, rec, 200)
	var emptyList struct {
		Items []sessionResp `json:"items"`
	}
	decodeInto(t, rec, &emptyList)
	if len(emptyList.Items) != 0 {
		t.Fatalf("empty list items = %d, want 0 (body %s)", len(emptyList.Items), rec.Body.String())
	}
}

func TestHidden_BatchSequentialSemantics(t *testing.T) {
	e := newEnv(t, nil)
	body := `{"ops":[
		{"op":"set","id":"k1","value":{"n":1},"ttl_ms":-1},
		{"op":"set","id":"k2","value":"two","ttl_ms":500},
		{"op":"get","id":"k1"},
		{"op":"set","id":"k1","value":{"n":2},"ttl_ms":200},
		{"op":"get","id":"k1"},
		{"op":"delete","id":"k2"},
		{"op":"get","id":"k2"},
		{"op":"delete","id":"k2"},
		{"op":"set","id":"k3","value":[1,2,3],"ttl_ms":0},
		{"op":"get","id":"k3"}
	]}`
	rec := e.req("POST", "/v1/sessions/batch", body)
	expectStatus(t, rec, 200)
	var resp struct {
		Results []batchResultResp `json:"results"`
	}
	decodeInto(t, rec, &resp)
	if len(resp.Results) != 10 {
		t.Fatalf("results len = %d, want 10", len(resp.Results))
	}
	r := resp.Results
	for i, wantOp := range []string{"set", "set", "get", "set", "get", "delete", "get", "delete", "set", "get"} {
		if r[i].Op != wantOp {
			t.Fatalf("result[%d] op = %q, want %q", i, r[i].Op, wantOp)
		}
		if i == 6 {
			if r[i].OK {
				t.Fatalf("result[6] = %+v, want not ok", r[i])
			}
			continue
		}
		if !r[i].OK {
			t.Fatalf("result[%d] = %+v, want ok", i, r[i])
		}
	}
	if r[0].ExpiresAt != "" || r[1].ExpiresAt != fmtExp(testStart.Add(500*time.Millisecond)) {
		t.Fatalf("set expires_at = %q / %q", r[0].ExpiresAt, r[1].ExpiresAt)
	}
	if r[2].ID != "k1" || !jsonEq(r[2].Value, []byte(`{"n":1}`)) || r[2].ExpiresAt != "" {
		t.Fatalf("get k1 first = %+v", r[2])
	}
	if !jsonEq(r[4].Value, []byte(`{"n":2}`)) || r[4].ExpiresAt != fmtExp(testStart.Add(200*time.Millisecond)) {
		t.Fatalf("get k1 second = %+v", r[4])
	}
	if r[6].OK || r[6].Error != "not_found" {
		t.Fatalf("get deleted k2 = %+v", r[6])
	}
	if !jsonEq(r[9].Value, []byte(`[1,2,3]`)) || r[9].ExpiresAt != fmtExp(testStart.Add(30*time.Second)) {
		t.Fatalf("get k3 = %+v", r[9])
	}
	rec = e.get("k1")
	expectStatus(t, rec, 200)
	var sr sessionResp
	decodeInto(t, rec, &sr)
	if !jsonEq(sr.Value, []byte(`{"n":2}`)) {
		t.Fatalf("k1 after batch = %s", rec.Body.String())
	}
	st := e.stats()
	if st.Sets != 0 || st.Gets != 1 || st.Hits != 1 || st.Misses != 0 {
		t.Fatalf("stats after batch = %+v", st)
	}
}

func TestHidden_BatchPartialFailures(t *testing.T) {
	e := newEnv(t, nil)
	body := `{"ops":[
		{"op":"set","id":"bad-ttl","value":1,"ttl_ms":-5},
		{"op":"set","id":"no-val"},
		{"op":"set","id":"bad@id","value":1,"ttl_ms":-1},
		{"op":"get","id":"bad@id"},
		{"op":"delete","id":"bad@id"},
		{"op":"get","id":"absent"},
		{"op":"incr","id":"x"},
		{"op":"set","id":"good","value":{"ok":true},"ttl_ms":-1},
		{"op":"get","id":"good"}
	]}`
	rec := e.req("POST", "/v1/sessions/batch", body)
	expectStatus(t, rec, 200)
	var resp struct {
		Results []batchResultResp `json:"results"`
	}
	decodeInto(t, rec, &resp)
	if len(resp.Results) != 9 {
		t.Fatalf("results len = %d, want 9", len(resp.Results))
	}
	wantErr := []string{"invalid_ttl", "invalid_value", "invalid_id", "invalid_id", "invalid_id", "not_found", "invalid_op", "", ""}
	for i, want := range wantErr {
		r := resp.Results[i]
		if want == "" {
			if !r.OK {
				t.Fatalf("result[%d] = %+v, want ok", i, r)
			}
			continue
		}
		if r.OK || r.Error != want {
			t.Fatalf("result[%d] = %+v, want error %q", i, r, want)
		}
	}
	if resp.Results[7].ID != "good" || !jsonEq(resp.Results[8].Value, []byte(`{"ok":true}`)) {
		t.Fatalf("good results = %+v / %+v", resp.Results[7], resp.Results[8])
	}
	if resp.Results[7].Op != "set" || resp.Results[8].Op != "get" {
		t.Fatalf("op echo = %q / %q", resp.Results[7].Op, resp.Results[8].Op)
	}
	expectStatus(t, e.get("good"), 200)
	expectError(t, e.get("bad-ttl"), 404, "not_found")
}

func TestHidden_Batch100OpsAndLimits(t *testing.T) {
	e := newEnv(t, nil)
	var sb strings.Builder
	sb.WriteString(`{"ops":[`)
	for i := 0; i < 25; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"op":"set","id":"k%02d","value":{"i":%d},"ttl_ms":-1}`, i, i)
	}
	for i := 0; i < 25; i++ {
		sb.WriteString(`,`)
		fmt.Fprintf(&sb, `{"op":"get","id":"k%02d"}`, i)
	}
	for i := 0; i < 25; i++ {
		sb.WriteString(`,`)
		fmt.Fprintf(&sb, `{"op":"set","id":"k%02d","value":{"i":%d},"ttl_ms":-1}`, i, i*2)
	}
	for i := 0; i < 25; i++ {
		sb.WriteString(`,`)
		fmt.Fprintf(&sb, `{"op":"get","id":"k%02d"}`, i)
	}
	sb.WriteString(`]}`)
	rec := e.req("POST", "/v1/sessions/batch", sb.String())
	expectStatus(t, rec, 200)
	var resp struct {
		Results []batchResultResp `json:"results"`
	}
	decodeInto(t, rec, &resp)
	if len(resp.Results) != 100 {
		t.Fatalf("results len = %d, want 100", len(resp.Results))
	}
	for i := 0; i < 100; i++ {
		if !resp.Results[i].OK {
			t.Fatalf("result[%d] not ok: %+v", i, resp.Results[i])
		}
	}
	for i := 0; i < 25; i++ {
		if !jsonEq(resp.Results[25+i].Value, []byte(fmt.Sprintf(`{"i":%d}`, i))) {
			t.Fatalf("first get %d = %s", i, resp.Results[25+i].Value)
		}
		if !jsonEq(resp.Results[75+i].Value, []byte(fmt.Sprintf(`{"i":%d}`, i*2))) {
			t.Fatalf("second get %d = %s", i, resp.Results[75+i].Value)
		}
	}
	rec = e.list("?prefix=k")
	expectStatus(t, rec, 200)
	var listResp struct {
		Items []sessionResp `json:"items"`
	}
	decodeInto(t, rec, &listResp)
	if len(listResp.Items) != 25 {
		t.Fatalf("list len = %d, want 25", len(listResp.Items))
	}
	for i, it := range listResp.Items {
		if it.ID != fmt.Sprintf("k%02d", i) || !jsonEq(it.Value, []byte(fmt.Sprintf(`{"i":%d}`, i*2))) {
			t.Fatalf("list[%d] = %s", i, it.ID)
		}
	}
	rec = e.req("POST", "/v1/sessions/batch", `{"ops":[]}`)
	expectStatus(t, rec, 200)
	var emptyBatch struct {
		Results []batchResultResp `json:"results"`
	}
	decodeInto(t, rec, &emptyBatch)
	if len(emptyBatch.Results) != 0 {
		t.Fatalf("empty ops results = %d, want 0 (body %s)", len(emptyBatch.Results), rec.Body.String())
	}
	many := `{"ops":[` + strings.Repeat(`{"op":"delete","id":"x"},`, store.MaxBatchOps) + `{"op":"delete","id":"x"}]}`
	expectError(t, e.req("POST", "/v1/sessions/batch", many), 400, "too_many_ops")
	expectError(t, e.req("POST", "/v1/sessions/batch", `{"ops":[`), 400, "invalid_body")
	expectError(t, e.req("POST", "/v1/sessions/batch", `{}`), 400, "invalid_body")
	expectError(t, e.req("POST", "/v1/sessions/batch", `{"ops":null}`), 400, "invalid_body")
	st := e.stats()
	if st.Sets != 0 || st.Gets != 0 || st.Items != 25 || st.Evictions != 0 {
		t.Fatalf("stats after batch = %+v", st)
	}
}

func TestHidden_FetchMissLoadsOnceAndCaches(t *testing.T) {
	var calls atomic.Int64
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		n := calls.Add(1)
		return json.RawMessage(fmt.Sprintf(`{"source":"loader","id":%q,"n":%d}`, id, n)), nil
	}
	e := newEnv(t, loader)
	rec := e.fetch("f1", 1000, 0)
	expectStatus(t, rec, 200)
	var fr fetchResp
	decodeInto(t, rec, &fr)
	if !fr.Loaded || fr.ExpiresAt != fmtExp(testStart.Add(time.Second)) {
		t.Fatalf("first fetch = %+v", fr)
	}
	if !jsonEq(fr.Value, []byte(`{"source":"loader","id":"f1","n":1}`)) {
		t.Fatalf("first fetch value = %s", fr.Value)
	}
	if calls.Load() != 1 {
		t.Fatalf("loader calls = %d, want 1", calls.Load())
	}
	rec = e.fetch("f1", 1000, 0)
	expectStatus(t, rec, 200)
	var fr2 fetchResp
	decodeInto(t, rec, &fr2)
	if fr2.Loaded || !jsonEq(fr2.Value, fr.Value) || fr2.ExpiresAt != fr.ExpiresAt {
		t.Fatalf("second fetch = %+v", fr2)
	}
	e.clk.Advance(999 * time.Millisecond)
	rec = e.fetch("f1", 1000, 0)
	expectStatus(t, rec, 200)
	decodeInto(t, rec, &fr2)
	if fr2.Loaded || calls.Load() != 1 {
		t.Fatalf("fetch before expiry: loaded=%v calls=%d", fr2.Loaded, calls.Load())
	}
	e.clk.Advance(time.Millisecond)
	rec = e.fetch("f1", 1000, 0)
	expectStatus(t, rec, 200)
	var fr3 fetchResp
	decodeInto(t, rec, &fr3)
	if !fr3.Loaded || calls.Load() != 2 {
		t.Fatalf("fetch at expiry: loaded=%v calls=%d", fr3.Loaded, calls.Load())
	}
	if !jsonEq(fr3.Value, []byte(`{"source":"loader","id":"f1","n":2}`)) || fr3.ExpiresAt != fmtExp(testStart.Add(2*time.Second)) {
		t.Fatalf("reloaded fetch = %+v", fr3)
	}
}

func TestHidden_FetchExpiredTriggersReload(t *testing.T) {
	var calls atomic.Int64
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		n := calls.Add(1)
		return json.RawMessage(fmt.Sprintf(`{"loaded":%d}`, n)), nil
	}
	e := newEnv(t, loader)
	expectStatus(t, e.put("f2", `"stale"`, 50), 200)
	e.clk.Advance(50 * time.Millisecond)
	rec := e.fetch("f2", -1, 0)
	expectStatus(t, rec, 200)
	var fr fetchResp
	decodeInto(t, rec, &fr)
	if !fr.Loaded || calls.Load() != 1 || !jsonEq(fr.Value, []byte(`{"loaded":1}`)) || fr.ExpiresAt != "" {
		t.Fatalf("fetch expired = %+v calls=%d", fr, calls.Load())
	}
	rec = e.get("f2")
	expectStatus(t, rec, 200)
	var sr sessionResp
	decodeInto(t, rec, &sr)
	if !jsonEq(sr.Value, []byte(`{"loaded":1}`)) || sr.ExpiresAt != "" {
		t.Fatalf("get after reload = %s", rec.Body.String())
	}
}

func TestHidden_FetchLoaderError(t *testing.T) {
	var calls atomic.Int64
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("backend down")
		}
		return json.RawMessage(`{"ok":true}`), nil
	}
	e := newEnv(t, loader)
	expectError(t, e.fetch("err1", -1, 0), 502, "loader_failed")
	st := e.stats()
	if st.Items != 0 || st.Gets != 0 || st.Sets != 0 || st.Hits != 0 || st.Misses != 0 {
		t.Fatalf("stats after loader error = %+v", st)
	}
	rec := e.fetch("err1", -1, 0)
	expectStatus(t, rec, 200)
	var fr fetchResp
	decodeInto(t, rec, &fr)
	if !fr.Loaded || !jsonEq(fr.Value, []byte(`{"ok":true}`)) || calls.Load() != 2 {
		t.Fatalf("second fetch = %+v calls=%d", fr, calls.Load())
	}
	expectStatus(t, e.get("err1"), 200)
}

func TestHidden_FetchDifferentKeysParallel(t *testing.T) {
	var calls, active, maxActive atomic.Int64
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		calls.Add(1)
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if loaderMS > 0 {
			started <- struct{}{}
			select {
			case <-release:
			case <-time.After(5 * time.Second):
			}
			time.Sleep(time.Duration(loaderMS) * time.Millisecond)
		}
		active.Add(-1)
		return json.RawMessage(fmt.Sprintf(`{"id":%q}`, id)), nil
	}
	e := newEnv(t, loader)
	ids := []string{"par-1", "par-2", "par-3", "par-4"}
	start := make(chan struct{})
	recs := make([]*httptest.ResponseRecorder, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			<-start
			recs[i] = e.fetch(id, -1, 120)
		}(i, id)
	}
	close(start)
	deadline := time.Now().Add(3 * time.Second)
	for got := 0; got < len(ids); {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		select {
		case <-started:
			got++
		case <-time.After(remaining):
			got = len(ids)
		}
	}
	close(release)
	wg.Wait()
	if calls.Load() != int64(len(ids)) {
		t.Fatalf("loader calls = %d, want %d", calls.Load(), len(ids))
	}
	if maxActive.Load() < int64(len(ids)) {
		t.Fatalf("max concurrent loaders = %d, want %d (different keys must not serialize)", maxActive.Load(), len(ids))
	}
	for i, rec := range recs {
		expectStatus(t, rec, 200)
		var fr fetchResp
		decodeInto(t, rec, &fr)
		if !fr.Loaded || !jsonEq(fr.Value, []byte(fmt.Sprintf(`{"id":%q}`, ids[i]))) {
			t.Fatalf("fetch %s = %+v", ids[i], fr)
		}
	}
}

func TestHidden_FetchDoesNotChangeGetStats(t *testing.T) {
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		return json.RawMessage(`{"loaded":true}`), nil
	}
	e := newEnv(t, loader)
	expectStatus(t, e.put("k", `1`, -1), 200)
	expectStatus(t, e.get("k"), 200)
	rec := e.fetch("k", -1, 0)
	expectStatus(t, rec, 200)
	var fr fetchResp
	decodeInto(t, rec, &fr)
	if fr.Loaded {
		t.Fatalf("fetch hit loaded = true")
	}
	rec = e.fetch("newkey", -1, 0)
	expectStatus(t, rec, 200)
	decodeInto(t, rec, &fr)
	if !fr.Loaded {
		t.Fatalf("fetch miss loaded = false")
	}
	st := e.stats()
	if st.Gets != 1 || st.Hits != 1 || st.Misses != 0 || st.Sets != 1 || st.Items != 2 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestHidden_ConcurrentMixedWorkloadInvariants(t *testing.T) {
	e := newEnv(t, nil)
	expectStatus(t, e.put("shared", `{"fixed":true}`, -1), 200)
	const workers = 16
	const keysPer = 5
	const iters = 80
	errCh := make(chan string, 64)
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			last := make(map[int]json.RawMessage)
			for i := 0; i < iters; i++ {
				k := i % keysPer
				id := fmt.Sprintf("w%02d-k%d", g, k)
				val := json.RawMessage(fmt.Sprintf(`{"g":%d,"k":%d,"i":%d}`, g, k, i))
				rec := e.req("PUT", "/v1/sessions/"+id, fmt.Sprintf(`{"value":%s,"ttl_ms":-1}`, val))
				if rec.Code != 200 {
					errCh <- fmt.Sprintf("put %s = %d", id, rec.Code)
					return
				}
				last[k] = val
				rec = e.req("GET", "/v1/sessions/"+id, "")
				if rec.Code != 200 {
					errCh <- fmt.Sprintf("get %s = %d", id, rec.Code)
					return
				}
				var sr sessionResp
				if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil {
					errCh <- "decode: " + err.Error()
					return
				}
				if !jsonEq(sr.Value, val) {
					errCh <- fmt.Sprintf("get %s value mismatch: %s != %s", id, sr.Value, val)
					return
				}
				if i%7 == 0 {
					if rec := e.del(id); rec.Code != 204 {
						errCh <- fmt.Sprintf("delete %s = %d", id, rec.Code)
						return
					}
					if rec := e.req("GET", "/v1/sessions/"+id, ""); rec.Code != 404 {
						errCh <- fmt.Sprintf("get after delete %s = %d", id, rec.Code)
						return
					}
					val2 := json.RawMessage(fmt.Sprintf(`{"g":%d,"k":%d,"i":%d,"v":2}`, g, k, i))
					if rec := e.req("PUT", "/v1/sessions/"+id, fmt.Sprintf(`{"value":%s,"ttl_ms":-1}`, val2)); rec.Code != 200 {
						errCh <- fmt.Sprintf("reput %s = %d", id, rec.Code)
						return
					}
					last[k] = val2
				}
				if i%5 == 0 {
					if rec := e.touch(id, 60000); rec.Code != 200 {
						errCh <- fmt.Sprintf("touch %s = %d", id, rec.Code)
						return
					}
				}
				if i%11 == 0 {
					rec := e.req("GET", "/v1/sessions/shared", "")
					if rec.Code != 200 {
						errCh <- fmt.Sprintf("get shared = %d", rec.Code)
						return
					}
					var sr sessionResp
					_ = json.Unmarshal(rec.Body.Bytes(), &sr)
					if !jsonEq(sr.Value, []byte(`{"fixed":true}`)) {
						errCh <- "shared value mismatch"
						return
					}
				}
			}
			for k := 0; k < keysPer; k++ {
				id := fmt.Sprintf("w%02d-k%d", g, k)
				rec := e.req("GET", "/v1/sessions/"+id, "")
				if rec.Code != 200 {
					errCh <- fmt.Sprintf("final get %s = %d", id, rec.Code)
					return
				}
				var sr sessionResp
				_ = json.Unmarshal(rec.Body.Bytes(), &sr)
				if !jsonEq(sr.Value, last[k]) {
					errCh <- fmt.Sprintf("final %s value mismatch: %s != %s", id, sr.Value, last[k])
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
	st := e.stats()
	if st.Items != workers*keysPer+1 {
		t.Fatalf("items = %d, want %d", st.Items, workers*keysPer+1)
	}
	if st.Gets != st.Hits+st.Misses {
		t.Fatalf("gets=%d hits=%d misses=%d", st.Gets, st.Hits, st.Misses)
	}
	if st.Expired != 0 || st.Evictions != 0 {
		t.Fatalf("expired=%d evictions=%d, want 0", st.Expired, st.Evictions)
	}
}

func TestHidden_ConcurrentExpiryNoStaleRead(t *testing.T) {
	e := newEnv(t, nil)
	const nkeys = 32
	keys := make([]string, nkeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("exp-%02d", i)
		expectStatus(t, e.put(keys[i], fmt.Sprintf(`{"i":%d}`, i), 50), 200)
	}
	wave := func(want int) {
		var wg sync.WaitGroup
		errCh := make(chan string, 64)
		start := make(chan struct{})
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start
				for j := 0; j < 2; j++ {
					idx := g*2 + j
					rec := e.get(keys[idx])
					if rec.Code != want {
						errCh <- fmt.Sprintf("get %s = %d, want %d", keys[idx], rec.Code, want)
						return
					}
					if want == 200 {
						var sr sessionResp
						_ = json.Unmarshal(rec.Body.Bytes(), &sr)
						var m map[string]int
						if err := json.Unmarshal(sr.Value, &m); err != nil || m["i"] != idx {
							errCh <- fmt.Sprintf("wrong value for %s: %s", keys[idx], sr.Value)
							return
						}
					}
				}
			}(g)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}
	}
	wave(200)
	e.clk.Advance(60 * time.Millisecond)
	wave(404)
}

func TestHidden_ConcurrentFetchAndPutNoRace(t *testing.T) {
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		if loaderMS > 0 {
			time.Sleep(time.Duration(loaderMS) * time.Millisecond)
		}
		return json.RawMessage(`{"from":"loader"}`), nil
	}
	e := newEnv(t, loader)
	errCh := make(chan string, 64)
	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				switch g % 3 {
				case 0:
					rec := e.fetch("race-key", -1, 2)
					if rec.Code != 200 {
						errCh <- fmt.Sprintf("fetch = %d %s", rec.Code, rec.Body.String())
						return
					}
				case 1:
					rec := e.put("race-key", fmt.Sprintf(`{"v":%d}`, i), -1)
					if rec.Code != 200 {
						errCh <- fmt.Sprintf("put = %d", rec.Code)
						return
					}
				default:
					rec := e.get("race-key")
					if rec.Code != 200 && rec.Code != 404 {
						errCh <- fmt.Sprintf("get = %d", rec.Code)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
	rec := e.get("race-key")
	expectStatus(t, rec, 200)
}

func TestHidden_ErrorPaths(t *testing.T) {
	e := newEnv(t, nil)
	longID := strings.Repeat("a", 65)
	cases := []struct {
		name, method, target, body string
		status                     int
		code                       string
	}{
		{"malformed json", "PUT", "/v1/sessions/ok", "{bad", 400, "invalid_body"},
		{"wrong field type", "PUT", "/v1/sessions/ok", `{"value":1,"ttl_ms":"x"}`, 400, "invalid_body"},
		{"missing value", "PUT", "/v1/sessions/ok", `{"ttl_ms":5}`, 400, "invalid_value"},
		{"ttl too small", "PUT", "/v1/sessions/ok", `{"value":1,"ttl_ms":-2}`, 400, "invalid_ttl"},
		{"ttl too large", "PUT", "/v1/sessions/ok", `{"value":1,"ttl_ms":315360000001}`, 400, "invalid_ttl"},
		{"bad id put", "PUT", "/v1/sessions/bad@id", `{"value":1,"ttl_ms":1}`, 400, "invalid_id"},
		{"long id put", "PUT", "/v1/sessions/" + longID, `{"value":1,"ttl_ms":1}`, 400, "invalid_id"},
		{"bad id get", "GET", "/v1/sessions/bad@id", "", 400, "invalid_id"},
		{"long id get", "GET", "/v1/sessions/" + longID, "", 400, "invalid_id"},
		{"empty id get", "GET", "/v1/sessions/", "", 400, "invalid_id"},
		{"empty id post", "POST", "/v1/sessions/", "", 405, "method_not_allowed"},
		{"bad id delete", "DELETE", "/v1/sessions/bad@id", "", 400, "invalid_id"},
		{"touch bad ttl", "POST", "/v1/sessions/ok/touch", `{"ttl_ms":-2}`, 400, "invalid_ttl"},
		{"touch bad json", "POST", "/v1/sessions/ok/touch", "{bad", 400, "invalid_body"},
		{"touch missing", "POST", "/v1/sessions/missing/touch", `{"ttl_ms":10}`, 404, "not_found"},
		{"fetch negative loader", "POST", "/v1/sessions/ok/fetch", `{"loader_ms":-1}`, 400, "invalid_loader_ms"},
		{"fetch huge loader", "POST", "/v1/sessions/ok/fetch", `{"loader_ms":5001}`, 400, "invalid_loader_ms"},
		{"fetch bad ttl", "POST", "/v1/sessions/ok/fetch", `{"ttl_ms":-2}`, 400, "invalid_ttl"},
		{"limit negative", "GET", "/v1/sessions?limit=-1", "", 400, "invalid_limit"},
		{"limit non-int", "GET", "/v1/sessions?limit=abc", "", 400, "invalid_limit"},
		{"limit too large", "GET", "/v1/sessions?limit=10001", "", 400, "invalid_limit"},
		{"batch malformed", "POST", "/v1/sessions/batch", `{"ops":[`, 400, "invalid_body"},
		{"batch missing ops", "POST", "/v1/sessions/batch", `{}`, 400, "invalid_body"},
		{"batch null ops", "POST", "/v1/sessions/batch", `{"ops":null}`, 400, "invalid_body"},
		{"put on batch path", "PUT", "/v1/sessions/batch", `{"value":1,"ttl_ms":1}`, 405, "method_not_allowed"},
		{"post on session", "POST", "/v1/sessions/ok", "", 405, "method_not_allowed"},
		{"put on touch", "PUT", "/v1/sessions/ok/touch", "", 405, "method_not_allowed"},
		{"get on batch", "GET", "/v1/sessions/batch", "", 405, "method_not_allowed"},
		{"delete on collection", "DELETE", "/v1/sessions", "", 405, "method_not_allowed"},
		{"unknown path", "GET", "/v1/unknown", "", 404, "not_found"},
		{"unknown action", "GET", "/v1/sessions/ok/unknown", "", 404, "not_found"},
		{"extra segments", "GET", "/v1/sessions/ok/extra/extra", "", 404, "not_found"},
	}
	for _, tc := range cases {
		rec := e.req(tc.method, tc.target, tc.body)
		if rec.Code != tc.status {
			t.Errorf("%s: %s %s status = %d, want %d (%s)", tc.name, tc.method, tc.target, rec.Code, tc.status, rec.Body.String())
			continue
		}
		var m map[string]string
		decodeInto(t, rec, &m)
		if m["error"] != tc.code {
			t.Errorf("%s: error = %q, want %q", tc.name, m["error"], tc.code)
		}
	}
	rec := e.req("POST", "/v1/sessions/batch", `{"ops":[]}`)
	expectStatus(t, rec, 200)
	var emptyBatch struct {
		Results []batchResultResp `json:"results"`
	}
	decodeInto(t, rec, &emptyBatch)
	if len(emptyBatch.Results) != 0 {
		t.Fatalf("empty batch results = %d, want 0 (body %s)", len(emptyBatch.Results), rec.Body.String())
	}
	big := `{"value":"` + strings.Repeat("x", httpapi.MaxBodyBytes+10) + `","ttl_ms":1}`
	expectError(t, e.req("PUT", "/v1/sessions/big", big), 413, "body_too_large")
	bigBatch := `{"ops":[{"op":"set","id":"x","value":"` + strings.Repeat("y", httpapi.MaxBodyBytes+10) + `"}]}`
	expectError(t, e.req("POST", "/v1/sessions/batch", bigBatch), 413, "body_too_large")
}

func TestHidden_JanitorStopsOnCancel(t *testing.T) {
	e := newEnv(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	e.st.StartJanitor(ctx, 10*time.Millisecond)
	expectStatus(t, e.put("j1", `1`, 100), 200)
	e.clk.Advance(200 * time.Millisecond)
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := e.stats()
		if st.Evictions >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("janitor did not sweep expired entry; stats = %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	stable := 0
	last := e.clk.Calls()
	deadline = time.Now().Add(3 * time.Second)
	for {
		time.Sleep(25 * time.Millisecond)
		cur := e.clk.Calls()
		if cur == last {
			stable++
			if stable >= 6 {
				break
			}
		} else {
			stable = 0
			last = cur
		}
		if time.Now().After(deadline) {
			t.Fatalf("janitor still running after cancel: clock calls keep growing (last %d)", cur)
		}
	}
}

func TestHidden_SweepRemovesExpiredAndKeepsLive(t *testing.T) {
	e := newEnv(t, nil)
	expectStatus(t, e.put("live-never", `1`, -1), 200)
	expectStatus(t, e.put("live-long", `2`, 1000), 200)
	expectStatus(t, e.put("dead-1", `3`, 50), 200)
	expectStatus(t, e.put("dead-2", `4`, 50), 200)
	e.clk.Advance(100 * time.Millisecond)
	if n := e.st.Sweep(); n != 2 {
		t.Fatalf("sweep = %d, want 2", n)
	}
	expectError(t, e.get("dead-1"), 404, "not_found")
	expectError(t, e.get("dead-2"), 404, "not_found")
	expectStatus(t, e.get("live-never"), 200)
	expectStatus(t, e.get("live-long"), 200)
	st := e.stats()
	if st.Items != 2 || st.Expired != 0 || st.Evictions != 2 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestHidden_StatsAfterGetExpiredAndSweepConverges(t *testing.T) {
	e := newEnv(t, nil)
	for _, id := range []string{"c1", "c2", "c3"} {
		expectStatus(t, e.put(id, `1`, 50), 200)
	}
	e.clk.Advance(60 * time.Millisecond)
	expectError(t, e.get("c1"), 404, "not_found")
	e.st.Sweep()
	st := e.stats()
	if st.Items != 0 || st.Expired != 0 || st.Evictions != 3 {
		t.Fatalf("stats after get+sweep = %+v, want items=0 expired=0 evictions=3", st)
	}
	expectError(t, e.get("c2"), 404, "not_found")
	expectError(t, e.get("c3"), 404, "not_found")
	st = e.stats()
	if st.Gets != 3 || st.Hits != 0 || st.Misses != 3 || st.Evictions != 3 {
		t.Fatalf("final stats = %+v", st)
	}
}

func TestHidden_FetchCoalescesConcurrentSameKey(t *testing.T) {
	var calls atomic.Int64
	loader := func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
		n := calls.Add(1)
		if loaderMS > 0 {
			time.Sleep(time.Duration(loaderMS) * time.Millisecond)
		}
		return json.RawMessage(fmt.Sprintf(`{"id":%q,"load":%d}`, id, n)), nil
	}
	e := newEnv(t, loader)
	const n = 50
	start := make(chan struct{})
	recs := make([]*httptest.ResponseRecorder, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			recs[i] = e.fetch("coalesce-key", -1, 60)
		}(i)
	}
	close(start)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("loader calls = %d, want 1", got)
	}
	loadedTrue := 0
	var firstVal json.RawMessage
	for i, rec := range recs {
		if rec.Code != 200 {
			t.Fatalf("response %d status = %d %s", i, rec.Code, rec.Body.String())
		}
		var fr fetchResp
		if err := json.Unmarshal(rec.Body.Bytes(), &fr); err != nil {
			t.Fatalf("decode %d: %v", i, err)
		}
		if fr.Loaded {
			loadedTrue++
		}
		if fr.ExpiresAt != "" {
			t.Fatalf("response %d expires_at = %q, want empty", i, fr.ExpiresAt)
		}
		if i == 0 {
			firstVal = fr.Value
		} else if !jsonEq(fr.Value, firstVal) {
			t.Fatalf("value mismatch at %d: %s vs %s", i, fr.Value, firstVal)
		}
	}
	if loadedTrue != 1 {
		t.Fatalf("loaded=true count = %d, want 1", loadedTrue)
	}
	if !jsonEq(firstVal, []byte(`{"id":"coalesce-key","load":1}`)) {
		t.Fatalf("value = %s", firstVal)
	}
}

type nopWriter struct {
	hdr    http.Header
	status int
	n      int
}

func newNopWriter() *nopWriter { return &nopWriter{hdr: make(http.Header, 2)} }

func (w *nopWriter) Header() http.Header         { return w.hdr }
func (w *nopWriter) WriteHeader(code int)        { w.status = code }
func (w *nopWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }
func (w *nopWriter) reset()                      { w.status = 0; w.n = 0 }

func TestHidden_GetAllocBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation budget is measured without -race")
	}
	e := newEnv(t, nil)
	for i := 0; i < 64; i++ {
		id := fmt.Sprintf("alloc-%02d", i)
		expectStatus(t, e.put(id, fmt.Sprintf(`{"n":%d,"pad":"xxxxxxxxxxxxxxxx"}`, i), -1), 200)
	}
	req := httptest.NewRequest("GET", "/v1/sessions/alloc-07", nil)
	w := newNopWriter()
	run := func() {
		w.reset()
		e.h.ServeHTTP(w, req)
	}
	run()
	if w.status != 200 || w.n == 0 {
		t.Fatalf("warmup status=%d n=%d", w.status, w.n)
	}
	allocs := testing.AllocsPerRun(200, run)
	if allocs > 6 {
		t.Fatalf("GET hit allocs/op = %.1f, budget <= 6", allocs)
	}
}

func TestHidden_ListClockCallsBounded(t *testing.T) {
	e := newEnv(t, nil)
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("list-%04d", i)
		expectStatus(t, e.put(id, `{"n":1}`, 60000), 200)
	}
	e.clk.ResetCalls()
	rec := e.list("")
	expectStatus(t, rec, 200)
	calls := e.clk.Calls()
	if calls > 4 {
		t.Fatalf("List on 1000 items read the clock %d times, budget <= 4", calls)
	}
	var resp struct {
		Items []sessionResp `json:"items"`
	}
	decodeInto(t, rec, &resp)
	if len(resp.Items) != 1000 {
		t.Fatalf("list items = %d, want 1000", len(resp.Items))
	}
}

func TestHidden_StatsClockCallsBounded(t *testing.T) {
	e := newEnv(t, nil)
	for i := 0; i < 2000; i++ {
		id := fmt.Sprintf("stat-%04d", i)
		expectStatus(t, e.put(id, `{"n":1}`, 60000), 200)
	}
	e.clk.ResetCalls()
	st := e.st.Stats()
	calls := e.clk.Calls()
	if calls > 4 {
		t.Fatalf("Stats on 2000 items read the clock %d times, budget <= 4", calls)
	}
	if st.Items != 2000 || st.Expired != 0 {
		t.Fatalf("stats = %+v, want items=2000 expired=0", st)
	}
}
