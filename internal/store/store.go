// Package store holds the SQL shared by all database connectors. A connector only
// supplies a Dialect (schema and substring matching) and opened connections.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// Dialect describes what differs between databases.
type Dialect struct {
	Name     string
	Numbered bool     // $1 placeholders instead of ?
	Lock     string   // run first in the migration transaction
	Schema   []string // migration 1
	// NameMatch and DirMatch return a query selecting the ids of files (by name)
	// and directories (by path) that contain term.
	NameMatch func(term string) (string, any)
	DirMatch  func(term string) (string, any)
	// Glob returns a condition matching column against a * ? pattern.
	Glob func(column, pattern string) (string, any)
	// SortAfterFilter stops the planner walking the sort index when a selective
	// text filter is present.
	SortAfterFilter bool
}

// Store is a connected database.
type Store struct {
	d     Dialect
	write *sql.DB
	read  *sql.DB
}

// New migrates the database and returns a Store. write and read may be equal.
func New(ctx context.Context, d Dialect, write, read *sql.DB) (*Store, error) {
	s := &Store{d: d, write: write, read: read}
	if err := s.migrate(ctx); err != nil {
		s.Close()
		return nil, fmt.Errorf("%s migration: %w", d.Name, err)
	}
	return s, nil
}

// Close releases the connections.
func (s *Store) Close() error {
	err := s.write.Close()
	if s.read != s.write {
		if e := s.read.Close(); err == nil {
			err = e
		}
	}
	return err
}

// Ping checks the database is reachable.
func (s *Store) Ping(ctx context.Context) error { return s.read.PingContext(ctx) }

// ReadDB exposes the read-only connection pool for external query adapters
// (such as internal/search/sqlsearch).
func (s *Store) ReadDB() *sql.DB { return s.read }

// Dialect exposes the store's SQL dialect hooks for external query adapters.
func (s *Store) Dialect() Dialect { return s.d }

func (s *Store) migrate(ctx context.Context) error {
	return s.tx(ctx, func(t *tx) error {
		if s.d.Lock != "" {
			if _, err := t.exec(s.d.Lock); err != nil {
				return err
			}
		}
		if _, err := t.exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version BIGINT PRIMARY KEY)`); err != nil {
			return err
		}
		var v int64
		if err := t.row(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&v); err != nil {
			return err
		}
		if v > 1 {
			return fmt.Errorf("database schema %d is newer than this binary", v)
		}
		if v == 1 {
			return nil
		}
		for _, q := range s.d.Schema {
			if _, err := t.exec(q); err != nil {
				return fmt.Errorf("%w in %q", err, q)
			}
		}
		_, err := t.exec(`INSERT INTO schema_migrations (version) VALUES (1)`)
		return err
	})
}

func (s *Store) rebind(q string) string {
	if !s.d.Numbered {
		return q
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(q[i])
	}
	return b.String()
}

type tx struct {
	s   *Store
	ctx context.Context
	t   *sql.Tx
}

func (s *Store) tx(ctx context.Context, fn func(*tx) error) error {
	t, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer t.Rollback()
	if err := fn(&tx{s: s, ctx: ctx, t: t}); err != nil {
		return err
	}
	return t.Commit()
}

func (t *tx) exec(q string, args ...any) (sql.Result, error) {
	return t.t.ExecContext(t.ctx, t.s.rebind(q), args...)
}

func (t *tx) query(q string, args ...any) (*sql.Rows, error) {
	return t.t.QueryContext(t.ctx, t.s.rebind(q), args...)
}

func (t *tx) row(q string, args ...any) *sql.Row {
	return t.t.QueryRowContext(t.ctx, t.s.rebind(q), args...)
}

// each runs a query and calls scan for every row.
func each(rows *sql.Rows, err error, scan func(*sql.Rows) error) error {
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.write.ExecContext(ctx, s.rebind(q), args...)
}

func (s *Store) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.read.QueryContext(ctx, s.rebind(q), args...)
}

func (s *Store) row(ctx context.Context, q string, args ...any) *sql.Row {
	return s.read.QueryRowContext(ctx, s.rebind(q), args...)
}

// marks returns "?,?,?".
func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anys[T any](in []T) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

const chunkRows = 500

func chunks[T any](in []T, fn func([]T) error) error {
	for len(in) > 0 {
		n := min(len(in), chunkRows)
		if err := fn(in[:n]); err != nil {
			return err
		}
		in = in[n:]
	}
	return nil
}
