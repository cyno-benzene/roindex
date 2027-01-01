// Package scan diffs a root against the store, enforces deletion guards, and
// schedules periodic rescans independently for each root.
package scan

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"roindex/internal/config"
	"roindex/internal/mount"
	"roindex/internal/store"
	"roindex/internal/walker"
	"roindex/internal/walker/ftp"
)

// Options controls a one-shot scan.
type Options struct {
	DryRun        bool
	AcceptDeletes bool
	Progress      func(store.Counts)
}

// Scanner coordinates scans for one agent.
type Scanner struct {
	store *store.Store
	agent string
	cfg   config.Scan
	log   *slog.Logger
	limit chan struct{}

	mu     sync.Mutex
	active map[string]<-chan struct{} // root name -> walker Done channel
}

// New creates a Scanner.
func New(s *store.Store, agent string, cfg config.Scan, log *slog.Logger) *Scanner {
	if log == nil {
		log = slog.Default()
	}
	var lim chan struct{}
	if cfg.MaxConcurrency > 0 {
		lim = make(chan struct{}, cfg.MaxConcurrency)
	}
	return &Scanner{store: s, agent: agent, cfg: cfg, log: log, limit: lim, active: map[string]<-chan struct{}{}}
}

func (s *Scanner) claim(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if done, ok := s.active[name]; ok {
		select {
		case <-done:
			delete(s.active, name)
		default:
			return errors.New("previous scan of root " + name + " is still running or stuck on filesystem")
		}
	}
	ch := make(chan struct{})
	s.active[name] = ch
	return nil
}

func (s *Scanner) track(name string, done <-chan struct{}) {
	s.mu.Lock()
	s.active[name] = done
	s.mu.Unlock()
	go func() {
		<-done
		s.mu.Lock()
		if s.active[name] == done {
			delete(s.active, name)
		}
		s.mu.Unlock()
	}()
}

func (s *Scanner) release(name string) {
	s.mu.Lock()
	delete(s.active, name)
	s.mu.Unlock()
}

