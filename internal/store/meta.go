package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Scan states.
const (
	StatusRunning   = "running"
	StatusSuccess   = "success"
	StatusPartial   = "partial" // some directories could not be listed
	StatusHeld      = "held"    // removals withheld by a guard
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
	StatusStalled   = "stalled"
)

// ErrNotFound is returned for missing records.
var ErrNotFound = errors.New("not found")

// ErrScanRunning means another process is scanning the root.
var ErrScanRunning = errors.New("a scan of this root is already running")

// Root is an indexed mount.
type Root struct {
	ID          int64  `json:"id"`
	Agent       string `json:"agent"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	SourceID    string `json:"source,omitempty"`
	LastSuccess int64  `json:"last_success_at,omitempty"`
	LastStatus  string `json:"last_status,omitempty"`
	LastStarted int64  `json:"last_scan_started_at,omitempty"`
	LiveFiles   int64  `json:"live_files"`
}

// Counts are the figures of one scan.
type Counts struct {
	Dirs     int64 `json:"dirs"`
	Files    int64 `json:"files"`
	Added    int64 `json:"added"`
	Updated  int64 `json:"updated"`
	Removed  int64 `json:"removed"`
	Excluded int64 `json:"excluded"`
	Held     int64 `json:"held"`
	Errors   int64 `json:"errors"`
	Skipped  int64 `json:"skipped"`
}

// Scan is one scan record.
type Scan struct {
	ID       int64  `json:"id"`
	RootID   int64  `json:"root_id"`
	Root     string `json:"root"`
	Agent    string `json:"agent"`
	Status   string `json:"status"`
	Started  int64  `json:"started_at"`
	Finished int64  `json:"finished_at,omitempty"`
	Counts
	Error string `json:"error,omitempty"`
}

// EnsureRoot creates or updates the record of a configured root.
func (s *Store) EnsureRoot(ctx context.Context, agent, name, path string) (Root, error) {
	r := Root{Agent: agent, Name: name, Path: path}
	var last sql.NullInt64
	err := s.write.QueryRowContext(ctx, s.rebind(`INSERT INTO roots (agent, name, path, source_id, created_at) VALUES (?,?,?,'',?)
		ON CONFLICT (agent, name) DO UPDATE SET path = excluded.path
		RETURNING id, source_id, last_success_at`), agent, name, path, time.Now().Unix()).Scan(&r.ID, &r.SourceID, &last)
	r.LastSuccess = last.Int64
	return r, err
}

// RootSucceeded records the source and time of a usable scan.
func (s *Store) RootSucceeded(ctx context.Context, rootID int64, source string, at int64) error {
	_, err := s.exec(ctx, `UPDATE roots SET source_id = ?, last_success_at = ? WHERE id = ?`, source, at, rootID)
	return err
}

// Roots lists all roots with their latest scan.
func (s *Store) Roots(ctx context.Context) ([]Root, error) {
	out := []Root{}
	rows, err := s.query(ctx, `SELECT r.id, r.agent, r.name, r.path, r.source_id, COALESCE(r.last_success_at,0),
		COALESCE(sc.status,''), COALESCE(sc.started_at,0),
		(SELECT COUNT(*) FROM files f WHERE f.root_id = r.id AND f.deleted_at IS NULL)
		FROM roots r LEFT JOIN scans sc ON sc.id = (SELECT MAX(id) FROM scans WHERE root_id = r.id)
		ORDER BY r.agent, r.name`)
	err = each(rows, err, func(rs *sql.Rows) error {
		var r Root
		err := rs.Scan(&r.ID, &r.Agent, &r.Name, &r.Path, &r.SourceID, &r.LastSuccess, &r.LastStatus, &r.LastStarted, &r.LiveFiles)
		out = append(out, r)
		return err
	})
	return out, err
}

// StartScan records a new scan. A running scan whose heartbeat is older than
// stale is treated as dead.
func (s *Store) StartScan(ctx context.Context, rootID int64, stale time.Duration) (int64, error) {
	now := time.Now().Unix()
	var id int64
	err := s.tx(ctx, func(t *tx) error {
		if _, err := t.exec(`UPDATE scans SET status = ?, finished_at = ?, error = 'interrupted'
			WHERE root_id = ? AND status IN (?, ?) AND heartbeat_at < ?`,
			StatusFailed, now, rootID, StatusRunning, StatusStalled, now-int64(stale.Seconds())); err != nil {
			return err
		}
		var n int
		if err := t.row(`SELECT COUNT(*) FROM scans WHERE root_id = ? AND status = ?`, rootID, StatusRunning).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrScanRunning
		}
		return t.row(`INSERT INTO scans (root_id, status, started_at, heartbeat_at) VALUES (?,?,?,?) RETURNING id`,
			rootID, StatusRunning, now, now).Scan(&id)
	})
	return id, err
}

// UpdateScan stores progress, or the outcome when finished is true.
func (s *Store) UpdateScan(ctx context.Context, id int64, status string, c Counts, msg string, finished bool) error {
	now := time.Now().Unix()
	var end any
	if finished {
		end = now
	}
	_, err := s.exec(ctx, `UPDATE scans SET status=?, heartbeat_at=?, finished_at=?, dirs=?, files=?, added=?, updated=?,
		removed=?, excluded=?, held=?, errors=?, skipped=?, error=? WHERE id=?`,
		status, now, end, c.Dirs, c.Files, c.Added, c.Updated, c.Removed, c.Excluded, c.Held, c.Errors, c.Skipped, msg, id)
	return err
}

// Scans returns recent scans, newest first, limited to rootIDs when not nil.
func (s *Store) Scans(ctx context.Context, rootIDs []int64, limit int) ([]Scan, error) {
	out := []Scan{}
	where, args := "1=1", []any{}
	if rootIDs != nil {
		if len(rootIDs) == 0 {
			return out, nil
		}
		where, args = "s.root_id IN ("+marks(len(rootIDs))+")", anys(rootIDs)
	}
	rows, err := s.query(ctx, `SELECT s.id, s.root_id, r.name, r.agent, s.status, s.started_at, COALESCE(s.finished_at,0),
		s.dirs, s.files, s.added, s.updated, s.removed, s.excluded, s.held, s.errors, s.skipped, s.error
		FROM scans s JOIN roots r ON r.id = s.root_id WHERE `+where+` ORDER BY s.id DESC LIMIT ?`, append(args, limit)...)
	err = each(rows, err, func(rs *sql.Rows) error {
		var v Scan
		err := rs.Scan(&v.ID, &v.RootID, &v.Root, &v.Agent, &v.Status, &v.Started, &v.Finished,
			&v.Dirs, &v.Files, &v.Added, &v.Updated, &v.Removed, &v.Excluded, &v.Held, &v.Errors, &v.Skipped, &v.Error)
		out = append(out, v)
		return err
	})
	return out, err
}

// RequestScan queues a scan for whichever agent owns the root.
func (s *Store) RequestScan(ctx context.Context, rootID int64) error {
	var n int
	if err := s.row(ctx, `SELECT COUNT(*) FROM roots WHERE id = ?`, rootID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	_, err := s.exec(ctx, `INSERT INTO scan_requests (root_id, requested_at) VALUES (?,?)`, rootID, time.Now().Unix())
	return err
}

// ClaimRequests takes all pending requests for a root and reports whether there were any.
func (s *Store) ClaimRequests(ctx context.Context, rootID int64) (bool, error) {
	// Check on the read pool first so idle polling takes no write lock.
	var n int64
	err := s.row(ctx, `SELECT COUNT(*) FROM scan_requests WHERE root_id = ? AND claimed_at IS NULL`, rootID).Scan(&n)
	if err != nil || n == 0 {
		return false, err
	}
	res, err := s.exec(ctx, `UPDATE scan_requests SET claimed_at = ? WHERE root_id = ? AND claimed_at IS NULL`, time.Now().Unix(), rootID)
	if err != nil {
		return false, err
	}
	n, err = res.RowsAffected()
	return n > 0, err
}

// APIKey is a stored key; the secret itself is never kept.
type APIKey struct {
	ID      string
	Hash    string
	Label   string
	Role    string
	Roots   []string // empty means all
	Created int64
	Expires int64
	Revoked int64
}

// AddKey stores a key.
func (s *Store) AddKey(ctx context.Context, k APIKey) error {
	_, err := s.exec(ctx, `INSERT INTO api_keys (id, hash, label, role, allowed_roots, created_at, expires_at) VALUES (?,?,?,?,?,?,?)`,
		k.ID, k.Hash, k.Label, k.Role, strings.Join(k.Roots, ","), k.Created, k.Expires)
	return err
}

// Key returns the key with the given public id.
func (s *Store) Key(ctx context.Context, id string) (APIKey, error) {
	keys, err := s.keys(ctx, `WHERE id = ?`, id)
	if err != nil {
		return APIKey{}, err
	}
	if len(keys) == 0 {
		return APIKey{}, ErrNotFound
	}
	return keys[0], nil
}

// Keys lists all keys.
func (s *Store) Keys(ctx context.Context) ([]APIKey, error) {
	return s.keys(ctx, `ORDER BY created_at, id`)
}

func (s *Store) keys(ctx context.Context, tail string, args ...any) ([]APIKey, error) {
	var out []APIKey
	rows, err := s.query(ctx, `SELECT id, hash, label, role, allowed_roots, created_at, expires_at, revoked_at FROM api_keys `+tail, args...)
	err = each(rows, err, func(r *sql.Rows) error {
		var k APIKey
		var roots string
		err := r.Scan(&k.ID, &k.Hash, &k.Label, &k.Role, &roots, &k.Created, &k.Expires, &k.Revoked)
		if roots != "" {
			k.Roots = strings.Split(roots, ",")
		}
		out = append(out, k)
		return err
	})
	return out, err
}

// File is one stored file record returned by direct ID lookup.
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

// File returns one file if it is within the allowed roots.
func (s *Store) File(ctx context.Context, id int64, allowed []int64) (File, error) {
	where, args := "f.id = ?", []any{id}
	if allowed != nil {
		if len(allowed) == 0 {
			return File{}, ErrNotFound
		}
		where += " AND f.root_id IN (" + marks(len(allowed)) + ")"
		args = append(args, anys(allowed)...)
	}
	var out []File
	rows, err := s.query(ctx, `SELECT f.id, r.agent, r.name, r.path, d.rel_path, f.name, f.ext, f.size, f.mtime_ns,
		f.first_seen_at, f.changed_at, f.deleted_at, COALESCE(r.last_success_at,0)
		FROM files f JOIN dirs d ON d.id = f.dir_id JOIN roots r ON r.id = f.root_id WHERE `+where, args...)
	err = each(rows, err, func(rs *sql.Rows) error {
		var f File
		var rootPath, dir string
		var mtime, first, changed int64
		var del sql.NullInt64
		err := rs.Scan(&f.ID, &f.Agent, &f.Root, &rootPath, &dir, &f.Name, &f.Ext, &f.Size, &mtime, &first, &changed, &del, &f.Scanned)
		f.Path = join(dir, f.Name)
		sep := "/"
		if strings.Contains(rootPath, `\`) {
			sep = `\`
		}
		f.Full = strings.TrimRight(rootPath, `/\`) + sep + strings.ReplaceAll(f.Path, "/", sep)
		f.Mtime = time.Unix(0, mtime).UTC()
		f.First = time.Unix(first, 0).UTC()
		f.Changed = time.Unix(changed, 0).UTC()
		f.Deleted = del.Valid
		out = append(out, f)
		return err
	})
	if err != nil {
		return File{}, err
	}
	if len(out) == 0 {
		return File{}, ErrNotFound
	}
	return out[0], nil
}

// RevokeKey disables a key.
func (s *Store) RevokeKey(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `UPDATE api_keys SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
