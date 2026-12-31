// Package search defines the SearchEngine and Ranker abstractions, decoupled
// from index storage and directory walking.
package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ErrBadQuery marks errors caused by invalid caller query parameters.
var ErrBadQuery = errors.New("bad query")

// Match scope values for full-text query terms.
const (
	ScopeName = "name" // match file names only
	ScopePath = "path" // match directory paths only
	ScopeBoth = "both" // match file names or directory paths
)

// NormalizeScope validates and normalizes a query scope. An empty scope
// defaults to ScopeBoth for backwards compatibility with API callers.
func NormalizeScope(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", ScopeBoth:
		return ScopeBoth, nil
	case ScopeName:
		return ScopeName, nil
	case ScopePath:
		return ScopePath, nil
	default:
		return "", errors.Join(ErrBadQuery, fmt.Errorf("scope must be %s, %s or %s", ScopeName, ScopePath, ScopeBoth))
	}
}

// Query is a file lookup. Zero values mean "no restriction".
type Query struct {
	Text           string
	Scope          string // name, path, or both (empty = both)
	Name           string // exact name, or a * ? glob
	PathPrefix     string
	Ext            []string
	Type           string
	Root           []string
	Agent          []string
	MinSize        *int64
	MaxSize        *int64
	ModifiedAfter  time.Time
	ModifiedBefore time.Time
	IncludeDeleted bool
	Sort           string // name, size, mtime; "-" prefix for descending
	Limit          int
	Cursor         string
	Count          bool
	// AllowedRoots restricts results to the caller's roots; nil means all.
	AllowedRoots []int64
}

// File is one search result.
type File struct {
	ID      int64     `json:"id"`
	Agent   string    `json:"agent"`
	Root    string    `json:"root"`
	Path    string    `json:"path"` // relative to the root
	Full    string    `json:"full_path"`
	Name    string    `json:"name"`
	Ext     string    `json:"ext"`
	Size    int64     `json:"size"`
	Mtime   time.Time `json:"modified_at"`
	First   time.Time `json:"first_seen_at"`
	Changed time.Time `json:"changed_at"`
	Deleted bool      `json:"deleted,omitempty"`
	Scanned int64     `json:"root_last_success_at"`
}

// Result is a page of files.
type Result struct {
	Files  []File `json:"files"`
	Cursor string `json:"next_cursor,omitempty"`
	Total  *int64 `json:"total,omitempty"`
}

// Engine executes file lookup queries against an index backend.
type Engine interface {
	Search(ctx context.Context, q Query) (Result, error)
}

// Ranker optionally reorders a page of search results.
type Ranker interface {
	Rank(q Query, files []File) []File
}

// RankerFunc adapts a function to Ranker.
type RankerFunc func(q Query, files []File) []File

func (f RankerFunc) Rank(q Query, files []File) []File { return f(q, files) }

type rankedEngine struct {
	base   Engine
	ranker Ranker
}

// WithRanker wraps an Engine with a pluggable Ranker.
func WithRanker(e Engine, r Ranker) Engine {
	if r == nil {
		return e
	}
	return rankedEngine{base: e, ranker: r}
}

func (r rankedEngine) Search(ctx context.Context, q Query) (Result, error) {
	res, err := r.base.Search(ctx, q)
	if err != nil || len(res.Files) <= 1 {
		return res, err
	}
	res.Files = r.ranker.Rank(q, res.Files)
	return res, nil
}

// Factory builds a named Engine from a backend-specific handle.
type Factory func(handle any) (Engine, error)

var (
	regMu    sync.RWMutex
	registry = map[string]Factory{}
)

// Register registers a named search backend factory.
func Register(name string, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	registry[name] = f
}

// Open constructs a registered search backend by name.
func Open(name string, handle any) (Engine, error) {
	regMu.RLock()
	f, ok := registry[name]
	regMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown search backend %q", name)
	}
	return f(handle)
}