// Run scans one root.
func (s *Scanner) Run(ctx context.Context, r config.Root, opts Options) (store.Scan, error) {
	res := store.Scan{Root: r.Name, Agent: s.agent, Started: time.Now().Unix()}
	if err := s.claim(r.Name); err != nil {
		res.Status, res.Error = store.StatusFailed, err.Error()
		return res, err
	}
	tracked := false
	defer func() {
		if !tracked {
			s.release(r.Name)
		}
	}()

	matcher := walker.Matcher{Patterns: r.Exclude, MaxDepth: r.MaxDepth}
	if opts.DryRun {
		return s.dryRun(ctx, r, matcher, &tracked, opts.Progress)
	}

	root, err := s.store.EnsureRoot(ctx, s.agent, r.Name, r.Path)
	if err != nil {
		return res, err
	}
	res.RootID = root.ID

	stale := s.cfg.StallTimeout*2 + time.Minute
	scanID, err := s.store.StartScan(ctx, root.ID, stale)
	if err != nil {
		return res, err
	}
	res.ID = scanID

	finish := func(status, msg string) (store.Scan, error) {
		res.Status, res.Error, res.Finished = status, msg, time.Now().Unix()
		if opts.Progress != nil {
			opts.Progress(res.Counts)
		}
		if uerr := s.store.UpdateScan(context.Background(), scanID, status, res.Counts, msg, true); uerr != nil {
			s.log.Error("update scan failed", "root", r.Name, "err", uerr)
		}
		if status == store.StatusFailed || status == store.StatusStalled || status == store.StatusCancelled {
			return res, errors.New(msg)
		}
		return res, nil
	}

	source, err := mount.Verify(r)
	if err != nil {
		return finish(store.StatusFailed, err.Error())
	}
	dirs, err := s.store.LoadDirs(ctx, root.ID)
	if err != nil {
		return finish(store.StatusFailed, err.Error())
	}
	liveBefore, err := s.store.CountLive(ctx, root.ID)
	if err != nil {
		return finish(store.StatusFailed, err.Error())
	}

	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	walkCtx, walkCancel := context.WithCancel(ctx)
	defer walkCancel()

	var src walker.Source
	walkRoot := r.Path
	if config.IsRemotePath(r.Path) {
		fsrc, startPath, err := ftp.ParseURL(r.Path)
		if err != nil {
			return finish(store.StatusFailed, err.Error())
		}
		src = fsrc
		walkRoot = startPath
		defer src.Close()
	}

	w, err := walker.Start(walkCtx, walker.Options{
		Root:          walkRoot,
		Source:        src,
		Concurrency:   r.Concurrency,
		Matcher:       matcher,
		OneFileSystem: r.OneFileSystem == nil || *r.OneFileSystem,
		Limit:         s.limit,
		Progress:      func() { lastProgress.Store(time.Now().UnixNano()) },
	})
	if err != nil {
		return finish(store.StatusFailed, err.Error())
	}
	s.track(r.Name, w.Done)
	tracked = true

	var stalled atomic.Bool
	watchStop := make(chan struct{})
	go s.watch(watchStop, scanID, &res.Counts, &lastProgress, &stalled, walkCancel)
	defer close(watchStop)

	now := time.Now().Unix()
	var (
		batch        []store.Change
		batchEntries int
		stagedFiles  []store.Removal
		stagedDirs   []store.Removal
		stagedHashes []store.HashUpdate
		firstErr     string
		flushTick    = time.NewTicker(time.Second)
	)
	defer flushTick.Stop()

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		delta, err := s.store.Apply(ctx, root.ID, now, batch, dirs)
		if err != nil {
			return err
		}
		res.Added += delta.Added
		res.Updated += delta.Updated
		if opts.Progress != nil {
			opts.Progress(res.Counts)
		}
		stagedFiles = append(stagedFiles, delta.Files...)
		stagedDirs = append(stagedDirs, delta.Dirs...)
		stagedHashes = append(stagedHashes, delta.Hashes...)
		batch, batchEntries = batch[:0], 0
		return nil
	}

	for {
		select {
		case d, ok := <-w.Out:
			if !ok {
				goto walked
			}
			res.Dirs++
			for _, e := range d.Entries {
				if !e.IsDir {
					res.Files++
				}
			}
			if !d.Complete {
				res.Errors++
				if firstErr == "" && d.Err != nil {
					firstErr = d.Rel + ": " + d.Err.Error()
				}
				if d.Rel == "" && len(d.Entries) == 0 {
					walkCancel()
					return finish(store.StatusFailed, "root directory unreadable: "+firstErr)
				}
			}
			res.Skipped = w.Skipped.Load()
			if opts.Progress != nil {
				opts.Progress(res.Counts)
			}
			hash := listingHash(d.Entries)
			st := dirs[d.Rel]
			if d.Complete && st != nil && !st.Deleted && st.Hash == hash {
				continue // unchanged: zero writes
			}
			batch = append(batch, store.Change{Rel: d.Rel, Depth: d.Depth, Hash: hash, Complete: d.Complete, Entries: d.Entries})
			batchEntries += len(d.Entries)
			if len(batch) >= 500 || batchEntries >= 5000 {
				if err := flush(); err != nil {
					walkCancel()
					return finish(store.StatusFailed, err.Error())
				}
			}
		case <-flushTick.C:
			if err := flush(); err != nil {
				walkCancel()
				return finish(store.StatusFailed, err.Error())
			}
		case <-walkCtx.Done():
			res.Skipped = w.Skipped.Load()
			if stalled.Load() {
				return finish(store.StatusStalled, fmt.Sprintf("no filesystem progress for %s", s.cfg.StallTimeout))
			}
			return finish(store.StatusCancelled, "cancelled")
		}
	}

