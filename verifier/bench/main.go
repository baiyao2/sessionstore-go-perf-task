// Command verifierbench is the protected benchmark harness for the
// sessionstore performance task. It links both the baseline implementation
// (compiled from the protected baseline copy under
// verifierbench/baselineimpl) and the submission implementation into one
// binary, then runs every benchmark as alternating baseline/submission rounds
// so that machine load drift affects both sides equally. Every timed loop feeds
// a checksum so the compiler cannot eliminate the calls under test.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bclock "sessionstore/verifierbench/baselineimpl/clock"
	bhttpapi "sessionstore/verifierbench/baselineimpl/httpapi"
	bstore "sessionstore/verifierbench/baselineimpl/store"

	"sessionstore/internal/clock"
	"sessionstore/internal/httpapi"
	"sessionstore/internal/store"
)

const benchTTLMS = 600000

var runPrefix = "run"

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

type metric struct {
	Name        string    `json:"name"`
	NsPerOp     float64   `json:"ns_per_op"`
	AllocsPerOp float64   `json:"allocs_per_op"`
	BytesPerOp  float64   `json:"bytes_per_op"`
	OpsPerSec   float64   `json:"ops_per_sec,omitempty"`
	Checksum    uint64    `json:"checksum"`
	ChecksumOK  bool      `json:"checksum_ok"`
	Rounds      []float64 `json:"rounds,omitempty"`
}

type report struct {
	GoVersion       string            `json:"go_version"`
	GOMAXPROCS      int               `json:"gomaxprocs"`
	GOGC            string            `json:"gogc"`
	OK              bool              `json:"ok"`
	Metrics         map[string]metric `json:"metrics"`
	BaselineMetrics map[string]metric `json:"baseline_metrics"`
	Errors          []string          `json:"errors,omitempty"`
}

const (
	fnvOffset = 1469598103934665603
	fnvPrime  = 1099511628211
	sigWindow = 16
)

type discardWriter struct {
	hdr    http.Header
	status int
	n      int
	prefix [sigWindow]byte
	plen   int
	tail   [sigWindow]byte
	tlen   int
}

func newDiscardWriter() *discardWriter { return &discardWriter{hdr: make(http.Header, 2)} }

func (d *discardWriter) Header() http.Header  { return d.hdr }
func (d *discardWriter) WriteHeader(code int) { d.status = code }
func (d *discardWriter) Write(p []byte) (int, error) {
	if d.plen < sigWindow {
		k := copy(d.prefix[d.plen:], p)
		d.plen += k
	}
	if len(p) >= sigWindow {
		copy(d.tail[:], p[len(p)-sigWindow:])
		d.tlen = sigWindow
	} else if len(p) > 0 {
		shift := d.tlen + len(p) - sigWindow
		if shift > 0 {
			copy(d.tail[:], d.tail[shift:d.tlen])
			d.tlen -= shift
		}
		copy(d.tail[d.tlen:], p)
		d.tlen += len(p)
	}
	d.n += len(p)
	return len(p), nil
}
func (d *discardWriter) reset() { d.status = 0; d.n = 0; d.plen = 0; d.tlen = 0 }
func (d *discardWriter) sig() uint64 {
	h := uint64(fnvOffset)
	for i := 0; i < d.plen; i++ {
		h ^= uint64(d.prefix[i])
		h *= fnvPrime
	}
	for i := 0; i < d.tlen; i++ {
		h ^= uint64(d.tail[i])
		h *= fnvPrime
	}
	return h ^ uint64(d.status)*131 + uint64(d.n)*17
}

type storeAPI interface {
	Put(id string, value json.RawMessage, ttlMS int) (time.Time, error)
	Sweep() int
}

type subStore struct{ *store.Store }
type baseStore struct{ *bstore.Store }

type impl struct {
	name    string
	newPair func() (storeAPI, http.Handler)
	newFake func() (storeAPI, http.Handler, func(time.Duration))
}

var baseImpl = impl{
	name: "baseline",
	newPair: func() (storeAPI, http.Handler) {
		st := bstore.New(bclock.Real{}, bstore.Options{DefaultTTL: 60 * time.Second})
		return baseStore{st}, bhttpapi.New(st)
	},
	newFake: func() (storeAPI, http.Handler, func(time.Duration)) {
		clk := bclock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		st := bstore.New(clk, bstore.Options{DefaultTTL: 30 * time.Second})
		return baseStore{st}, bhttpapi.New(st), clk.Advance
	},
}

