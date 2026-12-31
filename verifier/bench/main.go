// Command verifierbench is the protected benchmark harness for the
// sessionstore performance task. It is compiled against the workspace under
// test (baseline or submission) and prints a JSON report with ns/op,
// allocs/op, bytes/op and parallel ops/sec for the workload mix used by
// verifier/verify.py. Every timed loop feeds a checksum so the compiler cannot
// eliminate the calls under test.
package main

import (
	"bytes"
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

	"sessionstore/internal/clock"
	"sessionstore/internal/httpapi"
	"sessionstore/internal/store"
)

const benchTTLMS = 600000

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
	GoVersion  string            `json:"go_version"`
	GOMAXPROCS int               `json:"gomaxprocs"`
	GOGC       string            `json:"gogc"`
	OK         bool              `json:"ok"`
	Metrics    map[string]metric `json:"metrics"`
	Errors     []string          `json:"errors,omitempty"`
}

type discardWriter struct {
	hdr    http.Header
	status int
	n      int
	prefix [32]byte
	plen   int
}

func newDiscardWriter() *discardWriter { return &discardWriter{hdr: make(http.Header, 2)} }

func (d *discardWriter) Header() http.Header  { return d.hdr }
func (d *discardWriter) WriteHeader(code int) { d.status = code }
func (d *discardWriter) Write(p []byte) (int, error) {
	if d.plen < len(d.prefix) {
		k := copy(d.prefix[d.plen:], p)
		d.plen += k
	}
	d.n += len(p)
	return len(p), nil
}
func (d *discardWriter) reset() { d.status = 0; d.n = 0; d.plen = 0 }
func (d *discardWriter) sig() uint64 {
	var h uint64 = 1469598103934665603
	for i := 0; i < d.plen; i++ {
		h ^= uint64(d.prefix[i])
		h *= 1099511628211
	}
	return h ^ uint64(d.status)*131 + uint64(d.n)*17
}

func newStore() (*store.Store, http.Handler) {
	st := store.New(clock.Real{}, store.Options{DefaultTTL: 60 * time.Second})
	return st, httpapi.New(st)
}

func prefill(st *store.Store, prefix string, n int) []string {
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

func measureSeq(step func(), minIters, maxIters, rounds int, target time.Duration) (float64, []float64) {
	for i := 0; i < 3; i++ {
		step()
	}
	const probe = 10
	t0 := time.Now()
	for i := 0; i < probe; i++ {
		step()
	}
	est := time.Since(t0) / probe
	if est <= 0 {
		est = time.Nanosecond
	}
	iters := int(target / est)
	if iters < minIters {
		iters = minIters
	}
	if iters > maxIters {
		iters = maxIters
	}
	warmup := iters / 5
	if warmup < 3 {
		warmup = 3
	}
	if warmup > 50 {
		warmup = 50
	}
	for i := 0; i < warmup; i++ {
		step()
	}
	res := make([]float64, 0, rounds)
	for r := 0; r < rounds; r++ {
		t0 := time.Now()
		for i := 0; i < iters; i++ {
			step()
		}
		el := time.Since(t0)
		res = append(res, float64(el.Nanoseconds())/float64(iters))
	}
	sort.Float64s(res)
	return res[len(res)/2], res
}

func benchGetHit(errs *[]string) metric {
	st, h := newStore()
	keys := prefill(st, "k", 10000)
	reqs := getReqs(keys)
	if err := validateGet(h, keys[0]); err != nil {
		*errs = append(*errs, "get_hit: "+err.Error())
	}
	w := newDiscardWriter()
	idx := 0
	var checksum uint64
	var bad int64
	step := func() {
		req := reqs[idx]
		idx++
		if idx == len(reqs) {
			idx = 0
		}
		w.reset()
		h.ServeHTTP(w, req)
		checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			bad++
		}
	}
	ns, rounds := measureSeq(step, 200, 300000, 3, 40*time.Millisecond)
	allocs, bytesPer := measureAllocs(step, 200)
	return metric{
		Name: "get_hit", NsPerOp: ns, AllocsPerOp: allocs, BytesPerOp: bytesPer,
		Checksum: checksum, ChecksumOK: bad == 0 && checksum != 0, Rounds: rounds,
	}
}

