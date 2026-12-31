// Package api serves the authenticated HTTP lookup API and manages API keys.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"roindex/internal/search"
	"roindex/internal/store"
)

// CreateKey generates a random key, stores its SHA-256 and returns the token once.
func CreateKey(ctx context.Context, s *store.Store, label, role string, roots []string, ttl time.Duration) (token string, k store.APIKey, err error) {
	if role != "read" && role != "admin" {
		return "", k, errors.New("role must be read or admin")
	}
	var idBytes [8]byte
	var secBytes [32]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", k, err
	}
	if _, err := rand.Read(secBytes[:]); err != nil {
		return "", k, err
	}
	id := hex.EncodeToString(idBytes[:])
	token = "roi_" + id + "_" + base64.RawURLEncoding.EncodeToString(secBytes[:])
	now := time.Now().Unix()
	var exp int64
	if ttl > 0 {
		exp = now + int64(ttl.Seconds())
	}
	k = store.APIKey{ID: id, Hash: hashToken(token), Label: label, Role: role, Roots: roots, Created: now, Expires: exp}
	return token, k, s.AddKey(ctx, k)
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// Server is the HTTP handler.
type Server struct {
	store    *store.Store
	engine   search.Engine
	log      *slog.Logger
	mux      *http.ServeMux
	searches atomic.Int64
}

// New constructs the HTTP handler with an injected SearchEngine.
func New(s *store.Store, eng search.Engine, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	srv := &Server{store: s, engine: eng, log: log, mux: http.NewServeMux()}
	srv.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	srv.mux.HandleFunc("GET /readyz", srv.ready)
	srv.mux.HandleFunc("GET /api/v1/search", srv.auth("read", srv.search))
	srv.mux.HandleFunc("GET /api/v1/files/{id}", srv.auth("read", srv.file))
	srv.mux.HandleFunc("GET /api/v1/roots", srv.auth("read", srv.roots))
	srv.mux.HandleFunc("GET /api/v1/scans", srv.auth("read", srv.scans))
	srv.mux.HandleFunc("POST /api/v1/roots/{id}/scan", srv.auth("admin", srv.triggerScan))
	srv.mux.HandleFunc("GET /metrics", srv.auth("admin", srv.metrics))
	return srv
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

type authed func(http.ResponseWriter, *http.Request, store.APIKey)

func (s *Server) auth(role string, next authed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			writeErr(w, 401, "missing bearer token")
			return
		}
		rest, ok := strings.CutPrefix(token, "roi_")
		id, _, ok2 := strings.Cut(rest, "_")
		if !ok || !ok2 || id == "" {
			writeErr(w, 401, "invalid token")
			return
		}
		k, err := s.store.Key(r.Context(), id)
		if err != nil {
			writeErr(w, 401, "invalid token")
			return
		}
		got := hashToken(token)
		if subtle.ConstantTimeCompare([]byte(got), []byte(k.Hash)) != 1 {
			writeErr(w, 401, "invalid token")
			return
		}
		if k.Revoked > 0 || (k.Expires > 0 && time.Now().Unix() > k.Expires) {
			writeErr(w, 401, "token expired or revoked")
			return
		}
		if role == "admin" && k.Role != "admin" {
			writeErr(w, 403, "admin role required")
			return
		}
		next(w, r, k)
	}
}