var subImpl = impl{
	name: "submission",
	newPair: func() (storeAPI, http.Handler) {
		st := store.New(clock.Real{}, store.Options{DefaultTTL: 60 * time.Second})
		return subStore{st}, httpapi.New(st)
	},
	newFake: func() (storeAPI, http.Handler, func(time.Duration)) {
		clk := clock.NewFake(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		st := store.New(clk, store.Options{DefaultTTL: 30 * time.Second})
		return subStore{st}, httpapi.New(st), clk.Advance
	},
}

func prefill(st storeAPI, prefix string, n int) []string {
	keys := make([]string, n)
	val := json.RawMessage(`{"v":1}`)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s-%05d", prefix, i)
		keys[i] = id
		if _, err := st.Put(id, val, benchTTLMS); err != nil {
			panic(err)
		}
	}
	return keys
}

func getReqs(keys []string) []*http.Request {
	reqs := make([]*http.Request, len(keys))
	for i, k := range keys {
		reqs[i] = httptest.NewRequest("GET", "/v1/sessions/"+k, nil)
	}
	return reqs
}

func validateGet(h http.Handler, id string) error {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/sessions/"+id, nil))
	if rec.Code != 200 {
		return fmt.Errorf("GET %s status %d", id, rec.Code)
	}
	var m struct {
		ID    string          `json:"id"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		return fmt.Errorf("GET %s decode: %v", id, err)
	}
	if m.ID != id || len(m.Value) == 0 {
		return fmt.Errorf("GET %s bad payload %s", id, rec.Body.String())
	}
	return nil
}

func validateGetValue(h http.Handler, id, want string) error {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/sessions/"+id, nil))
	if rec.Code != 200 {
		return fmt.Errorf("GET %s status %d", id, rec.Code)
	}
	var m struct {
		ID    string          `json:"id"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		return fmt.Errorf("GET %s decode: %v", id, err)
	}
	if m.ID != id {
		return fmt.Errorf("GET %s returned id %q", id, m.ID)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, m.Value); err != nil {
		return fmt.Errorf("GET %s value: %v", id, err)
	}
	if compact.String() != want {
		return fmt.Errorf("GET %s value = %s, want %s", id, compact.String(), want)
	}
	return nil
}