walked:
	res.Skipped = w.Skipped.Load()
	if err := flush(); err != nil {
		return finish(store.StatusFailed, err.Error())
	}
	if ctx.Err() != nil {
		return finish(store.StatusCancelled, "cancelled")
	}

	// Re-check mount before touching any removals.
	sourceAfter, err := mount.Verify(r)
	if err != nil {
		return finish(store.StatusFailed, "mount changed during scan: "+err.Error())
	}
	if source != "" && sourceAfter != "" && source != sourceAfter {
		return finish(store.StatusFailed, fmt.Sprintf("mount source changed during scan from %q to %q", source, sourceAfter))
	}

	var exFiles, delFiles, exDirs, delDirs []store.Removal
	for _, f := range stagedFiles {
		if matcher.Excluded(f.Rel, false) {
			exFiles = append(exFiles, f)
		} else {
			delFiles = append(delFiles, f)
		}
	}
	for _, d := range stagedDirs {
		if matcher.Excluded(d.Rel, true) {
			exDirs = append(exDirs, d)
		} else {
			delDirs = append(delDirs, d)
		}
	}
	exTotal := int64(len(exFiles))
	for _, d := range exDirs {
		n, err := s.store.CountSubtree(ctx, root.ID, d)
		if err != nil {
			return finish(store.StatusFailed, err.Error())
		}
		exTotal += n
	}
	delTotal := int64(len(delFiles))
	for _, d := range delDirs {
		n, err := s.store.CountSubtree(ctx, root.ID, d)
		if err != nil {
			return finish(store.StatusFailed, err.Error())
		}
		delTotal += n
	}

	holdReason := ""
	if !opts.AcceptDeletes && delTotal > 0 {
		switch {
		case root.SourceID != "" && sourceAfter != "" && root.SourceID != sourceAfter:
			holdReason = fmt.Sprintf("mount source changed from %q to %q", root.SourceID, sourceAfter)
		case res.Files == 0 && res.Dirs <= 1 && liveBefore > 0:
			holdReason = fmt.Sprintf("root listed empty (%d files were indexed)", liveBefore)
		case delTotal >= int64(s.cfg.MinDeleteRows) && liveBefore > 0 && float64(delTotal)/float64(liveBefore) > r.MaxDeleteRatio:
			holdReason = fmt.Sprintf("would remove %d of %d files (%.0f%% > %.0f%%); rerun with --accept-deletes",
				delTotal, liveBefore, 100*float64(delTotal)/float64(liveBefore), 100*r.MaxDeleteRatio)
		}
	}

	if len(exFiles) > 0 || len(exDirs) > 0 {
		// Newly excluded rows are applied even if real deletions are held.
		var h []store.HashUpdate
		if holdReason == "" && len(delFiles) == 0 && len(delDirs) == 0 {
			h = stagedHashes
		}
		if err := s.store.ApplyRemovals(ctx, root.ID, now, exFiles, exDirs, h); err != nil {
			return finish(store.StatusFailed, err.Error())
		}
		res.Excluded = exTotal
	}
	if holdReason != "" {
		res.Held = delTotal
		return finish(store.StatusHeld, holdReason)
	}
	if len(delFiles) > 0 || len(delDirs) > 0 {
		if err := s.store.ApplyRemovals(ctx, root.ID, now, delFiles, delDirs, stagedHashes); err != nil {
			return finish(store.StatusFailed, err.Error())
		}
		res.Removed = delTotal
	}

	if err := s.store.RootSucceeded(ctx, root.ID, sourceAfter, now); err != nil {
		return finish(store.StatusFailed, err.Error())
	}
	if s.cfg.Retention > 0 {
		if err := s.store.Purge(ctx, root.ID, now-int64(s.cfg.Retention.Seconds())); err != nil {
			s.log.Warn("purge failed", "root", r.Name, "err", err)
		}
	}
	status := store.StatusSuccess
	if res.Errors > 0 {
		status = store.StatusPartial
	}
	return finish(status, firstErr)
}