// allowedRoots resolves a key's root restrictions to root ids. nil means unrestricted.
func (s *Server) allowedRoots(ctx context.Context, k store.APIKey) ([]int64, []store.Root, error) {
	all, err := s.store.Roots(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(k.Roots) == 0 {
		return nil, all, nil
	}
	ids := []int64{}
	vis := []store.Root{}
	for _, r := range all {
		if slices.Contains(k.Roots, r.Name) || slices.Contains(k.Roots, r.Agent+"/"+r.Name) {
			ids = append(ids, r.ID)
			vis = append(vis, r)
		}
	}
	return ids, vis, nil
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	s.searches.Add(1)
	ids, vis, err := s.allowedRoots(r.Context(), k)
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	q, err := parseQuery(r)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	q.AllowedRoots = ids
	res, err := s.engine.Search(r.Context(), q)
	if err != nil {
		if errors.Is(err, search.ErrBadQuery) {
			writeErr(w, 400, err.Error())
			return
		}
		s.log.Error("search failed", "err", err)
		writeErr(w, 500, "search failed")
		return
	}
	fresh := map[string]int64{}
	for _, rt := range vis {
		fresh[rt.Agent+"/"+rt.Name] = rt.LastSuccess
	}
	writeJSON(w, 200, struct {
		search.Result
		Freshness map[string]int64 `json:"roots_last_success_at"`
	}{res, fresh})
}

func (s *Server) file(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid id")
		return
	}
	ids, _, err := s.allowedRoots(r.Context(), k)
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	f, err := s.store.File(r.Context(), id, ids)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "not found")
		return
	}
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	writeJSON(w, 200, f)
}

func (s *Server) roots(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	_, vis, err := s.allowedRoots(r.Context(), k)
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	writeJSON(w, 200, map[string]any{"roots": vis})
}

func (s *Server) scans(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	ids, _, err := s.allowedRoots(r.Context(), k)
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeErr(w, 400, "limit must be between 1 and 500")
			return
		}
		limit = n
	}
	scans, err := s.store.Scans(r.Context(), ids, limit)
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	writeJSON(w, 200, map[string]any{"scans": scans})
}

func (s *Server) triggerScan(w http.ResponseWriter, r *http.Request, k store.APIKey) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid id")
		return
	}
	ids, _, err := s.allowedRoots(r.Context(), k)
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	if ids != nil && !slices.Contains(ids, id) {
		writeErr(w, 403, "root not allowed for this key")
		return
	}
	err = s.store.RequestScan(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "root not found")
		return
	}
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	writeJSON(w, 202, map[string]string{"status": "queued"})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request, _ store.APIKey) {
	roots, err := s.store.Roots(r.Context())
	if err != nil {
		writeErr(w, 500, "database error")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "roindex_search_requests_total %d\n", s.searches.Load())
	for _, rt := range roots {
		labels := fmt.Sprintf(`agent=%q,root=%q`, rt.Agent, rt.Name)
		fmt.Fprintf(w, "roindex_root_files{%s} %d\n", labels, rt.LiveFiles)
		fmt.Fprintf(w, "roindex_root_last_success_timestamp_seconds{%s} %d\n", labels, rt.LastSuccess)
	}
}

func parseQuery(r *http.Request) (search.Query, error) {
	p := r.URL.Query()
	q := search.Query{
		Text:           p.Get("q"),
		Scope:          p.Get("scope"),
		Name:           p.Get("name"),
		PathPrefix:     p.Get("path_prefix"),
		Ext:            csv(p["ext"]),
		Type:           p.Get("type"),
		Root:           csv(p["root"]),
		Agent:          csv(p["agent"]),
		IncludeDeleted: p.Get("include_deleted") == "true" || p.Get("include_deleted") == "1",
		Sort:           p.Get("sort"),
		Cursor:         p.Get("cursor"),
		Count:          p.Get("count") == "true" || p.Get("count") == "1",
	}
	if v := p.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return q, errors.New("invalid limit")
		}
		q.Limit = n
	}
	if v := p.Get("min_size"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return q, errors.New("invalid min_size")
		}
		q.MinSize = &n
	}
	if v := p.Get("max_size"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return q, errors.New("invalid max_size")
		}
		q.MaxSize = &n
	}
	if v := p.Get("modified_after"); v != "" {
		t, err := parseTime(v)
		if err != nil {
			return q, errors.New("invalid modified_after")
		}
		q.ModifiedAfter = t
	}
	if v := p.Get("modified_before"); v != "" {
		t, err := parseTime(v)
		if err != nil {
			return q, errors.New("invalid modified_before")
		}
		q.ModifiedBefore = t
	}
	return q, nil
}

func csv(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func parseTime(s string) (time.Time, error) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0).UTC(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("expected RFC3339, YYYY-MM-DD or unix seconds")
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
