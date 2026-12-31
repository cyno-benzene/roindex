// Package walker lists directory trees in parallel. It is strictly read-only: it
// only lists directories and reads attributes, and never opens a file.
package walker

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bmatcuk/doublestar/v4"

	"roindex/internal/textutil"
)

const chunk = 1024

// Entry is one file or subdirectory. Size and MtimeNS are zero for directories.
type Entry struct {
	Name    string
	IsDir   bool
	Size    int64
	MtimeNS int64
}

// Dir is the listing of one directory.
type Dir struct {
	Rel      string // slash separated, "" for the root
	Depth    int
	Entries  []Entry
	Complete bool  // false if anything could not be listed
	Err      error // the first problem, if any
}

// Matcher decides what is excluded.
type Matcher struct {
	Patterns []string
	MaxDepth int // 0 = unlimited
}

func (m Matcher) match(rel string) bool {
	for _, p := range m.Patterns {
		if ok, _ := doublestar.Match(p, rel); ok {
			return true
		}
	}
	return false
}

// Excluded reports whether rel, or any directory above it, is excluded by the rules.
func (m Matcher) Excluded(rel string, isDir bool) bool {
	parts := strings.Split(rel, "/")
	dirs := len(parts)
	if !isDir {
		dirs--
	}
	if m.MaxDepth > 0 && dirs > m.MaxDepth {
		return true
	}
	for i := range parts {
		if m.match(strings.Join(parts[:i+1], "/")) {
			return true
		}
	}
	return false
}

// RawEntry is one directory entry returned by a protocol Source before
// exclusion filtering.
type RawEntry struct {
	Name    string
	IsDir   bool
	Regular bool // false for symlinks, junctions, and special files
	Size    int64
	MtimeNS int64
}

// Source lists directories for a remote or custom protocol (e.g. FTP).
// Implementations must be strictly read-only and safe for concurrent calls.
type Source interface {
	ListDir(ctx context.Context, path string, progress func()) ([]RawEntry, error)
	Close() error
}

// Options configures a walk.
type Options struct {
	Root          string
	Source        Source // optional; nil uses the local filesystem
	Concurrency   int
	Matcher       Matcher
	OneFileSystem bool
	Limit         chan struct{} // optional cap shared by all walks
	Progress      func()        // called whenever the filesystem answers
}

type job struct {
	path  string // real path, used for listing
	rel   string // stored path
	depth int
}

// Walk is a running traversal.
type Walk struct {
	Out     <-chan Dir
	Done    <-chan struct{} // closed when every worker has returned
	Skipped atomic.Int64    // symlinks, junctions and special files

	o   Options
	out chan Dir
	dev uint64

	mu      sync.Mutex
	cond    *sync.Cond
	stack   []job
	pending int
	stop    bool
}

// Start begins walking. The caller must drain Out or cancel ctx.
func Start(ctx context.Context, o Options) (*Walk, error) {
	var dev uint64
	if o.Source == nil {
		info, err := os.Stat(o.Root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New(o.Root + " is not a directory")
		}
		dev = device(info)
	}
	if o.Concurrency < 1 {
		o.Concurrency = 1
	}
	if o.Progress == nil {
		o.Progress = func() {}
	}
	out := make(chan Dir, o.Concurrency*2)
	done := make(chan struct{})
	w := &Walk{Out: out, Done: done, o: o, out: out, dev: dev}
	w.cond = sync.NewCond(&w.mu)
	w.stack = []job{{path: o.Root}}
	w.pending = 1

	var wg sync.WaitGroup
	for range o.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.work(ctx)
		}()
	}
	release := context.AfterFunc(ctx, func() {
		w.mu.Lock()
		w.stop = true
		w.mu.Unlock()
		w.cond.Broadcast()
	})
	go func() {
		wg.Wait()
		release()
		close(out)
		close(done)
	}()
	return w, nil
}

func (w *Walk) next() (job, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.stack) == 0 && w.pending > 0 && !w.stop {
		w.cond.Wait()
	}
	if w.stop || len(w.stack) == 0 {
		return job{}, false
	}
	j := w.stack[len(w.stack)-1]
	w.stack = w.stack[:len(w.stack)-1]
	return j, true
}

