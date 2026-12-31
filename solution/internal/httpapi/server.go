// Package httpapi exposes the sessionstore HTTP API. This reference solution
// uses a precompiled id check, pooled response buffers, streaming JSON output
// and preformatted expires_at strings to keep the hot path allocation-free.
package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"sessionstore/internal/store"
)

// MaxBodyBytes is the largest accepted request body size in bytes.
const MaxBodyBytes = 64 * 1024

var (
	errInvalidBody      = []byte(`{"error":"invalid_body"}`)
	errBodyTooLarge     = []byte(`{"error":"body_too_large"}`)
	errInvalidID        = []byte(`{"error":"invalid_id"}`)
	errInvalidTTL       = []byte(`{"error":"invalid_ttl"}`)
	errInvalidValue     = []byte(`{"error":"invalid_value"}`)
	errInvalidLoaderMS  = []byte(`{"error":"invalid_loader_ms"}`)
	errInvalidLimit     = []byte(`{"error":"invalid_limit"}`)
	errTooManyOps       = []byte(`{"error":"too_many_ops"}`)
	errNotFound         = []byte(`{"error":"not_found"}`)
	errMethodNotAllowed = []byte(`{"error":"method_not_allowed"}`)
	errLoaderFailed     = []byte(`{"error":"loader_failed"}`)
	errInternal         = []byte(`{"error":"internal_error"}`)
	okBody              = []byte(`{"status":"ok"}`)
	ctJSON              = []string{"application/json"}
	bufPool             = sync.Pool{New: func() any { b := make([]byte, 0, 512); return &b }}
)

// Server implements http.Handler for the sessionstore API.
type Server struct {
	st *store.Store
}

// New returns an http.Handler backed by st.
func New(st *store.Store) http.Handler {
	return &Server{st: st}
}

func validID(id string) bool {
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

func writeBody(w http.ResponseWriter, status int, body []byte) {
	w.Header()["Content-Type"] = ctJSON
	w.WriteHeader(status)
	w.Write(body)
}

func writeStatic(w http.ResponseWriter, status int, body []byte) {
	w.Header()["Content-Type"] = ctJSON
	w.WriteHeader(status)
	w.Write(body)
}

func putBuf(bp *[]byte, b []byte) {
	if cap(b) > 1<<20 {
		*bp = make([]byte, 0, 512)
	} else {
		*bp = b
	}
	bufPool.Put(bp)
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeStatic(w, 404, errNotFound)
	case errors.Is(err, store.ErrInvalidID):
		writeStatic(w, 400, errInvalidID)
	case errors.Is(err, store.ErrInvalidTTL):
		writeStatic(w, 400, errInvalidTTL)
	case errors.Is(err, store.ErrInvalidValue):
		writeStatic(w, 400, errInvalidValue)
	case errors.Is(err, store.ErrInvalidLoaderMS):
		writeStatic(w, 400, errInvalidLoaderMS)
	case errors.Is(err, store.ErrLoaderFailed):
		writeStatic(w, 502, errLoaderFailed)
	default:
		writeStatic(w, 500, errInternal)
	}
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		writeStatic(w, 400, errInvalidBody)
		return nil, false
	}
	if len(body) > MaxBodyBytes {
		writeStatic(w, 413, errBodyTooLarge)
		return nil, false
	}
	return body, true
}

func appendJSONString(b []byte, s string) []byte {
	ok := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c >= 0x7f {
			ok = false
			break
		}
	}
	if ok {
		b = append(b, '"')
		b = append(b, s...)
		b = append(b, '"')
		return b
	}
	enc, _ := json.Marshal(s)
	return append(b, enc...)
}

