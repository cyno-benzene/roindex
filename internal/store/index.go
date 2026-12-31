package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"roindex/internal/textutil"
	"roindex/internal/walker"
)

// DirState is what the scanner keeps in memory about an indexed directory.
type DirState struct {
	ID      int64
	Hash    string
	Deleted bool
}

// Change is a directory whose listing differs from the index.
type Change struct {
	Rel      string
	Depth    int
	Hash     string
	Complete bool
	Entries  []walker.Entry
}

// Removal is something in the index that a complete listing no longer contains.
type Removal struct {
	ID  int64
	Rel string
}

// HashUpdate is a listing hash to store once removals are applied.
type HashUpdate struct {
	DirID int64
	Hash  string
}

// Delta is the result of applying a batch of changes.
type Delta struct {
	Added, Updated int64
	Files, Dirs    []Removal
	Hashes         []HashUpdate
}

// LoadDirs returns every directory of a root keyed by relative path, creating the
// root directory if needed.
func (s *Store) LoadDirs(ctx context.Context, rootID int64) (map[string]*DirState, error) {
	if _, err := s.exec(ctx, `INSERT INTO dirs (root_id, parent_id, rel_path, path_folded, listing_hash)
		VALUES (?, 0, '', '', '') ON CONFLICT (root_id, rel_path) DO NOTHING`, rootID); err != nil {
		return nil, err
	}
	out := map[string]*DirState{}
	rows, err := s.query(ctx, `SELECT id, rel_path, listing_hash, deleted_at FROM dirs WHERE root_id = ?`, rootID)
	err = each(rows, err, func(r *sql.Rows) error {
		var d DirState
		var rel string
		var del sql.NullInt64
		if err := r.Scan(&d.ID, &rel, &d.Hash, &del); err != nil {
			return err
		}
		d.Deleted = del.Valid
		out[rel] = &d
		return nil
	})
	return out, err
}