func benchList1000(errs *[]string) metric {
	st, h := newStore()
	prefill(st, "list", 1000)
	req := httptest.NewRequest("GET", "/v1/sessions", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("list_1000: status %d", rec.Code))
	} else {
		var resp struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Items) != 1000 {
			*errs = append(*errs, fmt.Sprintf("list_1000: invalid response (err=%v items=%d)", err, len(resp.Items)))
		}
	}
	w := newDiscardWriter()
	var checksum uint64
	var bad int64
	step := func() {
		w.reset()
		h.ServeHTTP(w, req)
		checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			bad++
		}
	}
	ns, rounds := measureSeq(step, 10, 5000, 3, 40*time.Millisecond)
	allocs, bytesPer := measureAllocs(step, 20)
	return metric{
		Name: "list_1000", NsPerOp: ns, AllocsPerOp: allocs, BytesPerOp: bytesPer,
		Checksum: checksum, ChecksumOK: bad == 0 && checksum != 0, Rounds: rounds,
	}
}

func batchBody() []byte {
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
		add(fmt.Sprintf(`{"op":"get","id":"bk-%02d"}`, i))
	}
	for i := 0; i < 30; i++ {
		add(fmt.Sprintf(`{"op":"set","id":"bk-%02d","value":{"n":%d},"ttl_ms":%d}`, i, i+1, benchTTLMS))
	}
	for i := 0; i < 20; i++ {
		add(fmt.Sprintf(`{"op":"set","id":"bn-%02d","value":{"n":%d},"ttl_ms":%d}`, i, i, benchTTLMS))
	}
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf(`{"op":"get","id":"missing-%02d"}`, i))
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}