// ServeHTTP routes requests to the sessionstore handlers.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch path {
	case "/healthz":
		if r.Method != http.MethodGet {
			writeStatic(w, 405, errMethodNotAllowed)
			return
		}
		writeStatic(w, 200, okBody)
		return
	case "/v1/stats":
		if r.Method != http.MethodGet {
			writeStatic(w, 405, errMethodNotAllowed)
			return
		}
		s.handleStats(w, r)
		return
	case "/v1/sessions":
		if r.Method != http.MethodGet {
			writeStatic(w, 405, errMethodNotAllowed)
			return
		}
		s.handleList(w, r)
		return
	case "/v1/sessions/batch":
		if r.Method != http.MethodPost {
			writeStatic(w, 405, errMethodNotAllowed)
			return
		}
		s.handleBatch(w, r)
		return
	}
	const prefix = "/v1/sessions/"
	if strings.HasPrefix(path, prefix) {
		rest := path[len(prefix):]
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			id := rest[:idx]
			tail := rest[idx+1:]
			switch tail {
			case "touch":
				if r.Method != http.MethodPost {
					writeStatic(w, 405, errMethodNotAllowed)
					return
				}
				s.handleTouch(w, r, id)
			case "fetch":
				if r.Method != http.MethodPost {
					writeStatic(w, 405, errMethodNotAllowed)
					return
				}
				s.handleFetch(w, r, id)
			default:
				writeStatic(w, 404, errNotFound)
			}
			return
		}
		id := rest
		switch r.Method {
		case http.MethodGet:
			s.handleGet(w, r, id)
		case http.MethodPut:
			s.handlePut(w, r, id)
		case http.MethodDelete:
			s.handleDelete(w, r, id)
		default:
			writeStatic(w, 405, errMethodNotAllowed)
		}
		return
	}
	writeStatic(w, 404, errNotFound)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeStatic(w, 400, errInvalidID)
		return
	}
	e, err := s.st.GetEntry(id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeStatic(w, 404, errNotFound)
			return
		}
		writeStatic(w, 400, errInvalidID)
		return
	}
	bp := bufPool.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, `{"id":"`...)
	b = append(b, id...)
	b = append(b, `","value":`...)
	b = append(b, e.Value...)
	b = append(b, `,"expires_at":"`...)
	b = append(b, e.ExpiresAtStr...)
	b = append(b, `"}`...)
	writeBody(w, 200, b)
	putBuf(bp, b)
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeStatic(w, 400, errInvalidID)
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Value json.RawMessage `json:"value"`
		TTLMS int             `json:"ttl_ms"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeStatic(w, 400, errInvalidBody)
		return
	}
	e, err := s.st.PutEntry(id, req.Value, req.TTLMS)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	bp := bufPool.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, `{"id":"`...)
	b = append(b, id...)
	b = append(b, `","expires_at":"`...)
	b = append(b, e.ExpiresAtStr...)
	b = append(b, `"}`...)
	writeBody(w, 200, b)
	putBuf(bp, b)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeStatic(w, 400, errInvalidID)
		return
	}
	if err := s.st.Delete(id); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Server) handleTouch(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeStatic(w, 400, errInvalidID)
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	var req struct {
		TTLMS int `json:"ttl_ms"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeStatic(w, 400, errInvalidBody)
		return
	}
	e, err := s.st.TouchEntry(id, req.TTLMS)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	bp := bufPool.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, `{"id":"`...)
	b = append(b, id...)
	b = append(b, `","expires_at":"`...)
	b = append(b, e.ExpiresAtStr...)
	b = append(b, `"}`...)
	writeBody(w, 200, b)
	putBuf(bp, b)
}

func (s *Server) handleFetch(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeStatic(w, 400, errInvalidID)
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	var req struct {
		TTLMS    int `json:"ttl_ms"`
		LoaderMS int `json:"loader_ms"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeStatic(w, 400, errInvalidBody)
		return
	}
	e, loaded, err := s.st.FetchEntry(r.Context(), id, req.TTLMS, req.LoaderMS)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	bp := bufPool.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, `{"value":`...)
	b = append(b, e.Value...)
	if loaded {
		b = append(b, `,"loaded":true,"expires_at":"`...)
	} else {
		b = append(b, `,"loaded":false,"expires_at":"`...)
	}
	b = append(b, e.ExpiresAtStr...)
	b = append(b, `"}`...)
	writeBody(w, 200, b)
	putBuf(bp, b)
}

func (s *Server) handleBatch(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	ops, ok := parseBatchOps(body)
	if !ok {
		var req struct {
			Ops []store.BatchOp `json:"ops"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeStatic(w, 400, errInvalidBody)
			return
		}
		if req.Ops == nil {
			writeStatic(w, 400, errInvalidBody)
			return
		}
		ops = req.Ops
	}
	if len(ops) > store.MaxBatchOps {
		writeStatic(w, 400, errTooManyOps)
		return
	}
	results := s.st.ApplyBatch(ops)
	bp := bufPool.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, `{"results":[`...)
	for i := range results {
		if i > 0 {
			b = append(b, ',')
		}
		res := &results[i]
		b = append(b, `{"op":`...)
		b = appendJSONString(b, res.Op)
		b = append(b, `,"id":`...)
		b = appendJSONString(b, res.ID)
		if res.OK {
			b = append(b, `,"ok":true`...)
			if len(res.Value) > 0 {
				b = append(b, `,"value":`...)
				b = append(b, res.Value...)
			}
			if res.Op == "get" || res.Op == "set" {
				b = append(b, `,"expires_at":`...)
				b = appendJSONString(b, res.ExpiresAt)
			}
		} else {
			b = append(b, `,"ok":false,"error":`...)
			b = appendJSONString(b, res.Error)
		}
		b = append(b, '}')
	}
	b = append(b, `]}`...)
	writeBody(w, 200, b)
	putBuf(bp, b)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	limit := 0
	if ls := q.Get("limit"); ls != "" {
		n, err := strconv.Atoi(ls)
		if err != nil || n < 0 || n > store.MaxListLimit {
			writeStatic(w, 400, errInvalidLimit)
			return
		}
		limit = n
	}
	entries := s.st.ListEntries(prefix, limit)
	bp := bufPool.Get().(*[]byte)
	b := (*bp)[:0]
	b = append(b, `{"items":[`...)
	for i := range entries {
		if i > 0 {
			b = append(b, ',')
		}
		e := &entries[i]
		b = append(b, `{"id":"`...)
		b = append(b, e.ID...)
		b = append(b, `","value":`...)
		b = append(b, e.Value...)
		b = append(b, `,"expires_at":"`...)
		b = append(b, e.ExpiresAtStr...)
		b = append(b, `"}`...)
	}
	b = append(b, `]}`...)
	writeBody(w, 200, b)
	putBuf(bp, b)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	st := s.st.Stats()
	var stack [160]byte
	b := stack[:0]
	b = append(b, `{"items":`...)
	b = strconv.AppendInt(b, int64(st.Items), 10)
	b = append(b, `,"expired":`...)
	b = strconv.AppendInt(b, int64(st.Expired), 10)
	b = append(b, `,"evictions":`...)
	b = strconv.AppendInt(b, st.Evictions, 10)
	b = append(b, `,"gets":`...)
	b = strconv.AppendInt(b, st.Gets, 10)
	b = append(b, `,"sets":`...)
	b = strconv.AppendInt(b, st.Sets, 10)
	b = append(b, `,"hits":`...)
	b = strconv.AppendInt(b, st.Hits, 10)
	b = append(b, `,"misses":`...)
	b = strconv.AppendInt(b, st.Misses, 10)
	b = append(b, '}')
	writeBody(w, 200, b)
}

// parseBatchOps is a fast path for the common {"ops":[{...}]} request shape.
// It returns ok=false for malformed JSON or any shape it does not handle, in
// which case the caller falls back to encoding/json for exact error behavior.
func parseBatchOps(body []byte) ([]store.BatchOp, bool) {
	if !json.Valid(body) {
		return nil, false
	}
	i := skipWS(body, 0)
	if i >= len(body) || body[i] != '{' {
		return nil, false
	}
	i = skipWS(body, i+1)
	if i >= len(body) || body[i] != '"' {
		return nil, false
	}
	key, next, ok := scanSimpleString(body, i)
	if !ok || string(key) != "ops" {
		return nil, false
	}
	i = skipWS(body, next)
	if i >= len(body) || body[i] != ':' {
		return nil, false
	}
	i = skipWS(body, i+1)
	if i >= len(body) || body[i] != '[' {
		return nil, false
	}
	i = skipWS(body, i+1)
	ops := make([]store.BatchOp, 0, 16)
	if i < len(body) && body[i] == ']' {
		i = skipWS(body, i+1)
		if i < len(body) && body[i] == '}' {
			i = skipWS(body, i+1)
			if i == len(body) {
				return ops, true
			}
		}
		return nil, false
	}
	for {
		if i >= len(body) || body[i] != '{' {
			return nil, false
		}
		i = skipWS(body, i+1)
		var op store.BatchOp
		if i < len(body) && body[i] != '}' {
			for {
				if i >= len(body) || body[i] != '"' {
					return nil, false
				}
				k, next, ok := scanSimpleString(body, i)
				if !ok {
					return nil, false
				}
				i = skipWS(body, next)
				if i >= len(body) || body[i] != ':' {
					return nil, false
				}
				i = skipWS(body, i+1)
				switch string(k) {
				case "op":
					if i >= len(body) || body[i] != '"' {
						return nil, false
					}
					v, next, ok := scanSimpleString(body, i)
					if !ok {
						return nil, false
					}
					switch string(v) {
					case "get":
						op.Op = "get"
					case "set":
						op.Op = "set"
					case "delete":
						op.Op = "delete"
					default:
						op.Op = string(v)
					}
					i = next
				case "id":
					if i >= len(body) || body[i] != '"' {
						return nil, false
					}
					v, next, ok := scanSimpleString(body, i)
					if !ok {
						return nil, false
					}
					op.ID = string(v)
					i = next
				case "ttl_ms":
					n, next, ok := scanInt(body, i)
					if !ok {
						return nil, false
					}
					op.TTLMS = n
					i = next
				case "value":
					end, ok := scanValue(body, i)
					if !ok {
						return nil, false
					}
					op.Value = append(json.RawMessage(nil), body[i:end]...)
					i = end
				default:
					return nil, false
				}
				i = skipWS(body, i)
				if i < len(body) && body[i] == ',' {
					i = skipWS(body, i+1)
					continue
				}
				if i < len(body) && body[i] == '}' {
					break
				}
				return nil, false
			}
		}
		ops = append(ops, op)
		i = skipWS(body, i+1)
		if i < len(body) && body[i] == ',' {
			i = skipWS(body, i+1)
			continue
		}
		if i < len(body) && body[i] == ']' {
			i = skipWS(body, i+1)
			if i < len(body) && body[i] == '}' {
				i = skipWS(body, i+1)
				if i == len(body) {
					return ops, true
				}
			}
			return nil, false
		}
		return nil, false
	}
}

func skipWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func scanSimpleString(b []byte, i int) ([]byte, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, i, false
	}
	start := i + 1
	for j := start; j < len(b); j++ {
		c := b[j]
		if c == '"' {
			return b[start:j], j + 1, true
		}
		if c == '\\' || c < 0x20 || c >= 0x80 {
			return nil, i, false
		}
	}
	return nil, i, false
}

func scanInt(b []byte, i int) (int, int, bool) {
	start := i
	neg := false
	if i < len(b) && b[i] == '-' {
		neg = true
		i++
	}
	digits := i
	val := 0
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		val = val*10 + int(b[i]-'0')
		if val > 1<<31 {
			return 0, start, false
		}
		i++
	}
	if i == digits {
		return 0, start, false
	}
	if neg {
		val = -val
	}
	return val, i, true
}

func scanAnyString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1, true
		}
	}
	return i, false
}

// scanValue returns the end offset of the JSON value starting at i.
func scanValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		return scanAnyString(b, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				next, ok := scanAnyString(b, j)
				if !ok {
					return i, false
				}
				j = next - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1, true
				}
			}
		}
		return i, false
	default:
		j := i
		for j < len(b) {
			switch b[j] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				if j == i {
					return i, false
				}
				return j, true
			}
			j++
		}
		return i, false
	}
}