func join(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

type oldFile struct {
	id, size, mtime int64
	deleted         bool
}

type newFile struct {
	dirID, size, mtime int64
	name               string
}

// Apply writes additions and modifications and reports removals without applying
// them. It updates dirs to match. All of it happens in one transaction.
func (s *Store) Apply(ctx context.Context, rootID, now int64, changes []Change, dirs map[string]*DirState) (Delta, error) {
	var delta Delta
	// Parents first, one depth at a time, so child directories have ids in time.
	slices.SortStableFunc(changes, func(a, b Change) int { return a.Depth - b.Depth })
	err := s.tx(ctx, func(t *tx) error {
		for start := 0; start < len(changes); {
			end := start
			for end < len(changes) && changes[end].Depth == changes[start].Depth {
				end++
			}
			if err := t.ensureChildren(rootID, changes[start:end], dirs); err != nil {
				return err
			}
			start = end
		}
		ids := make([]int64, 0, len(changes))
		for _, c := range changes {
			st, ok := dirs[c.Rel]
			if !ok {
				return errors.New("index inconsistency: unknown directory " + c.Rel)
			}
			ids = append(ids, st.ID)
		}
		files := map[int64]map[string]oldFile{}
		children := map[int64][]Removal{}
		err := chunks(ids, func(part []int64) error {
			rows, err := t.query(`SELECT id, dir_id, name, size, mtime_ns, deleted_at FROM files WHERE dir_id IN (`+marks(len(part))+`)`, anys(part)...)
			err = each(rows, err, func(r *sql.Rows) error {
				var f oldFile
				var dirID int64
				var name string
				var del sql.NullInt64
				if err := r.Scan(&f.id, &dirID, &name, &f.size, &f.mtime, &del); err != nil {
					return err
				}
				f.deleted = del.Valid
				if files[dirID] == nil {
					files[dirID] = map[string]oldFile{}
				}
				files[dirID][name] = f
				return nil
			})
			if err != nil {
				return err
			}
			rows, err = t.query(`SELECT id, parent_id, rel_path FROM dirs WHERE deleted_at IS NULL AND parent_id IN (`+marks(len(part))+`)`, anys(part)...)
			return each(rows, err, func(r *sql.Rows) error {
				var d Removal
				var parent int64
				if err := r.Scan(&d.ID, &parent, &d.Rel); err != nil {
					return err
				}
				children[parent] = append(children[parent], d)
				return nil
			})
		})
		if err != nil {
			return err
		}

		var inserts []newFile
		var updates [][4]any // id, size, mtime, changed_at
		hashes := []HashUpdate{}
		for _, c := range changes {
			st := dirs[c.Rel]
			old := files[st.ID]
			seenFiles := map[string]bool{}
			seenDirs := map[string]bool{}
			for _, e := range c.Entries {
				if e.IsDir {
					seenDirs[join(c.Rel, e.Name)] = true
					continue
				}
				seenFiles[e.Name] = true
				o, ok := old[e.Name]
				switch {
				case !ok:
					inserts = append(inserts, newFile{st.ID, e.Size, e.MtimeNS, e.Name})
					delta.Added++
				case o.deleted:
					updates = append(updates, [4]any{o.id, e.Size, e.MtimeNS, now})
					delta.Added++
				case o.size != e.Size || o.mtime != e.MtimeNS:
					updates = append(updates, [4]any{o.id, e.Size, e.MtimeNS, now})
					delta.Updated++
				}
			}
			hash := c.Hash
			if !c.Complete {
				hash = "" // never remove from, or trust, a partial listing
			} else {
				removed := false
				for name, o := range old {
					if !o.deleted && !seenFiles[name] {
						delta.Files = append(delta.Files, Removal{o.id, join(c.Rel, name)})
						removed = true
					}
				}
				for _, d := range children[st.ID] {
					if !seenDirs[d.Rel] {
						delta.Dirs = append(delta.Dirs, d)
						removed = true
					}
				}
				if removed {
					delta.Hashes = append(delta.Hashes, HashUpdate{st.ID, hash})
					hash = "" // diff again next time unless the removals are applied
				}
			}
			if hash != st.Hash {
				hashes = append(hashes, HashUpdate{st.ID, hash})
				st.Hash = hash
			}
		}
		if err := t.insertFiles(rootID, now, inserts); err != nil {
			return err
		}
		if err := t.updateFiles(updates); err != nil {
			return err
		}
		return t.setHashes(hashes)
	})
	return delta, err
}

// ensureChildren inserts or revives the subdirectories listed by changes.
func (t *tx) ensureChildren(rootID int64, changes []Change, dirs map[string]*DirState) error {
	type child struct {
		parent int64
		rel    string
	}
	var add []child
	var revive []int64
	for _, c := range changes {
		st, ok := dirs[c.Rel]
		if !ok {
			return errors.New("index inconsistency: unknown directory " + c.Rel)
		}
		for _, e := range c.Entries {
			if !e.IsDir {
				continue
			}
			rel := join(c.Rel, e.Name)
			switch d := dirs[rel]; {
			case d == nil:
				add = append(add, child{st.ID, rel})
			case d.Deleted:
				revive = append(revive, d.ID)
				d.Deleted = false
			}
		}
	}
	err := chunks(add, func(part []child) error {
		args := make([]any, 0, len(part)*4)
		for _, c := range part {
			args = append(args, rootID, c.parent, c.rel, textutil.Fold(c.rel))
		}
		rows, err := t.query(`INSERT INTO dirs (root_id, parent_id, rel_path, path_folded, listing_hash) VALUES `+
			strings.TrimSuffix(strings.Repeat("(?,?,?,?,''),", len(part)), ",")+` RETURNING id, rel_path`, args...)
		return each(rows, err, func(r *sql.Rows) error {
			var id int64
			var rel string
			if err := r.Scan(&id, &rel); err != nil {
				return err
			}
			dirs[rel] = &DirState{ID: id}
			return nil
		})
	})
	if err != nil {
		return err
	}
	return chunks(revive, func(part []int64) error {
		_, err := t.exec(`UPDATE dirs SET deleted_at = NULL WHERE id IN (`+marks(len(part))+`)`, anys(part)...)
		return err
	})
}

func (t *tx) insertFiles(rootID, now int64, in []newFile) error {
	return chunks(in, func(part []newFile) error {
		args := make([]any, 0, len(part)*9)
		for _, f := range part {
			args = append(args, rootID, f.dirID, f.name, textutil.Fold(f.name), textutil.Ext(f.name), f.size, f.mtime, now, now)
		}
		_, err := t.exec(`INSERT INTO files (root_id, dir_id, name, name_folded, ext, size, mtime_ns, first_seen_at, changed_at) VALUES `+
			strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?),", len(part)), ","), args...)
		return err
	})
}

func (t *tx) updateFiles(in [][4]any) error {
	const row = "(CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT)),"
	return chunks(in, func(part [][4]any) error {
		args := make([]any, 0, len(part)*4)
		for _, u := range part {
			args = append(args, u[:]...)
		}
		_, err := t.exec(`WITH v(id, size, mtime_ns, changed_at) AS (VALUES `+strings.TrimSuffix(strings.Repeat(row, len(part)), ",")+`)
			UPDATE files SET size = v.size, mtime_ns = v.mtime_ns, changed_at = v.changed_at, deleted_at = NULL
			FROM v WHERE files.id = v.id`, args...)
		return err
	})
}

func (t *tx) setHashes(in []HashUpdate) error {
	return chunks(in, func(part []HashUpdate) error {
		args := make([]any, 0, len(part)*2)
		for _, h := range part {
			args = append(args, h.DirID, h.Hash)
		}
		_, err := t.exec(`WITH v(id, hash) AS (VALUES `+
			strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT),CAST(? AS TEXT)),", len(part)), ",")+`)
			UPDATE dirs SET listing_hash = v.hash FROM v WHERE dirs.id = v.id`, args...)
		return err
	})
}

const subtree = `SELECT id FROM dirs WHERE root_id = ? AND (id = ? OR (rel_path >= ? AND rel_path < ?))`

func subtreeArgs(rootID int64, d Removal) []any {
	// '0' is the character after '/', so this range is exactly the descendants.
	return []any{rootID, d.ID, d.Rel + "/", d.Rel + "0"}
}

// CountLive returns the number of live files in a root.
func (s *Store) CountLive(ctx context.Context, rootID int64) (int64, error) {
	var n int64
	err := s.row(ctx, `SELECT COUNT(*) FROM files WHERE root_id = ? AND deleted_at IS NULL`, rootID).Scan(&n)
	return n, err
}

// CountSubtree returns the number of live files under a directory.
func (s *Store) CountSubtree(ctx context.Context, rootID int64, d Removal) (int64, error) {
	var n int64
	err := s.row(ctx, `SELECT COUNT(*) FROM files WHERE deleted_at IS NULL AND dir_id IN (`+subtree+`)`, subtreeArgs(rootID, d)...).Scan(&n)
	return n, err
}

// ApplyRemovals soft-deletes files and directory trees in one transaction.
func (s *Store) ApplyRemovals(ctx context.Context, rootID, now int64, files, dirs []Removal, hashes []HashUpdate) error {
	ids := make([]int64, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	return s.tx(ctx, func(t *tx) error {
		err := chunks(ids, func(part []int64) error {
			_, err := t.exec(`UPDATE files SET deleted_at = ? WHERE deleted_at IS NULL AND id IN (`+marks(len(part))+`)`,
				append([]any{now}, anys(part)...)...)
			return err
		})
		if err != nil {
			return err
		}
		for _, d := range dirs {
			args := append([]any{now}, subtreeArgs(rootID, d)...)
			if _, err := t.exec(`UPDATE files SET deleted_at = ? WHERE deleted_at IS NULL AND dir_id IN (`+subtree+`)`, args...); err != nil {
				return err
			}
			if _, err := t.exec(`UPDATE dirs SET deleted_at = ?, listing_hash = '' WHERE deleted_at IS NULL AND id IN (`+subtree+`)`, args...); err != nil {
				return err
			}
		}
		return t.setHashes(hashes)
	})
}

// Purge removes rows that were soft-deleted before cutoff.
func (s *Store) Purge(ctx context.Context, rootID, cutoff int64) error {
	return s.tx(ctx, func(t *tx) error {
		if _, err := t.exec(`DELETE FROM files WHERE root_id = ? AND deleted_at < ?`, rootID, cutoff); err != nil {
			return err
		}
		_, err := t.exec(`DELETE FROM dirs WHERE root_id = ? AND deleted_at < ?
			AND NOT EXISTS (SELECT 1 FROM files f WHERE f.dir_id = dirs.id)`, rootID, cutoff)
		return err
	})
}