func semanticChecks(im impl, errs *[]string) {
	_, h, advance := im.newFake()
	id := runPrefix + "-sem-" + im.name
	do := func(method, target, body string) *httptest.ResponseRecorder {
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
	if rec := do("PUT", "/v1/sessions/"+id, `{"value":{"v":1},"ttl_ms":100}`); rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("semantic[%s]: PUT status %d", im.name, rec.Code))
	}
	advance(99 * time.Millisecond)
	if rec := do("GET", "/v1/sessions/"+id, ""); rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("semantic[%s]: GET at 99ms status %d, want 200", im.name, rec.Code))
	}
	advance(time.Millisecond)
	if rec := do("GET", "/v1/sessions/"+id, ""); rec.Code != 404 {
		*errs = append(*errs, fmt.Sprintf("semantic[%s]: GET at 100ms status %d, want 404", im.name, rec.Code))
	}
	rec := do("GET", "/v1/stats", "")
	var stResp struct {
		Items  int   `json:"items"`
		Gets   int64 `json:"gets"`
		Hits   int64 `json:"hits"`
		Misses int64 `json:"misses"`
		Sets   int64 `json:"sets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stResp); err != nil {
		*errs = append(*errs, fmt.Sprintf("semantic[%s]: stats decode: %v", im.name, err))
	} else if stResp.Gets != 2 || stResp.Hits != 1 || stResp.Misses != 1 || stResp.Sets != 1 || stResp.Items != 0 {
		*errs = append(*errs, fmt.Sprintf("semantic[%s]: stats = %+v, want gets=2 hits=1 misses=1 sets=1 items=0", im.name, stResp))
	}
}

func measureAllocs(step func(), runs int) (float64, float64) {
	runtime.GC()
	var m1, m2 runtime.MemStats
	runtime.ReadMemStats(&m1)
	for i := 0; i < runs; i++ {
		step()
	}
	runtime.ReadMemStats(&m2)
	return float64(m2.Mallocs-m1.Mallocs) / float64(runs), float64(m2.TotalAlloc-m1.TotalAlloc) / float64(runs)
}

func minf(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func measureAllocsPair(baseStep, subStep func(), runs int) (float64, float64, float64, float64) {
	ba1, bb1 := measureAllocs(baseStep, runs)
	sa1, sb1 := measureAllocs(subStep, runs)
	ba2, bb2 := measureAllocs(baseStep, runs)
	sa2, sb2 := measureAllocs(subStep, runs)
	return minf(ba1, ba2), minf(bb1, bb2), minf(sa1, sa2), minf(sb1, sb2)
}

func probeChunk(step func()) int {
	for i := 0; i < 3; i++ {
		step()
	}
	const probe = 20
	t0 := time.Now()
	for i := 0; i < probe; i++ {
		step()
	}
	est := time.Duration(0)
	if el := time.Since(t0); el > 0 {
		est = el / probe
	}
	if est < 50*time.Nanosecond {
		est = 50 * time.Nanosecond
	}
	if est > 10*time.Millisecond {
		est = 10 * time.Millisecond
	}
	chunk := int(time.Millisecond / est)
	if chunk < 16 {
		chunk = 16
	}
	if chunk > 100000 {
		chunk = 100000
	}
	return chunk
}

func runTimedRound(step func(), chunk int, target time.Duration) float64 {
	t0 := time.Now()
	n := 0
	for {
		for i := 0; i < chunk; i++ {
			step()
			n++
		}
		if time.Since(t0) >= target {
			break
		}
	}
	el := time.Since(t0)
	for el <= 0 {
		for i := 0; i < chunk*8; i++ {
			step()
			n++
		}
		el = time.Since(t0)
	}
	return float64(el.Nanoseconds()) / float64(n)
}

func measureSeqPair(baseStep, subStep func(), rounds int, target time.Duration) (float64, float64, []float64, []float64) {
	baseChunk := probeChunk(baseStep)
	subChunk := probeChunk(subStep)
	runTimedRound(baseStep, baseChunk, 10*time.Millisecond)
	runTimedRound(subStep, subChunk, 10*time.Millisecond)
	baseRounds := make([]float64, 0, rounds)
	subRounds := make([]float64, 0, rounds)
	for r := 0; r < rounds; r++ {
		if r%2 == 0 {
			baseRounds = append(baseRounds, runTimedRound(baseStep, baseChunk, target))
			subRounds = append(subRounds, runTimedRound(subStep, subChunk, target))
		} else {
			subRounds = append(subRounds, runTimedRound(subStep, subChunk, target))
			baseRounds = append(baseRounds, runTimedRound(baseStep, baseChunk, target))
		}
	}
	sort.Float64s(baseRounds)
	sort.Float64s(subRounds)
	return baseRounds[len(baseRounds)/2], subRounds[len(subRounds)/2], baseRounds, subRounds
}

func newMetric(name string, ns, allocs, bytesPer float64, checksum uint64, bad int64, rounds []float64) metric {
	return metric{
		Name: name, NsPerOp: ns, AllocsPerOp: allocs, BytesPerOp: bytesPer,
		Checksum: checksum, ChecksumOK: bad == 0 && checksum != 0, Rounds: rounds,
	}
}

func newParMetric(name string, out parOutcome) metric {
	return metric{Name: name, OpsPerSec: out.opsPerSec, ChecksumOK: out.checksumOK, Rounds: out.rounds}
}

type seqCtx struct {
	h        http.Handler
	keys     []string
	step     func()
	checksum uint64
	bad      int64
	post     func() error
}

func makeGetHitCtx(im impl, errs *[]string) *seqCtx {
	st, h := im.newPair()
	keys := prefill(st, "k-"+runPrefix+"-"+im.name, 10000)
	reqs := getReqs(keys)
	if err := validateGet(h, keys[0]); err != nil {
		*errs = append(*errs, "get_hit["+im.name+"]: "+err.Error())
	}
	c := &seqCtx{h: h, keys: keys}
	w := newDiscardWriter()
	idx := 0
	c.step = func() {
		req := reqs[idx]
		idx++
		if idx == len(reqs) {
			idx = 0
		}
		w.reset()
		h.ServeHTTP(w, req)
		c.checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			c.bad++
		}
	}
	c.post = func() error {
		for _, k := range []string{keys[0], keys[2500], keys[5000], keys[9999]} {
			if err := validateGetValue(h, k, `{"v":1}`); err != nil {
				return err
			}
		}
		return nil
	}
	return c
}

func benchGetHitPair(errs *[]string) (metric, metric) {
	cb := makeGetHitCtx(baseImpl, errs)
	cs := makeGetHitCtx(subImpl, errs)
	bNs, sNs, bRounds, sRounds := measureSeqPair(cb.step, cs.step, 3, 40*time.Millisecond)
	bAllocs, bBytes, sAllocs, sBytes := measureAllocsPair(cb.step, cs.step, 200)
	if err := cb.post(); err != nil {
		*errs = append(*errs, "get_hit[baseline] post-loop: "+err.Error())
	}
	if err := cs.post(); err != nil {
		*errs = append(*errs, "get_hit[submission] post-loop: "+err.Error())
	}
	return newMetric("get_hit", bNs, bAllocs, bBytes, cb.checksum, cb.bad, bRounds),
		newMetric("get_hit", sNs, sAllocs, sBytes, cs.checksum, cs.bad, sRounds)
}

func makeListCtx(im impl, errs *[]string) *seqCtx {
	st, h := im.newPair()
	keys := prefill(st, "list-"+runPrefix+"-"+im.name, 1000)
	req := httptest.NewRequest("GET", "/v1/sessions", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("list_1000[%s]: status %d", im.name, rec.Code))
	} else {
		var resp struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Items) != 1000 {
			*errs = append(*errs, fmt.Sprintf("list_1000[%s]: invalid response (err=%v items=%d)", im.name, err, len(resp.Items)))
		}
	}
	c := &seqCtx{h: h, keys: keys}
	w := newDiscardWriter()
	c.step = func() {
		w.reset()
		h.ServeHTTP(w, req)
		c.checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			c.bad++
		}
	}
	c.post = func() error {
		for _, k := range []string{keys[0], keys[999]} {
			if err := validateGetValue(h, k, `{"v":1}`); err != nil {
				return err
			}
		}
		return nil
	}
	return c
}

func benchList1000Pair(errs *[]string) (metric, metric) {
	cb := makeListCtx(baseImpl, errs)
	cs := makeListCtx(subImpl, errs)
	bNs, sNs, bRounds, sRounds := measureSeqPair(cb.step, cs.step, 3, 40*time.Millisecond)
	bAllocs, bBytes, sAllocs, sBytes := measureAllocsPair(cb.step, cs.step, 20)
	if err := cb.post(); err != nil {
		*errs = append(*errs, "list_1000[baseline] post-loop: "+err.Error())
	}
	if err := cs.post(); err != nil {
		*errs = append(*errs, "list_1000[submission] post-loop: "+err.Error())
	}
	return newMetric("list_1000", bNs, bAllocs, bBytes, cb.checksum, cb.bad, bRounds),
		newMetric("list_1000", sNs, sAllocs, sBytes, cs.checksum, cs.bad, sRounds)
}

func batchBody(prefix string) []byte {
	var sb strings.Builder
	sb.WriteString(`{"ops":[`)
	first := true
	add := func(s string) {
		if !first {
			sb.WriteByte(',')
		}
		first = false
		sb.WriteString(s)
	}
	for i := 0; i < 40; i++ {
		add(fmt.Sprintf(`{"op":"get","id":"%s-bk-%02d"}`, prefix, i))
	}
	for i := 0; i < 30; i++ {
		add(fmt.Sprintf(`{"op":"set","id":"%s-bk-%02d","value":{"n":%d},"ttl_ms":%d}`, prefix, i, i+1, benchTTLMS))
	}
	for i := 0; i < 20; i++ {
		add(fmt.Sprintf(`{"op":"set","id":"%s-bn-%02d","value":{"n":%d},"ttl_ms":%d}`, prefix, i, i, benchTTLMS))
	}
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf(`{"op":"get","id":"%s-missing-%02d"}`, prefix, i))
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}

func makeBatchCtx(im impl, errs *[]string) *seqCtx {
	st, h := im.newPair()
	prefix := "b-" + runPrefix + "-" + im.name
	val := json.RawMessage(`{"v":1}`)
	for i := 0; i < 50; i++ {
		if _, err := st.Put(fmt.Sprintf("%s-bk-%02d", prefix, i), val, benchTTLMS); err != nil {
			panic(err)
		}
	}
	body := batchBody(prefix)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/sessions/batch", bytes.NewReader(body)))
	if rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("batch_100[%s]: status %d", im.name, rec.Code))
	} else {
		var resp struct {
			Results []struct {
				OK bool `json:"ok"`
			} `json:"results"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Results) != 100 {
			*errs = append(*errs, fmt.Sprintf("batch_100[%s]: invalid response (err=%v n=%d)", im.name, err, len(resp.Results)))
		} else {
			okCount := 0
			for _, r := range resp.Results {
				if r.OK {
					okCount++
				}
			}
			if okCount != 90 {
				*errs = append(*errs, fmt.Sprintf("batch_100[%s]: ok count %d, want 90", im.name, okCount))
			}
		}
	}
	req := httptest.NewRequest("POST", "/v1/sessions/batch", nil)
	c := &seqCtx{h: h}
	w := newDiscardWriter()
	c.step = func() {
		req.Body = io.NopCloser(bytes.NewReader(body))
		w.reset()
		h.ServeHTTP(w, req)
		c.checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			c.bad++
		}
	}
	c.post = func() error {
		for _, chk := range []struct{ id, want string }{
			{prefix + "-bk-00", `{"n":1}`},
			{prefix + "-bk-29", `{"n":30}`},
			{prefix + "-bn-19", `{"n":19}`},
		} {
			if err := validateGetValue(h, chk.id, chk.want); err != nil {
				return err
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/sessions/"+prefix+"-missing-00", nil))
		if rec.Code != 404 {
			return fmt.Errorf("GET missing status %d, want 404", rec.Code)
		}
		return nil
	}
	return c
}

func benchBatch100Pair(errs *[]string) (metric, metric) {
	cb := makeBatchCtx(baseImpl, errs)
	cs := makeBatchCtx(subImpl, errs)
	bNs, sNs, bRounds, sRounds := measureSeqPair(cb.step, cs.step, 3, 40*time.Millisecond)
	bAllocs, bBytes, sAllocs, sBytes := measureAllocsPair(cb.step, cs.step, 20)
	if err := cb.post(); err != nil {
		*errs = append(*errs, "batch_100[baseline] post-loop: "+err.Error())
	}
	if err := cs.post(); err != nil {
		*errs = append(*errs, "batch_100[submission] post-loop: "+err.Error())
	}
	return newMetric("batch_100", bNs, bAllocs, bBytes, cb.checksum, cb.bad, bRounds),
		newMetric("batch_100", sNs, sAllocs, sBytes, cs.checksum, cs.bad, sRounds)
}

func makeStatsCtx(im impl, errs *[]string) *seqCtx {
	st, h := im.newPair()
	prefill(st, "st-"+runPrefix+"-"+im.name, 20000)
	req := httptest.NewRequest("GET", "/v1/stats", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("stats_20k[%s]: status %d", im.name, rec.Code))
	} else {
		var resp struct {
			Items int `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Items != 20000 {
			*errs = append(*errs, fmt.Sprintf("stats_20k[%s]: invalid response (err=%v items=%d)", im.name, err, resp.Items))
		}
	}
	c := &seqCtx{h: h}
	w := newDiscardWriter()
	c.step = func() {
		w.reset()
		h.ServeHTTP(w, req)
		c.checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			c.bad++
		}
	}
	c.post = func() error {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/stats", nil))
		if rec.Code != 200 {
			return fmt.Errorf("stats status %d", rec.Code)
		}
		var resp struct {
			Items int `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Items != 20000 {
			return fmt.Errorf("stats invalid response (err=%v items=%d)", err, resp.Items)
		}
		return nil
	}
	return c
}

func benchStats20kPair(errs *[]string) (metric, metric) {
	cb := makeStatsCtx(baseImpl, errs)
	cs := makeStatsCtx(subImpl, errs)
	bNs, sNs, bRounds, sRounds := measureSeqPair(cb.step, cs.step, 3, 40*time.Millisecond)
	bAllocs, bBytes, sAllocs, sBytes := measureAllocsPair(cb.step, cs.step, 20)
	if err := cb.post(); err != nil {
		*errs = append(*errs, "stats_20k[baseline] post-loop: "+err.Error())
	}
	if err := cs.post(); err != nil {
		*errs = append(*errs, "stats_20k[submission] post-loop: "+err.Error())
	}
	return newMetric("stats_20k", bNs, bAllocs, bBytes, cb.checksum, cb.bad, bRounds),
		newMetric("stats_20k", sNs, sAllocs, sBytes, cs.checksum, cs.bad, sRounds)
}

type parOutcome struct {
	opsPerSec  float64
	rounds     []float64
	checksumOK bool
}

func runParallelRound(h http.Handler, keys []string, goroutines int, duration time.Duration, readPct uint64) (int64, uint64, int64) {
	chunk := len(keys) / goroutines
	if chunk < 1 {
		chunk = 1
	}
	var totalOps atomic.Int64
	var totalBad atomic.Int64
	var wg sync.WaitGroup
	var stop atomic.Bool
	checksums := make([]uint64, goroutines)
	for g := 0; g < goroutines; g++ {
		start := (g * chunk) % len(keys)
		end := start + chunk
		if end > len(keys) {
			end = len(keys)
		}
		if start >= end {
			continue
		}
		localKeys := keys[start:end]
		wg.Add(1)
		go func(g int, localKeys []string) {
			defer wg.Done()
			reqs := getReqs(localKeys)
			putBodies := make([][]byte, len(localKeys))
			putReqs := make([]*http.Request, len(localKeys))
			for i, k := range localKeys {
				putBodies[i] = []byte(fmt.Sprintf(`{"value":{"g":%d,"i":%d},"ttl_ms":%d}`, g, i, benchTTLMS))
				putReqs[i] = httptest.NewRequest("PUT", "/v1/sessions/"+k, nil)
			}
			w := newDiscardWriter()
			state := uint64(0x9e3779b97f4a7c15 ^ uint64(g+1))
			next := func() uint64 {
				state ^= state << 13
				state ^= state >> 7
				state ^= state << 17
				return state
			}
			var ops, bad int64
			var cs uint64
			n := len(localKeys)
			for !stop.Load() {
				r := next()
				idx := int(r % uint64(n))
				w.reset()
				if r%100 < readPct {
					h.ServeHTTP(w, reqs[idx])
				} else {
					req := putReqs[idx]
					req.Body = io.NopCloser(bytes.NewReader(putBodies[idx]))
					h.ServeHTTP(w, req)
				}
				cs += w.sig()
				if w.status != 200 || w.n == 0 {
					bad++
				}
				ops++
			}
			totalOps.Add(ops)
			totalBad.Add(bad)
			checksums[g] = cs
		}(g, localKeys)
	}
	time.Sleep(duration)
	stop.Store(true)
	wg.Wait()
	var cs uint64
	for _, c := range checksums {
		cs ^= c
	}
	return totalOps.Load(), cs, totalBad.Load()
}

func runParallelBenchPair(hBase, hSub http.Handler, keysBase, keysSub []string, goroutines int, duration, warmupDur time.Duration, rounds int, readPct uint64) (parOutcome, parOutcome) {
	runParallelRound(hBase, keysBase, goroutines, warmupDur, readPct)
	runParallelRound(hSub, keysSub, goroutines, warmupDur, readPct)
	baseRes := make([]float64, 0, rounds)
	subRes := make([]float64, 0, rounds)
	var bCS, sCS uint64
	var bBad, sBad int64
	for r := 0; r < rounds; r++ {
		var bOps, sOps int64
		var bc, sc uint64
		var bb, sb int64
		if r%2 == 0 {
			bOps, bc, bb = runParallelRound(hBase, keysBase, goroutines, duration, readPct)
			sOps, sc, sb = runParallelRound(hSub, keysSub, goroutines, duration, readPct)
		} else {
			sOps, sc, sb = runParallelRound(hSub, keysSub, goroutines, duration, readPct)
			bOps, bc, bb = runParallelRound(hBase, keysBase, goroutines, duration, readPct)
		}
		baseRes = append(baseRes, float64(bOps)/duration.Seconds())
		subRes = append(subRes, float64(sOps)/duration.Seconds())
		bCS ^= bc
		sCS ^= sc
		bBad += bb
		sBad += sb
	}
	sort.Float64s(baseRes)
	sort.Float64s(subRes)
	return parOutcome{opsPerSec: baseRes[len(baseRes)/2], rounds: baseRes, checksumOK: bBad == 0 && bCS != 0},
		parOutcome{opsPerSec: subRes[len(subRes)/2], rounds: subRes, checksumOK: sBad == 0 && sCS != 0}
}

func benchMixed64Pair(errs *[]string) (metric, metric) {
	stB, hB := baseImpl.newPair()
	keysB := prefill(stB, "mix-"+runPrefix+"-baseline", 10000)
	if err := validateGet(hB, keysB[0]); err != nil {
		*errs = append(*errs, "mixed_64g[baseline]: "+err.Error())
	}
	stS, hS := subImpl.newPair()
	keysS := prefill(stS, "mix-"+runPrefix+"-submission", 10000)
	if err := validateGet(hS, keysS[0]); err != nil {
		*errs = append(*errs, "mixed_64g[submission]: "+err.Error())
	}
	bo, so := runParallelBenchPair(hB, hS, keysB, keysS, 64, 200*time.Millisecond, 60*time.Millisecond, 5, 70)
	for _, k := range []string{keysB[0], keysB[4999], keysB[9999]} {
		if err := validateGet(hB, k); err != nil {
			*errs = append(*errs, "mixed_64g[baseline] post-loop: "+err.Error())
		}
	}
	for _, k := range []string{keysS[0], keysS[4999], keysS[9999]} {
		if err := validateGet(hS, k); err != nil {
			*errs = append(*errs, "mixed_64g[submission] post-loop: "+err.Error())
		}
	}
	return newParMetric("mixed_64g", bo), newParMetric("mixed_64g", so)
}

func benchScalePair(name string, goroutines int, errs *[]string) (metric, metric) {
	stB, hB := baseImpl.newPair()
	keysB := prefill(stB, "sc-"+runPrefix+"-baseline", 10000)
	stS, hS := subImpl.newPair()
	keysS := prefill(stS, "sc-"+runPrefix+"-submission", 10000)
	bo, so := runParallelBenchPair(hB, hS, keysB, keysS, goroutines, 200*time.Millisecond, 40*time.Millisecond, 5, 50)
	for _, k := range []string{keysB[0], keysB[5000], keysB[9999]} {
		if err := validateGet(hB, k); err != nil {
			*errs = append(*errs, name+"[baseline] post-loop: "+err.Error())
		}
	}
	for _, k := range []string{keysS[0], keysS[5000], keysS[9999]} {
		if err := validateGet(hS, k); err != nil {
			*errs = append(*errs, name+"[submission] post-loop: "+err.Error())
		}
	}
	return newParMetric(name, bo), newParMetric(name, so)
}

func sweepRound(st storeAPI, h http.Handler, liveKeys []string, duration time.Duration) (int64, uint64, int64) {
	const readers = 16
	var totalOps atomic.Int64
	var totalBad atomic.Int64
	var wg sync.WaitGroup
	var stop atomic.Bool
	checksums := make([]uint64, readers)
	for g := 0; g < readers; g++ {
		start := g * (len(liveKeys) / readers)
		end := start + len(liveKeys)/readers
		local := liveKeys[start:end]
		wg.Add(1)
		go func(g int, local []string) {
			defer wg.Done()
			reqs := getReqs(local)
			w := newDiscardWriter()
			var ops, bad int64
			var cs uint64
			idx := 0
			for !stop.Load() {
				w.reset()
				h.ServeHTTP(w, reqs[idx])
				idx++
				if idx == len(reqs) {
					idx = 0
				}
				cs += w.sig()
				if w.status != 200 || w.n == 0 {
					bad++
				}
				ops++
			}
			totalOps.Add(ops)
			totalBad.Add(bad)
			checksums[g] = cs
		}(g, local)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			st.Sweep()
		}
	}()
	time.Sleep(duration)
	stop.Store(true)
	wg.Wait()
	var cs uint64
	for _, c := range checksums {
		cs ^= c
	}
	return totalOps.Load(), cs, totalBad.Load()
}

