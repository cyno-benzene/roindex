// Package sqlsearch implements search.Engine on top of a relational SQL Store
// (SQLite FTS5 trigram or PostgreSQL pg_trgm).
package sqlsearch

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"roindex/internal/search"
	"roindex/internal/store"
	"roindex/internal/textutil"
)

func init() {
	search.Register("sql", func(handle any) (search.Engine, error) {
		s, ok := handle.(*store.Store)
		if !ok {
			return nil, errors.New("sql search backend requires *store.Store")
		}
		return New(s), nil
	})
}

// Engine executes search queries against a SQL Store.
type Engine struct {
	store *store.Store
	db    *sql.DB
	d     store.Dialect
}

// New returns a SQL-backed search.Engine for s.
func New(s *store.Store) *Engine {
	return &Engine{
		store: s,
		db:    s.ReadDB(),
		d:     s.Dialect(),
	}
}

func bad(msg string) error { return errors.Join(search.ErrBadQuery, errors.New(msg)) }

type cursor struct {
	Sort  string `json:"s"`
	Value string `json:"v"`
	ID    int64  `json:"i"`
}

const selectFile = `SELECT f.id, r.agent, r.name, r.path, d.rel_path, f.name, f.name_folded, f.ext, f.size, f.mtime_ns,
	f.first_seen_at, f.changed_at, f.deleted_at, COALESCE(r.last_success_at,0)
	FROM files f JOIN dirs d ON d.id = f.dir_id JOIN roots r ON r.id = f.root_id`