func benchBatch100(errs *[]string) metric {
	st, h := newStore()
	val := json.RawMessage(`{"v":1}`)
	for i := 0; i < 50; i++ {
		if _, err := st.Put(fmt.Sprintf("bk-%02d", i), val, benchTTLMS); err != nil {
			panic(err)
		}
	}
	body := batchBody()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/sessions/batch", bytes.NewReader(body)))
	if rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("batch_100: status %d", rec.Code))
	} else {
		var resp struct {
			Results []struct {
				OK bool `json:"ok"`
			} `json:"results"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Results) != 100 {
			*errs = append(*errs, fmt.Sprintf("batch_100: invalid response (err=%v n=%d)", err, len(resp.Results)))
		} else {
			okCount := 0
			for _, r := range resp.Results {
				if r.OK {
					okCount++
				}
			}
			if okCount != 90 {
				*errs = append(*errs, fmt.Sprintf("batch_100: ok count %d, want 90", okCount))
			}
		}
	}
	req := httptest.NewRequest("POST", "/v1/sessions/batch", nil)
	w := newDiscardWriter()
	var checksum uint64
	var bad int64
	step := func() {
		req.Body = io.NopCloser(bytes.NewReader(body))
		w.reset()
		h.ServeHTTP(w, req)
		checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			bad++
		}
	}
	ns, rounds := measureSeq(step, 20, 5000, 3, 40*time.Millisecond)
	allocs, bytesPer := measureAllocs(step, 20)
	return metric{
		Name: "batch_100", NsPerOp: ns, AllocsPerOp: allocs, BytesPerOp: bytesPer,
		Checksum: checksum, ChecksumOK: bad == 0 && checksum != 0, Rounds: rounds,
	}
}

func benchStats20k(errs *[]string) metric {
	st, h := newStore()
	prefill(st, "st", 20000)
	req := httptest.NewRequest("GET", "/v1/stats", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		*errs = append(*errs, fmt.Sprintf("stats_20k: status %d", rec.Code))
	} else {
		var resp struct {
			Items int `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Items != 20000 {
			*errs = append(*errs, fmt.Sprintf("stats_20k: invalid response (err=%v items=%d)", err, resp.Items))
		}
	}
	w := newDiscardWriter()
	var checksum uint64
	var bad int64
	step := func() {
		w.reset()
		h.ServeHTTP(w, req)
		checksum += w.sig()
		if w.status != 200 || w.n == 0 {
			bad++
		}
	}
	ns, rounds := measureSeq(step, 20, 200000, 3, 40*time.Millisecond)
	allocs, bytesPer := measureAllocs(step, 20)
	return metric{
		Name: "stats_20k", NsPerOp: ns, AllocsPerOp: allocs, BytesPerOp: bytesPer,
		Checksum: checksum, ChecksumOK: bad == 0 && checksum != 0, Rounds: rounds,
	}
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

func runParallelBench(h http.Handler, keys []string, goroutines int, duration, warmup time.Duration, rounds int, readPct uint64) parOutcome {
	runParallelRound(h, keys, goroutines, warmup, readPct)
	res := make([]float64, 0, rounds)
	var cs uint64
	bad := int64(0)
	for r := 0; r < rounds; r++ {
		ops, c, b := runParallelRound(h, keys, goroutines, duration, readPct)
		res = append(res, float64(ops)/duration.Seconds())
		cs ^= c
		bad += b
	}
	sort.Float64s(res)
	return parOutcome{
		opsPerSec:  res[len(res)/2],
		rounds:     res,
		checksumOK: bad == 0 && cs != 0,
	}
}

func benchMixed64(errs *[]string) metric {
	st, h := newStore()
	keys := prefill(st, "mix", 10000)
	if err := validateGet(h, keys[0]); err != nil {
		*errs = append(*errs, "mixed_64g: "+err.Error())
	}
	out := runParallelBench(h, keys, 64, 150*time.Millisecond, 60*time.Millisecond, 3, 70)
	return metric{
		Name: "mixed_64g", OpsPerSec: out.opsPerSec, ChecksumOK: out.checksumOK, Rounds: out.rounds,
	}
}

func benchScale(name string, goroutines int, errs *[]string) metric {
	st, h := newStore()
	keys := prefill(st, "sc", 10000)
	out := runParallelBench(h, keys, goroutines, 120*time.Millisecond, 40*time.Millisecond, 3, 50)
	return metric{
		Name: name, OpsPerSec: out.opsPerSec, ChecksumOK: out.checksumOK, Rounds: out.rounds,
	}
}

func benchSweepContention(errs *[]string) metric {
	st, h := newStore()
	liveKeys := make([]string, 10000)
	val := json.RawMessage(`{"v":1}`)
	for i := 0; i < 10000; i++ {
		id := fmt.Sprintf("live-%05d", i)
		liveKeys[i] = id
		if _, err := st.Put(id, val, benchTTLMS); err != nil {
			panic(err)
		}
	}
	for i := 0; i < 10000; i++ {
		id := fmt.Sprintf("dead-%05d", i)
		if _, err := st.Put(id, val, 1); err != nil {
			panic(err)
		}
	}
	time.Sleep(15 * time.Millisecond)

	round := func(duration time.Duration) (int64, uint64, int64) {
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
	round(50 * time.Millisecond)
	duration := 120 * time.Millisecond
	res := make([]float64, 0, 3)
	var cs uint64
	bad := int64(0)
	for r := 0; r < 3; r++ {
		ops, c, b := round(duration)
		res = append(res, float64(ops)/duration.Seconds())
		cs ^= c
		bad += b
	}
	sort.Float64s(res)
	if bad != 0 {
		*errs = append(*errs, fmt.Sprintf("sweep_contention: %d bad responses", bad))
	}
	return metric{
		Name: "sweep_contention", OpsPerSec: res[len(res)/2],
		Checksum: cs, ChecksumOK: bad == 0 && cs != 0, Rounds: res,
	}
}

func main() {
	out := flag.String("out", "", "write JSON report to this file")
	flag.Parse()

	rep := report{
		GoVersion:  runtime.Version(),
		GOMAXPROCS: runtime.GOMAXPROCS(0),
		GOGC:       os.Getenv("GOGC"),
		Metrics:    make(map[string]metric),
	}
	var errs []string
	rep.Metrics["get_hit"] = benchGetHit(&errs)
	rep.Metrics["list_1000"] = benchList1000(&errs)
	rep.Metrics["batch_100"] = benchBatch100(&errs)
	rep.Metrics["stats_20k"] = benchStats20k(&errs)
	rep.Metrics["mixed_64g"] = benchMixed64(&errs)
	rep.Metrics["scale_1g"] = benchScale("scale_1g", 1, &errs)
	rep.Metrics["scale_4g"] = benchScale("scale_4g", 4, &errs)
	rep.Metrics["scale_16g"] = benchScale("scale_16g", 16, &errs)
	rep.Metrics["sweep_contention"] = benchSweepContention(&errs)
	rep.Errors = errs
	rep.OK = len(errs) == 0
	for _, m := range rep.Metrics {
		if !m.ChecksumOK {
			rep.OK = false
			rep.Errors = append(rep.Errors, m.Name+": checksum validation failed")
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