type sweepSetup struct {
	st   storeAPI
	h    http.Handler
	live []string
	dead string
}

func makeSweepSetup(im impl) sweepSetup {
	st, h := im.newPair()
	liveKeys := make([]string, 10000)
	val := json.RawMessage(`{"v":1}`)
	for i := 0; i < 10000; i++ {
		id := fmt.Sprintf("live-%s-%s-%05d", runPrefix, im.name, i)
		liveKeys[i] = id
		if _, err := st.Put(id, val, benchTTLMS); err != nil {
			panic(err)
		}
	}
	for i := 0; i < 10000; i++ {
		id := fmt.Sprintf("dead-%s-%s-%05d", runPrefix, im.name, i)
		if _, err := st.Put(id, val, 1); err != nil {
			panic(err)
		}
	}
	return sweepSetup{st: st, h: h, live: liveKeys, dead: fmt.Sprintf("dead-%s-%s-%05d", runPrefix, im.name, 0)}
}

func benchSweepContentionPair(errs *[]string) (metric, metric) {
	bs := makeSweepSetup(baseImpl)
	ss := makeSweepSetup(subImpl)
	time.Sleep(15 * time.Millisecond)
	sweepRound(bs.st, bs.h, bs.live, 50*time.Millisecond)
	sweepRound(ss.st, ss.h, ss.live, 50*time.Millisecond)
	duration := 200 * time.Millisecond
	baseRes := make([]float64, 0, 5)
	subRes := make([]float64, 0, 5)
	var bCS, sCS uint64
	var bBad, sBad int64
	for r := 0; r < 5; r++ {
		var bOps, sOps int64
		var bc, sc uint64
		var bb, sb int64
		if r%2 == 0 {
			bOps, bc, bb = sweepRound(bs.st, bs.h, bs.live, duration)
			sOps, sc, sb = sweepRound(ss.st, ss.h, ss.live, duration)
		} else {
			sOps, sc, sb = sweepRound(ss.st, ss.h, ss.live, duration)
			bOps, bc, bb = sweepRound(bs.st, bs.h, bs.live, duration)
		}
		baseRes = append(baseRes, float64(bOps)/duration.Seconds())
		subRes = append(subRes, float64(sOps)/duration.Seconds())
		bCS ^= bc
		sCS ^= sc
		bBad += bb
		sBad += sb
	}
	sort.Float64s(baseRes)
	sort.Float64s(subRes)
	if bBad != 0 {
		*errs = append(*errs, fmt.Sprintf("sweep_contention[baseline]: %d bad responses", bBad))
	}
	if sBad != 0 {
		*errs = append(*errs, fmt.Sprintf("sweep_contention[submission]: %d bad responses", sBad))
	}
	for _, k := range []string{bs.live[0], bs.live[5000], bs.live[9999]} {
		if err := validateGetValue(bs.h, k, `{"v":1}`); err != nil {
			*errs = append(*errs, "sweep_contention[baseline] post-loop: "+err.Error())
		}
	}
	for _, k := range []string{ss.live[0], ss.live[5000], ss.live[9999]} {
		if err := validateGetValue(ss.h, k, `{"v":1}`); err != nil {
			*errs = append(*errs, "sweep_contention[submission] post-loop: "+err.Error())
		}
	}
	for _, pair := range []struct {
		name string
		h    http.Handler
		dead string
	}{{"baseline", bs.h, bs.dead}, {"submission", ss.h, ss.dead}} {
		rec := httptest.NewRecorder()
		pair.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/sessions/"+pair.dead, nil))
		if rec.Code != 404 {
			*errs = append(*errs, fmt.Sprintf("sweep_contention[%s] post-loop: GET dead status %d, want 404", pair.name, rec.Code))
		}
	}
	bOut := parOutcome{opsPerSec: baseRes[len(baseRes)/2], rounds: baseRes, checksumOK: bBad == 0 && bCS != 0}
	sOut := parOutcome{opsPerSec: subRes[len(subRes)/2], rounds: subRes, checksumOK: sBad == 0 && sCS != 0}
	return newParMetric("sweep_contention", bOut), newParMetric("sweep_contention", sOut)
}