func join(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anys[T any](in []T) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

func (e *Engine) rebind(q string) string {
	if !e.d.Numbered {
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

func scanFile(rs *sql.Rows) (search.File, string, error) {
	var f search.File
	var rootPath, dir, folded string
	var mtime, first, changed int64
	var del sql.NullInt64
	err := rs.Scan(&f.ID, &f.Agent, &f.Root, &rootPath, &dir, &f.Name, &folded, &f.Ext, &f.Size, &mtime, &first, &changed, &del, &f.Scanned)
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
	return f, folded, err
}

type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, args ...any) {
	w.conds = append(w.conds, cond)
	w.args = append(w.args, args...)
}

func (w *where) in(column string, values []any) {
	if len(values) == 0 {
		w.add("1=0")
		return
	}
	w.add(column+" IN ("+marks(len(values))+")", values...)
}

// globLiteral makes * and ? in a short term match any character rather than
// failing; both are invalid in SMB file names.
func globLiteral(s string) string { return strings.ReplaceAll(s, "*", "?") }

func (e *Engine) filter(q search.Query, scope string) (w where, textFiltered bool, err error) {
	if !q.IncludeDeleted {
		w.add("f.deleted_at IS NULL")
	}
	if q.AllowedRoots != nil {
		w.in("f.root_id", anys(q.AllowedRoots))
	}
	if len(q.Root) > 0 {
		w.add("f.root_id IN (SELECT id FROM roots WHERE name IN ("+marks(len(q.Root))+"))", anys(q.Root)...)
	}
	if len(q.Agent) > 0 {
		w.add("f.root_id IN (SELECT id FROM roots WHERE agent IN ("+marks(len(q.Agent))+"))", anys(q.Agent)...)
	}
	if len(q.Ext) > 0 {
		exts := make([]any, len(q.Ext))
		for i, ext := range q.Ext {
			exts[i] = textutil.Fold(strings.TrimPrefix(ext, "."))
		}
		w.in("f.ext", exts)
	}
	if q.Type != "" {
		exts, ok := textutil.CategoryExts(q.Type)
		if !ok {
			return w, false, bad("type must be one of " + strings.Join(textutil.Categories(), ", "))
		}
		w.in("f.ext", anys(exts))
	}
	if q.MinSize != nil {
		w.add("f.size >= ?", *q.MinSize)
	}
	if q.MaxSize != nil {
		w.add("f.size <= ?", *q.MaxSize)
	}
	if !q.ModifiedAfter.IsZero() {
		w.add("f.mtime_ns >= ?", q.ModifiedAfter.UnixNano())
	}
	if !q.ModifiedBefore.IsZero() {
		w.add("f.mtime_ns < ?", q.ModifiedBefore.UnixNano())
	}
	if p := strings.Trim(strings.ReplaceAll(q.PathPrefix, `\`, "/"), "/"); p != "" {
		p = textutil.Fold(p)
		w.add("f.dir_id IN (SELECT id FROM dirs WHERE path_folded = ? OR (path_folded >= ? AND path_folded < ?))", p, p+"/", p+"0")
	}
	if q.Name != "" {
		name := textutil.Fold(q.Name)
		if !strings.ContainsAny(name, "*?") {
			w.add("f.name_folded = ?", name)
		} else {
			for _, lit := range strings.FieldsFunc(name, func(r rune) bool { return r == '*' || r == '?' || r == '[' || r == ']' }) {
				if utf8.RuneCountInString(lit) >= 3 {
					sub, arg := e.d.NameMatch(lit)
					w.add("f.id IN ("+sub+")", arg)
					textFiltered = true
				}
			}
			cond, arg := e.d.Glob("f.name_folded", name)
			w.add(cond, arg)
		}
	}

	var short []string
	for _, term := range strings.Fields(textutil.Fold(q.Text)) {
		if strings.ContainsRune(term, 0) {
			return w, false, bad("q contains a NUL byte")
		}
		if utf8.RuneCountInString(term) < 3 {
			short = append(short, term)
			continue
		}
		switch scope {
		case search.ScopeName:
			nameSQL, nameArg := e.d.NameMatch(term)
			w.add("f.id IN ("+nameSQL+")", nameArg)
		case search.ScopePath:
			dirSQL, dirArg := e.d.DirMatch(term)
			w.add("f.dir_id IN ("+dirSQL+")", dirArg)
		default: // search.ScopeBoth
			nameSQL, nameArg := e.d.NameMatch(term)
			dirSQL, dirArg := e.d.DirMatch(term)
			w.add("f.id IN ("+nameSQL+" UNION ALL SELECT id FROM files WHERE dir_id IN ("+dirSQL+"))", nameArg, dirArg)
		}
		textFiltered = true
	}

	narrowed := textFiltered || q.Name != "" || q.PathPrefix != "" || len(q.Ext) > 0 || q.Type != ""
	for _, term := range short {
		pat := "*" + globLiteral(term) + "*"
		switch scope {
		case search.ScopeName:
			if narrowed {
				cond, arg := e.d.Glob("f.name_folded", pat)
				w.add(cond, arg)
			} else {
				w.add("f.name_folded >= ? AND f.name_folded < ?", term, term+"\U0010FFFF")
			}
		case search.ScopePath:
			dirCond, dirArg := e.d.Glob("path_folded", pat)
			w.add("f.dir_id IN (SELECT id FROM dirs WHERE "+dirCond+")", dirArg)
		default: // search.ScopeBoth
			if narrowed {
				nameCond, nameArg := e.d.Glob("f.name_folded", pat)
				dirCond, dirArg := e.d.Glob("path_folded", pat)
				w.add("("+nameCond+" OR f.dir_id IN (SELECT id FROM dirs WHERE "+dirCond+"))", nameArg, dirArg)
			} else {
				w.add("f.name_folded >= ? AND f.name_folded < ?", term, term+"\U0010FFFF")
			}
		}
	}
	if len(w.conds) == 0 {
		w.add("1=1")
	}
	return w, textFiltered, nil
}

// Search runs a query with explicit scope (name, path, or both) and keyset pagination.
func (e *Engine) Search(ctx context.Context, q search.Query) (search.Result, error) {
	res := search.Result{Files: []search.File{}}
	scope, err := search.NormalizeScope(q.Scope)
	if err != nil {
		return res, err
	}
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.Limit < 1 || q.Limit > 1000 {
		return res, bad("limit must be between 1 and 1000")
	}
	if q.Sort == "" {
		q.Sort = "name"
	}
	key, desc := strings.CutPrefix(q.Sort, "-")
	column, ok := map[string]string{"name": "f.name_folded", "size": "f.size", "mtime": "f.mtime_ns"}[key]
	if !ok {
		return res, bad("sort must be name, size or mtime, optionally prefixed with -")
	}
	w, textFiltered, err := e.filter(q, scope)
	if err != nil {
		return res, err
	}
	if q.Count {
		var n int64
		if err := e.db.QueryRowContext(ctx, e.rebind("SELECT COUNT(*) FROM files f WHERE "+strings.Join(w.conds, " AND ")), w.args...).Scan(&n); err != nil {
			return res, err
		}
		res.Total = &n
	}
	dir, cmp := "ASC", ">"
	if desc {
		dir, cmp = "DESC", "<"
	}
	if q.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		var c cursor
		if err != nil || json.Unmarshal(b, &c) != nil || c.Sort != q.Sort {
			return res, bad("invalid cursor")
		}
		var v any = c.Value
		if key != "name" {
			if v, err = strconv.ParseInt(c.Value, 10, 64); err != nil {
				return res, bad("invalid cursor")
			}
		}
		w.add("("+column+", f.id) "+cmp+" (?, ?)", v, c.ID)
	}
	order, orderID := column, "f.id"
	if textFiltered && e.d.SortAfterFilter {
		order, orderID = "+"+column, "+f.id"
	}
	rows, err := e.db.QueryContext(ctx, e.rebind(selectFile+" WHERE "+strings.Join(w.conds, " AND ")+
		" ORDER BY "+order+" "+dir+", "+orderID+" "+dir+" LIMIT ?"), append(w.args, q.Limit+1)...)
	if err != nil {
		return res, err
	}
	defer rows.Close()

	var last cursor
	more := false
	for rows.Next() {
		f, folded, err := scanFile(rows)
		if err != nil {
			return res, err
		}
		if len(res.Files) == q.Limit {
			more = true
			break
		}
		res.Files = append(res.Files, f)
		last = cursor{Sort: q.Sort, ID: f.ID}
		switch key {
		case "name":
			last.Value = folded
		case "size":
			last.Value = strconv.FormatInt(f.Size, 10)
		default:
			last.Value = strconv.FormatInt(f.Mtime.UnixNano(), 10)
		}
	}
	if err := rows.Err(); err != nil {
		return res, err
	}
	if more {
		b, _ := json.Marshal(last)
		res.Cursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return res, nil
}