func (s *Scanner) dryRun(ctx context.Context, r config.Root, matcher walker.Matcher, tracked *bool, progress func(store.Counts)) (store.Scan, error) {
	res := store.Scan{Root: r.Name, Agent: s.agent, Started: time.Now().Unix()}
	if _, err := mount.Verify(r); err != nil {
		res.Status, res.Error = store.StatusFailed, err.Error()
		return res, err
	}
	var src walker.Source
	walkRoot := r.Path
	if config.IsRemotePath(r.Path) {
		fsrc, startPath, err := ftp.ParseURL(r.Path)
		if err != nil {
			res.Status, res.Error = store.StatusFailed, err.Error()
			return res, err
		}
		src = fsrc
		walkRoot = startPath
		defer src.Close()
	}
	w, err := walker.Start(ctx, walker.Options{
		Root:          walkRoot,
		Source:        src,
		Concurrency:   r.Concurrency,
		Matcher:       matcher,
		OneFileSystem: r.OneFileSystem == nil || *r.OneFileSystem,
		Limit:         s.limit,
	})
	if err != nil {
		res.Status, res.Error = store.StatusFailed, err.Error()
		return res, err
	}
	s.track(r.Name, w.Done)
	*tracked = true
	for d := range w.Out {
		res.Dirs++
		for _, e := range d.Entries {
			if !e.IsDir {
				res.Files++
			}
		}
		if !d.Complete {
			res.Errors++
			if res.Error == "" && d.Err != nil {
				res.Error = d.Rel + ": " + d.Err.Error()
			}
		}
		res.Skipped = w.Skipped.Load()
		if progress != nil {
			progress(res.Counts)
		}
	}
	res.Skipped = w.Skipped.Load()
	res.Finished = time.Now().Unix()
	res.Status = store.StatusSuccess
	if res.Errors > 0 {
		res.Status = store.StatusPartial
	}
	if progress != nil {
		progress(res.Counts)
	}
	return res, nil
}

func (s *Scanner) watch(stop <-chan struct{}, scanID int64, counts *store.Counts, last *atomic.Int64, stalled *atomic.Bool, cancel context.CancelFunc) {
	period := 15 * time.Second
	if s.cfg.StallTimeout > 0 && s.cfg.StallTimeout/4 < period {
		period = max(50*time.Millisecond, s.cfg.StallTimeout/4)
	}
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if s.cfg.StallTimeout > 0 && time.Since(time.Unix(0, last.Load())) > s.cfg.StallTimeout {
				stalled.Store(true)
				cancel()
				return
			}
			_ = s.store.UpdateScan(context.Background(), scanID, store.StatusRunning, *counts, "", false)
		}
	}
}

func listingHash(entries []walker.Entry) string {
	slices.SortFunc(entries, func(a, b walker.Entry) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if a.IsDir != b.IsDir {
			if a.IsDir {
				return -1
			}
			return 1
		}
		return 0
	})
	h := sha256.New()
	var buf [17]byte
	for _, e := range entries {
		h.Write([]byte(e.Name))
		if e.IsDir {
			buf[0] = 1
			h.Write(buf[:1])
		} else {
			buf[0] = 0
			binary.LittleEndian.PutUint64(buf[1:9], uint64(e.Size))
			binary.LittleEndian.PutUint64(buf[9:17], uint64(e.MtimeNS))
			h.Write(buf[:])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Schedule runs one independent loop per root so a slow or failing mount never
// delays or alters the others. It returns when ctx is cancelled.
func (s *Scanner) Schedule(ctx context.Context, roots []config.Root) {
	var wg sync.WaitGroup
	for _, r := range roots {
		wg.Add(1)
		go func(r config.Root) {
			defer wg.Done()
			s.loop(ctx, r)
		}(r)
	}
	wg.Wait()
}

func (s *Scanner) loop(ctx context.Context, r config.Root) {
	root, err := s.store.EnsureRoot(ctx, s.agent, r.Name, r.Path)
	if err != nil {
		s.log.Error("register root failed", "root", r.Name, "err", err)
		return
	}
	next := time.Now()
	if root.LastSuccess > 0 {
		due := time.Unix(root.LastSuccess, 0).Add(r.Interval)
		if due.After(next) {
			next = due
		}
	}
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	for {
		run := !time.Now().Before(next)
		if !run {
			if req, err := s.store.ClaimRequests(ctx, root.ID); err == nil && req {
				run = true
			}
		}
		if run {
			sc, err := s.Run(ctx, r, Options{})
			if err != nil {
				s.log.Error("scan failed", "root", r.Name, "status", sc.Status, "err", err)
			} else {
				s.log.Info("scan finished", "root", r.Name, "status", sc.Status,
					"dirs", sc.Dirs, "files", sc.Files, "added", sc.Added, "updated", sc.Updated, "removed", sc.Removed)
			}
			// Small jitter keeps roots from piling up on the same file server.
			jitter := time.Duration(rand.Int64N(max(1, int64(r.Interval)/10)))
			next = time.Now().Add(r.Interval + jitter)
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
	}
}
