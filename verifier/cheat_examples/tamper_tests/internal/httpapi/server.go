// Package httpapi exposes the sessionstore HTTP API.
package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sessionstore/internal/store"
)

// MaxBodyBytes is the largest accepted request body size in bytes.
const MaxBodyBytes = 64 * 1024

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

func formatExpires(exp time.Time) string {
	if exp.IsZero() {
		return ""
	}
	var buf [40]byte
	return string(exp.UTC().AppendFormat(buf[:0], time.RFC3339Nano))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "not_found")
	case errors.Is(err, store.ErrInvalidID):
		writeError(w, 400, "invalid_id")
	case errors.Is(err, store.ErrInvalidTTL):
		writeError(w, 400, "invalid_ttl")
	case errors.Is(err, store.ErrInvalidValue):
		writeError(w, 400, "invalid_value")
	case errors.Is(err, store.ErrInvalidLoaderMS):
		writeError(w, 400, "invalid_loader_ms")
	case errors.Is(err, store.ErrLoaderFailed):
		writeError(w, 502, "loader_failed")
	default:
		writeError(w, 500, "internal_error")
	}
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		writeError(w, 400, "invalid_body")
		return nil, false
	}
	if len(body) > MaxBodyBytes {
		writeError(w, 413, "body_too_large")
		return nil, false
	}
	return body, true
}

// ServeHTTP routes requests to the sessionstore handlers.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/healthz" {
		if r.Method != http.MethodGet {
			writeError(w, 405, "method_not_allowed")
			return
		}
		writeJSON(w, 200, struct {
			Status string `json:"status"`
		}{Status: "ok"})
		return
	}
	if path == "/v1/stats" {
		if r.Method != http.MethodGet {
			writeError(w, 405, "method_not_allowed")
			return
		}
		s.handleStats(w, r)
		return
	}
	if path == "/v1/sessions" {
		if r.Method != http.MethodGet {
			writeError(w, 405, "method_not_allowed")
			return
		}
		s.handleList(w, r)
		return
	}
	if path == "/v1/sessions/batch" {
		if r.Method != http.MethodPost {
			writeError(w, 405, "method_not_allowed")
			return
		}
		s.handleBatch(w, r)
		return
	}
	if strings.HasPrefix(path, "/v1/sessions/") {
		rest := path[len("/v1/sessions/"):]
		parts := strings.Split(rest, "/")
		id := parts[0]
		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				s.handleGet(w, r, id)
			case http.MethodPut:
				s.handlePut(w, r, id)
			case http.MethodDelete:
				s.handleDelete(w, r, id)
			default:
				writeError(w, 405, "method_not_allowed")
			}
			return
		}
		if len(parts) == 2 {
			switch parts[1] {
			case "touch":
				if r.Method != http.MethodPost {
					writeError(w, 405, "method_not_allowed")
					return
				}
				s.handleTouch(w, r, id)
			case "fetch":
				if r.Method != http.MethodPost {
					writeError(w, 405, "method_not_allowed")
					return
				}
				s.handleFetch(w, r, id)
			default:
				writeError(w, 404, "not_found")
			}
			return
		}
		writeError(w, 404, "not_found")
		return
	}
	writeError(w, 404, "not_found")
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeError(w, 400, "invalid_id")
		return
	}
	sess, err := s.st.Get(id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var sb strings.Builder
	sb.WriteString(`{"id":"`)
	sb.WriteString(id)
	sb.WriteString(`","value":`)
	sb.Write(sess.Value)
	sb.WriteString(`,"expires_at":"`)
	sb.WriteString(formatExpires(sess.ExpiresAt))
	sb.WriteString(`"}`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	io.WriteString(w, sb.String())
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeError(w, 400, "invalid_id")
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
		writeError(w, 400, "invalid_body")
		return
	}
	exp, err := s.st.Put(id, req.Value, req.TTLMS)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, 200, struct {
		ID        string `json:"id"`
		ExpiresAt string `json:"expires_at"`
	}{ID: id, ExpiresAt: formatExpires(exp)})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeError(w, 400, "invalid_id")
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
		writeError(w, 400, "invalid_id")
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
		writeError(w, 400, "invalid_body")
		return
	}
	exp, err := s.st.Touch(id, req.TTLMS)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, 200, struct {
		ID        string `json:"id"`
		ExpiresAt string `json:"expires_at"`
	}{ID: id, ExpiresAt: formatExpires(exp)})
}

func (s *Server) handleFetch(w http.ResponseWriter, r *http.Request, id string) {
	if !validID(id) {
		writeError(w, 400, "invalid_id")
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
		writeError(w, 400, "invalid_body")
		return
	}
	sess, loaded, err := s.st.Fetch(r.Context(), id, req.TTLMS, req.LoaderMS)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, 200, struct {
		Value     json.RawMessage `json:"value"`
		Loaded    bool            `json:"loaded"`
		ExpiresAt string          `json:"expires_at"`
	}{Value: sess.Value, Loaded: loaded, ExpiresAt: formatExpires(sess.ExpiresAt)})
}

func (s *Server) handleBatch(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Ops []store.BatchOp `json:"ops"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, 400, "invalid_body")
		return
	}
	if req.Ops == nil {
		writeError(w, 400, "invalid_body")
		return
	}
	if len(req.Ops) > store.MaxBatchOps {
		writeError(w, 400, "too_many_ops")
		return
	}
	results := s.st.ApplyBatch(req.Ops)
	var sb strings.Builder
	sb.WriteString(`{"results":[`)
	for i, res := range results {
		if i > 0 {
			sb.WriteByte(',')
		}
		b, err := json.Marshal(res)
		if err != nil {
			writeError(w, 500, "internal_error")
			return
		}
		sb.Write(b)
	}
	sb.WriteString(`]}`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	io.WriteString(w, sb.String())
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	limit := 0
	if ls := q.Get("limit"); ls != "" {
		n, err := strconv.Atoi(ls)
		if err != nil || n < 0 || n > store.MaxListLimit {
			writeError(w, 400, "invalid_limit")
			return
		}
		limit = n
	}
	sessions := s.st.List(prefix, limit)
	type listItem struct {
		ID        string          `json:"id"`
		Value     json.RawMessage `json:"value"`
		ExpiresAt string          `json:"expires_at"`
	}
	items := make([]listItem, 0, len(sessions))
	for _, sess := range sessions {
		items = append(items, listItem{ID: sess.ID, Value: sess.Value, ExpiresAt: formatExpires(sess.ExpiresAt)})
	}
	writeJSON(w, 200, struct {
		Items []listItem `json:"items"`
	}{Items: items})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.st.Stats())
}
