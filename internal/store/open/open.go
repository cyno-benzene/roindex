// Package open dispatches database DSNs to registered persistence connectors.
// SQLite is registered as the default zero-dependency connector alongside PostgreSQL.
package open

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"roindex/internal/config"
	"roindex/internal/store"
	"roindex/internal/store/postgres"
	"roindex/internal/store/sqlite"
)

// Opener opens a Store for a DSN scheme.
type Opener func(ctx context.Context, cfg config.Database) (*store.Store, error)

var (
	regMu    sync.RWMutex
	registry = map[string]Opener{}
)

// Register registers a persistence connector for a DSN scheme (without "://").
func Register(scheme string, fn Opener) {
	regMu.Lock()
	defer regMu.Unlock()
	registry[strings.ToLower(scheme)] = fn
}

func init() {
	Register("sqlite", func(ctx context.Context, cfg config.Database) (*store.Store, error) {
		path, ok := config.SQLitePath(cfg.DSN)
		if !ok {
			return nil, fmt.Errorf("invalid sqlite DSN")
		}
		return sqlite.Open(ctx, path)
	})
	pg := func(ctx context.Context, cfg config.Database) (*store.Store, error) {
		return postgres.Open(ctx, cfg.DSN, cfg.Schema)
	}
	Register("postgres", pg)
	Register("postgresql", pg)
}

// Open connects to the database named by cfg using its registered connector
// and runs migrations.
func Open(ctx context.Context, cfg config.Database) (*store.Store, error) {
	scheme, _, ok := strings.Cut(cfg.DSN, "://")
	if !ok || scheme == "" {
		return nil, fmt.Errorf("unsupported database DSN scheme")
	}
	regMu.RLock()
	fn, exists := registry[strings.ToLower(scheme)]
	regMu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("unsupported database DSN scheme %q", scheme)
	}
	return fn(ctx, cfg)
}