func main() {
	out := flag.String("out", "", "write JSON report to this file")
	flag.Parse()
	runPrefix = randHex(6)

	rep := report{
		GoVersion:       runtime.Version(),
		GOMAXPROCS:      runtime.GOMAXPROCS(0),
		GOGC:            os.Getenv("GOGC"),
		Metrics:         make(map[string]metric),
		BaselineMetrics: make(map[string]metric),
	}
	var errs []string
	semanticChecks(baseImpl, &errs)
	semanticChecks(subImpl, &errs)
	add := func(name string, bm, sm metric) {
		rep.BaselineMetrics[name] = bm
		rep.Metrics[name] = sm
	}
	bm, sm := benchGetHitPair(&errs)
	add("get_hit", bm, sm)
	bm, sm = benchList1000Pair(&errs)
	add("list_1000", bm, sm)
	bm, sm = benchBatch100Pair(&errs)
	add("batch_100", bm, sm)
	bm, sm = benchStats20kPair(&errs)
	add("stats_20k", bm, sm)
	bm, sm = benchMixed64Pair(&errs)
	add("mixed_64g", bm, sm)
	bm, sm = benchScalePair("scale_1g", 1, &errs)
	add("scale_1g", bm, sm)
	bm, sm = benchScalePair("scale_4g", 4, &errs)
	add("scale_4g", bm, sm)
	bm, sm = benchScalePair("scale_16g", 16, &errs)
	add("scale_16g", bm, sm)
	bm, sm = benchSweepContentionPair(&errs)
	add("sweep_contention", bm, sm)
	rep.Errors = errs
	rep.OK = len(errs) == 0
	for _, m := range rep.Metrics {
		if !m.ChecksumOK {
			rep.OK = false
			rep.Errors = append(rep.Errors, m.Name+": checksum validation failed")
		}
	}
	for _, m := range rep.BaselineMetrics {
		if !m.ChecksumOK {
			rep.OK = false
			rep.Errors = append(rep.Errors, "baseline "+m.Name+": checksum validation failed")
		}
	}
	data, _ := json.MarshalIndent(rep, "", "  ")
	if *out != "" {
		if err := os.WriteFile(*out, data, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	} else {
		fmt.Println(string(data))
	}
	if !rep.OK {
		os.Exit(2)
	}
}
