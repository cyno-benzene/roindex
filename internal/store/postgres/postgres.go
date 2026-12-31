// Package postgres is the PostgreSQL connector.
package postgres

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"roindex/internal/store"
)

var validIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func schema() []string {
	return []string{
		`DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm') THEN
				CREATE EXTENSION IF NOT EXISTS pg_trgm SCHEMA public;
			END IF;
		END $$`,
		`CREATE TABLE roots (id BIGSERIAL PRIMARY KEY, agent TEXT NOT NULL, name TEXT NOT NULL, path TEXT NOT NULL,
			source_id TEXT NOT NULL, created_at BIGINT NOT NULL, last_success_at BIGINT, UNIQUE (agent, name))`,
		`CREATE TABLE dirs (id BIGSERIAL PRIMARY KEY, root_id BIGINT NOT NULL, parent_id BIGINT NOT NULL,
			rel_path TEXT COLLATE "C" NOT NULL, path_folded TEXT COLLATE "C" NOT NULL,
			listing_hash TEXT NOT NULL, deleted_at BIGINT, UNIQUE (root_id, rel_path))`,
		`CREATE INDEX dirs_parent ON dirs (parent_id)`,
		`CREATE INDEX dirs_path ON dirs (path_folded)`,
		`CREATE INDEX dirs_path_trgm ON dirs USING gin (path_folded gin_trgm_ops)`,
		`CREATE TABLE files (id BIGSERIAL PRIMARY KEY, root_id BIGINT NOT NULL, dir_id BIGINT NOT NULL,
			name TEXT NOT NULL, name_folded TEXT COLLATE "C" NOT NULL, ext TEXT COLLATE "C" NOT NULL,
			size BIGINT NOT NULL, mtime_ns BIGINT NOT NULL,
			first_seen_at BIGINT NOT NULL, changed_at BIGINT NOT NULL, deleted_at BIGINT)`,
		`CREATE UNIQUE INDEX files_dir_name ON files (dir_id, name)`,
		`CREATE INDEX files_name ON files (name_folded, id)`,
		`CREATE INDEX files_name_trgm ON files USING gin (name_folded gin_trgm_ops)`,
		`CREATE INDEX files_ext ON files (ext, name_folded, id)`,
		`CREATE INDEX files_size ON files (size, id)`,
		`CREATE INDEX files_mtime ON files (mtime_ns, id)`,
		`CREATE INDEX files_root ON files (root_id, deleted_at)`,
		`CREATE TABLE scans (id BIGSERIAL PRIMARY KEY, root_id BIGINT NOT NULL, status TEXT NOT NULL,
			started_at BIGINT NOT NULL, finished_at BIGINT, heartbeat_at BIGINT NOT NULL,
			dirs BIGINT NOT NULL DEFAULT 0, files BIGINT NOT NULL DEFAULT 0, added BIGINT NOT NULL DEFAULT 0,
			updated BIGINT NOT NULL DEFAULT 0, removed BIGINT NOT NULL DEFAULT 0, excluded BIGINT NOT NULL DEFAULT 0,
			held BIGINT NOT NULL DEFAULT 0, errors BIGINT NOT NULL DEFAULT 0, skipped BIGINT NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX scans_root ON scans (root_id, id)`,
		`CREATE TABLE scan_requests (id BIGSERIAL PRIMARY KEY, root_id BIGINT NOT NULL,
			requested_at BIGINT NOT NULL, claimed_at BIGINT)`,
		`CREATE INDEX scan_requests_pending ON scan_requests (root_id) WHERE claimed_at IS NULL`,
		`CREATE TABLE api_keys (id TEXT PRIMARY KEY, hash TEXT NOT NULL, label TEXT NOT NULL, role TEXT NOT NULL,
			allowed_roots TEXT NOT NULL, created_at BIGINT NOT NULL, expires_at BIGINT NOT NULL DEFAULT 0,
			revoked_at BIGINT NOT NULL DEFAULT 0)`,
	}
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func globToLike(p string) string {
	return strings.NewReplacer(`*`, `%`, `?`, `_`).Replace(likeEscaper.Replace(p))
}

var dialect = store.Dialect{
	Name:     "postgres",
	Numbered: true,
	Lock:     `SELECT pg_advisory_xact_lock(7471301)`,
	Schema:   schema(),
	NameMatch: func(term string) (string, any) {
		return `SELECT id FROM files WHERE name_folded LIKE ? ESCAPE '\'`, "%" + likeEscaper.Replace(term) + "%"
	},
	DirMatch: func(term string) (string, any) {
		return `SELECT id FROM dirs WHERE path_folded LIKE ? ESCAPE '\'`, "%" + likeEscaper.Replace(term) + "%"
	},
	Glob: func(column, pattern string) (string, any) {
		return column + ` LIKE ? ESCAPE '\'`, globToLike(pattern)
	},
}

// Open connects to PostgreSQL, creates the schema if configured, and migrates.
func Open(ctx context.Context, dsn, schemaName string) (*store.Store, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if schemaName != "" {
		if !validIdent.MatchString(schemaName) {
			return nil, fmt.Errorf("invalid PostgreSQL schema name %q", schemaName)
		}
		// Ensure the schema exists before setting search_path on pooled connections.
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			return nil, err
		}
		_, err = conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{schemaName}.Sanitize())
		conn.Close(ctx)
		if err != nil {
			return nil, err
		}
		if cfg.RuntimeParams == nil {
			cfg.RuntimeParams = map[string]string{}
		}
		cfg.RuntimeParams["search_path"] = schemaName + ",public"
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return store.New(ctx, dialect, db, db)
}
