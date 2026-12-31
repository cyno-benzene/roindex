// Package sqlite is the SQLite connector (pure Go, no cgo).
package sqlite

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	_ "modernc.org/sqlite" // driver

	"roindex/internal/store"
)

func fts(table, source, column string) []string {
	return []string{
		`CREATE VIRTUAL TABLE ` + table + ` USING fts5(` + column + `, content='` + source + `', content_rowid='id', tokenize='trigram case_sensitive 1')`,
		`CREATE TRIGGER ` + table + `_ai AFTER INSERT ON ` + source + ` BEGIN
			INSERT INTO ` + table + ` (rowid, ` + column + `) VALUES (new.id, new.` + column + `); END`,
		`CREATE TRIGGER ` + table + `_ad AFTER DELETE ON ` + source + ` BEGIN
			INSERT INTO ` + table + ` (` + table + `, rowid, ` + column + `) VALUES ('delete', old.id, old.` + column + `); END`,
	}
}

func schema() []string {
	s := []string{
		`CREATE TABLE roots (id INTEGER PRIMARY KEY AUTOINCREMENT, agent TEXT NOT NULL, name TEXT NOT NULL, path TEXT NOT NULL,
			source_id TEXT NOT NULL, created_at INTEGER NOT NULL, last_success_at INTEGER, UNIQUE (agent, name))`,
		`CREATE TABLE dirs (id INTEGER PRIMARY KEY AUTOINCREMENT, root_id INTEGER NOT NULL, parent_id INTEGER NOT NULL,
			rel_path TEXT NOT NULL, path_folded TEXT NOT NULL, listing_hash TEXT NOT NULL, deleted_at INTEGER, UNIQUE (root_id, rel_path))`,
		`CREATE INDEX dirs_parent ON dirs (parent_id)`,
		`CREATE INDEX dirs_path ON dirs (path_folded)`,
		`CREATE TABLE files (id INTEGER PRIMARY KEY AUTOINCREMENT, root_id INTEGER NOT NULL, dir_id INTEGER NOT NULL,
			name TEXT NOT NULL, name_folded TEXT NOT NULL, ext TEXT NOT NULL, size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL,
			first_seen_at INTEGER NOT NULL, changed_at INTEGER NOT NULL, deleted_at INTEGER)`,
		`CREATE UNIQUE INDEX files_dir_name ON files (dir_id, name)`,
		`CREATE INDEX files_name ON files (name_folded, id)`,
		`CREATE INDEX files_ext ON files (ext, name_folded, id)`,
		`CREATE INDEX files_size ON files (size, id)`,
		`CREATE INDEX files_mtime ON files (mtime_ns, id)`,
		`CREATE INDEX files_root ON files (root_id, deleted_at)`,
		`CREATE TABLE scans (id INTEGER PRIMARY KEY AUTOINCREMENT, root_id INTEGER NOT NULL, status TEXT NOT NULL,
			started_at INTEGER NOT NULL, finished_at INTEGER, heartbeat_at INTEGER NOT NULL,
			dirs INTEGER NOT NULL DEFAULT 0, files INTEGER NOT NULL DEFAULT 0, added INTEGER NOT NULL DEFAULT 0,
			updated INTEGER NOT NULL DEFAULT 0, removed INTEGER NOT NULL DEFAULT 0, excluded INTEGER NOT NULL DEFAULT 0,
			held INTEGER NOT NULL DEFAULT 0, errors INTEGER NOT NULL DEFAULT 0, skipped INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX scans_root ON scans (root_id, id)`,
		`CREATE TABLE scan_requests (id INTEGER PRIMARY KEY AUTOINCREMENT, root_id INTEGER NOT NULL,
			requested_at INTEGER NOT NULL, claimed_at INTEGER)`,
		`CREATE INDEX scan_requests_pending ON scan_requests (root_id) WHERE claimed_at IS NULL`,
		`CREATE TABLE api_keys (id TEXT PRIMARY KEY, hash TEXT NOT NULL, label TEXT NOT NULL, role TEXT NOT NULL,
			allowed_roots TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL DEFAULT 0,
			revoked_at INTEGER NOT NULL DEFAULT 0)`,
	}
	s = append(s, fts("files_fts", "files", "name_folded")...)
	return append(s, fts("dirs_fts", "dirs", "path_folded")...)
}

func phrase(term string) string { return `"` + strings.ReplaceAll(term, `"`, `""`) + `"` }

var dialect = store.Dialect{
	Name:   "sqlite",
	Schema: schema(),
	NameMatch: func(term string) (string, any) {
		return `SELECT rowid FROM files_fts WHERE files_fts MATCH ?`, phrase(term)
	},
	DirMatch: func(term string) (string, any) {
		return `SELECT rowid FROM dirs_fts WHERE dirs_fts MATCH ?`, phrase(term)
	},
	Glob: func(column, pattern string) (string, any) {
		// [ starts a character class in GLOB; make it literal.
		return column + ` GLOB ?`, strings.ReplaceAll(pattern, "[", "[[]")
	},
	SortAfterFilter: true,
}

func dsn(path string, extra ...string) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(30000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "temp_store(MEMORY)")
	q.Add("_pragma", "cache_size(-32768)")
	for i := 0; i+1 < len(extra); i += 2 {
		q.Add(extra[i], extra[i+1])
	}
	p := filepath.ToSlash(path)
	p = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(p)
	return "file:" + p + "?" + q.Encode()
}

// Open creates the database if needed and migrates it.
func Open(ctx context.Context, path string) (*store.Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// A single writer connection serialises writes within the process.
	w, err := sql.Open("sqlite", dsn(path, "_txlock", "immediate"))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	r, err := sql.Open("sqlite", dsn(path, "_pragma", "query_only(1)"))
	if err != nil {
		w.Close()
		return nil, err
	}
	n := max(4, runtime.NumCPU())
	r.SetMaxOpenConns(n)
	r.SetMaxIdleConns(n)
	s, err := store.New(ctx, dialect, w, r)
	if err != nil {
		return nil, err
	}
	// The index lists file names, so keep it private.
	_ = os.Chmod(path, 0o600)
	return s, nil
}