func (w *Walk) work(ctx context.Context) {
	for {
		j, ok := w.next()
		if !ok {
			return
		}
		if w.o.Limit != nil {
			select {
			case w.o.Limit <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
		d, children := w.list(ctx, j)
		if w.o.Limit != nil {
			<-w.o.Limit
		}
		// Send before queueing children so a parent always arrives first.
		select {
		case w.out <- d:
		case <-ctx.Done():
			return
		}
		w.mu.Lock()
		w.stack = append(w.stack, children...)
		w.pending += len(children) - 1
		w.mu.Unlock()
		w.cond.Broadcast()
	}
}

func (w *Walk) list(ctx context.Context, j job) (Dir, []job) {
	if w.o.Source != nil {
		return w.listRemote(ctx, j)
	}
	d := Dir{Rel: j.rel, Depth: j.depth, Complete: true}
	fail := func(err error) {
		d.Complete = false
		if d.Err == nil {
			d.Err = err
		}
	}
	f, err := os.Open(j.path) // a directory handle, needed for listing
	if err != nil {
		fail(err)
		return d, nil
	}
	defer f.Close()

	var children []job
	for ctx.Err() == nil {
		ents, err := f.ReadDir(chunk)
		w.o.Progress()
		for _, e := range ents {
			typ := e.Type()
			isDir := typ == fs.ModeDir
			if !isDir && !typ.IsRegular() {
				w.Skipped.Add(1)
				continue
			}
			name := textutil.Clean(e.Name())
			rel := name
			if j.rel != "" {
				rel = j.rel + "/" + name
			}
			// Excludes use only name and type, so excluded entries are never stat'ed.
			if w.o.Matcher.match(rel) {
				continue
			}
			if isDir {
				if w.o.Matcher.MaxDepth > 0 && j.depth+1 > w.o.Matcher.MaxDepth {
					continue
				}
				if w.o.OneFileSystem && crossesDevice(e, w.dev) {
					w.Skipped.Add(1)
					continue
				}
				d.Entries = append(d.Entries, Entry{Name: name, IsDir: true})
				children = append(children, job{path: filepath.Join(j.path, e.Name()), rel: rel, depth: j.depth + 1})
				continue
			}
			info, err := e.Info()
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					fail(err)
				}
				continue
			}
			d.Entries = append(d.Entries, Entry{Name: name, Size: info.Size(), MtimeNS: info.ModTime().UnixNano()})
		}
		if errors.Is(err, io.EOF) {
			return d, children
		}
		if err != nil {
			fail(err)
			return d, children
		}
	}
	fail(ctx.Err())
	return d, children
}

func (w *Walk) listRemote(ctx context.Context, j job) (Dir, []job) {
	d := Dir{Rel: j.rel, Depth: j.depth, Complete: true}
	ents, err := w.o.Source.ListDir(ctx, j.path, w.o.Progress)
	if err != nil {
		d.Complete = false
		d.Err = err
		return d, nil
	}
	var children []job
	for _, e := range ents {
		if !e.IsDir && !e.Regular {
			w.Skipped.Add(1)
			continue
		}
		if e.Name == "" || e.Name == "." || e.Name == ".." {
			continue
		}
		name := textutil.Clean(e.Name)
		rel := name
		if j.rel != "" {
			rel = j.rel + "/" + name
		}
		if w.o.Matcher.match(rel) {
			continue
		}
		if e.IsDir {
			if w.o.Matcher.MaxDepth > 0 && j.depth+1 > w.o.Matcher.MaxDepth {
				continue
			}
			d.Entries = append(d.Entries, Entry{Name: name, IsDir: true})
			childPath := strings.TrimRight(j.path, "/") + "/" + e.Name
			children = append(children, job{path: childPath, rel: rel, depth: j.depth + 1})
			continue
		}
		d.Entries = append(d.Entries, Entry{Name: name, Size: e.Size, MtimeNS: e.MtimeNS})
	}
	if ctx.Err() != nil {
		d.Complete = false
		d.Err = ctx.Err()
	}
	return d, children
}
