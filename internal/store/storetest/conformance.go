// Package storetest runs the shared conformance suite against any database connector.
package storetest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"roindex/internal/config"
	"roindex/internal/scan"
	"roindex/internal/search"
	"roindex/internal/search/sqlsearch"
	"roindex/internal/store"
)

func writeFile(t *testing.T, p, body string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func scanCfg() config.Scan {
	return config.Scan{
		Concurrency:    4,
		MaxConcurrency: 8,
		Interval:       time.Hour,
		MaxDeleteRatio: 0.30,
		MinDeleteRows:  3, // low threshold so tests stay fast
		Retention:      time.Hour,
		StallTimeout:   time.Minute,
	}
}

// Run executes the full conformance suite against a fresh Store.
func Run(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Run("LifecycleAndSearch", func(t *testing.T) { testLifecycleAndSearch(t, newStore(t)) })
	t.Run("Guards", func(t *testing.T) { testGuards(t, newStore(t)) })
	t.Run("MultiMountMultiAgent", func(t *testing.T) { testMultiMount(t, newStore(t)) })
}

func testLifecycleAndSearch(t *testing.T, s *store.Store) {
	ctx := context.Background()
	dir := t.TempDir()
	t1 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	writeFile(t, filepath.Join(dir, "reports", "quarterly_2026.pdf"), "1234567890", t2)
	writeFile(t, filepath.Join(dir, "reports", "Cafe\u0301_notes.txt"), "hi", t1) // NFD e+acute
	writeFile(t, filepath.Join(dir, "logs", "ab.log"), "tiny", t1)
	writeFile(t, filepath.Join(dir, "old", "drop.csv"), "a,b", t1)

	sc := scan.New(s, "vm-1", scanCfg(), nil)
	r := config.Root{Name: "share", Path: dir, Concurrency: 4, MaxDeleteRatio: 0.30}

	res, err := sc.Run(ctx, r, scan.Options{})
	if err != nil || res.Status != store.StatusSuccess || res.Added != 4 {
		t.Fatalf("first scan: %+v err=%v", res, err)
	}

	// Unchanged rescan must do zero file writes.
	res, err = sc.Run(ctx, r, scan.Options{})
	if err != nil || res.Added != 0 || res.Updated != 0 || res.Removed != 0 {
		t.Fatalf("unchanged rescan wrote rows: %+v err=%v", res, err)
	}

	// Edit one file, add one, rename one, remove a directory.
	writeFile(t, filepath.Join(dir, "reports", "quarterly_2026.pdf"), "1234567890-updated", t2.Add(time.Hour))
	writeFile(t, filepath.Join(dir, "reports", "budget.xlsx"), "sheet", t2)
	os.Rename(filepath.Join(dir, "logs", "ab.log"), filepath.Join(dir, "logs", "xy.log"))
	os.RemoveAll(filepath.Join(dir, "old"))

	res, err = sc.Run(ctx, r, scan.Options{})
	if err != nil || res.Status != store.StatusSuccess || res.Added != 2 || res.Updated != 1 || res.Removed != 2 {
		t.Fatalf("diff scan: %+v err=%v", res, err)
	}

	eng := sqlsearch.New(s)

	// Substring search across both file name and directory path.
	got, err := eng.Search(ctx, search.Query{Text: "reports 2026", Scope: search.ScopeBoth, Count: true})
	if err != nil || len(got.Files) != 1 || got.Files[0].Name != "quarterly_2026.pdf" || *got.Total != 1 {
		t.Fatalf("multi-term search: %+v err=%v", got, err)
	}

	// Explicit filename-only scope must NOT match parent directory names.
	got, err = eng.Search(ctx, search.Query{Text: "reports", Scope: search.ScopeName})
	if err != nil || len(got.Files) != 0 {
		t.Fatalf("scope=name matched directory path: %+v err=%v", got, err)
	}
	// Explicit path-only scope matches parent directory names but not filename-only terms.
	got, err = eng.Search(ctx, search.Query{Text: "reports", Scope: search.ScopePath})
	if err != nil || len(got.Files) != 3 {
		t.Fatalf("scope=path expected 3 files under reports/, got %+v err=%v", got, err)
	}
	got, err = eng.Search(ctx, search.Query{Text: "quarterly", Scope: search.ScopePath})
	if err != nil || len(got.Files) != 0 {
		t.Fatalf("scope=path matched filename: %+v err=%v", got, err)
	}

	// Pluggable ranker hook reorders results cleanly.
	rev := search.WithRanker(eng, search.RankerFunc(func(_ search.Query, files []search.File) []search.File {
		slices.Reverse(files)
		return files
	}))
	normal, err := eng.Search(ctx, search.Query{Text: "reports", Scope: search.ScopePath, Sort: "name"})
	if err != nil {
		t.Fatal(err)
	}
	ranked, err := rev.Search(ctx, search.Query{Text: "reports", Scope: search.ScopePath, Sort: "name"})
	if err != nil || len(ranked.Files) != len(normal.Files) || ranked.Files[0].ID != normal.Files[len(normal.Files)-1].ID {
		t.Fatalf("custom ranker did not reorder results")
	}

	// Unicode NFC/NFD + case folding.
	got, err = eng.Search(ctx, search.Query{Text: "CAFÉ"})
	if err != nil || len(got.Files) != 1 {
		t.Fatalf("unicode search: %+v err=%v", got, err)
	}

	// Short (<3 char) term with a narrowing filter and without.
	got, err = eng.Search(ctx, search.Query{Text: "xy", Type: "log"})
	if err != nil || len(got.Files) != 1 || got.Files[0].Name != "xy.log" {
		t.Fatalf("short narrowed search: %+v err=%v", got, err)
	}
	got, err = eng.Search(ctx, search.Query{Text: "xy"})
	if err != nil || len(got.Files) != 1 {
		t.Fatalf("short prefix search: %+v err=%v", got, err)
	}

	// Glob, path_prefix, size and modified filters.
	minSz := int64(10)
	got, err = eng.Search(ctx, search.Query{Name: "*2026.pdf", PathPrefix: "reports", MinSize: &minSz, ModifiedAfter: t2})
	if err != nil || len(got.Files) != 1 {
		t.Fatalf("metadata filter: %+v err=%v", got, err)
	}

	// Soft-deleted file is hidden unless requested.
	got, err = eng.Search(ctx, search.Query{Text: "drop"})
	if err != nil || len(got.Files) != 0 {
		t.Fatalf("deleted file leaked: %+v", got)
	}
	got, err = eng.Search(ctx, search.Query{Text: "drop", IncludeDeleted: true})
	if err != nil || len(got.Files) != 1 || !got.Files[0].Deleted {
		t.Fatalf("include_deleted failed: %+v err=%v", got, err)
	}

	// Keyset pagination across every sort order returns all 4 live files without duplicates.
	for _, sort := range []string{"name", "-name", "size", "-size", "mtime", "-mtime"} {
		var seen []int64
		cur := ""
		for {
			page, err := eng.Search(ctx, search.Query{Sort: sort, Limit: 2, Cursor: cur})
			if err != nil {
				t.Fatalf("sort %s: %v", sort, err)
			}
			for _, f := range page.Files {
				if slices.Contains(seen, f.ID) {
					t.Fatalf("sort %s duplicate id %d", sort, f.ID)
				}
				seen = append(seen, f.ID)
			}
			if page.Cursor == "" {
				break
			}
			cur = page.Cursor
		}
		if len(seen) != 4 {
			t.Fatalf("sort %s saw %d files, want 4", sort, len(seen))
		}
	}

	// Purge removes soft-deleted rows past retention.
	if err := s.Purge(ctx, res.RootID, time.Now().Unix()+10); err != nil {
		t.Fatal(err)
	}
	got, err = eng.Search(ctx, search.Query{Text: "drop", IncludeDeleted: true})
	if err != nil || len(got.Files) != 0 {
		t.Fatalf("purge did not remove deleted row: %+v", got)
	}
}

func testGuards(t *testing.T, s *store.Store) {
	ctx := context.Background()
	dir := t.TempDir()
	for i := range 5 {
		writeFile(t, filepath.Join(dir, "f"+string(rune('0'+i))+".txt"), "x", time.Now())
	}
	writeFile(t, filepath.Join(dir, ".sentinel"), "", time.Now())

	sc := scan.New(s, "vm-1", scanCfg(), nil)
	r := config.Root{Name: "guarded", Path: dir, Sentinel: ".sentinel", Concurrency: 2, MaxDeleteRatio: 0.30}
	if _, err := sc.Run(ctx, r, scan.Options{}); err != nil {
		t.Fatal(err)
	}

	// Mass delete (>30%, >=3 rows) is held.
	for i := range 3 {
		os.Remove(filepath.Join(dir, "f"+string(rune('0'+i))+".txt"))
	}
	res, err := sc.Run(ctx, r, scan.Options{})
	if err != nil || res.Status != store.StatusHeld || res.Held != 3 {
		t.Fatalf("expected held scan, got %+v err=%v", res, err)
	}
	if n, _ := s.CountLive(ctx, res.RootID); n != 6 { // 5 files + .sentinel
		t.Fatalf("held deletions were applied! live=%d", n)
	}

	// --accept-deletes applies them.
	res, err = sc.Run(ctx, r, scan.Options{AcceptDeletes: true})
	if err != nil || res.Status != store.StatusSuccess || res.Removed != 3 {
		t.Fatalf("accept-deletes failed: %+v err=%v", res, err)
	}

	// Exclude change removes matching rows as Excluded rather than tripping delete guard.
	r.Exclude = []string{"*.txt"}
	res, err = sc.Run(ctx, r, scan.Options{})
	if err != nil || res.Status != store.StatusSuccess || res.Excluded != 2 || res.Removed != 0 {
		t.Fatalf("exclude change: %+v err=%v", res, err)
	}

	// Missing sentinel fails scan without wiping the remaining indexed file.
	os.Remove(filepath.Join(dir, ".sentinel"))
	if res, err = sc.Run(ctx, r, scan.Options{}); err == nil || res.Status != store.StatusFailed {
		t.Fatalf("expected failed scan when sentinel missing, got %+v", res)
	}
	if n, _ := s.CountLive(ctx, res.RootID); n != 1 {
		t.Fatalf("missing sentinel wiped index: live=%d", n)
	}
}

func testMultiMount(t *testing.T, s *store.Store) {
	ctx := context.Background()
	d1, d2, d3 := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(d1, "invoice_march.pdf"), "1", time.Now())
	writeFile(t, filepath.Join(d2, "invoice_april.pdf"), "2", time.Now())
	writeFile(t, filepath.Join(d3, "invoice_may.pdf"), "3", time.Now())

	agentA := scan.New(s, "vm-a", scanCfg(), nil)
	agentB := scan.New(s, "vm-b", scanCfg(), nil)
	r1 := config.Root{Name: "finance", Path: d1, Concurrency: 2, MaxDeleteRatio: 0.30}
	r2 := config.Root{Name: "media", Path: d2, Concurrency: 2, MaxDeleteRatio: 0.30}
	r3 := config.Root{Name: "archive", Path: d3, Concurrency: 2, MaxDeleteRatio: 0.30}

	for _, pair := range []struct {
		sc *scan.Scanner
		r  config.Root
	}{{agentA, r1}, {agentA, r2}, {agentB, r3}} {
		if _, err := pair.sc.Run(ctx, pair.r, scan.Options{}); err != nil {
			t.Fatal(err)
		}
	}

	eng := sqlsearch.New(s)

	// One lookup finds files across all three mounts and both agents.
	got, err := eng.Search(ctx, search.Query{Text: "invoice"})
	if err != nil || len(got.Files) != 3 {
		t.Fatalf("multi-mount search returned %d files (want 3): %v", len(got.Files), err)
	}
	// Narrowing by agent or root works.
	got, err = eng.Search(ctx, search.Query{Text: "invoice", Agent: []string{"vm-b"}})
	if err != nil || len(got.Files) != 1 || got.Files[0].Root != "archive" {
		t.Fatalf("agent filter: %+v err=%v", got, err)
	}
	got, err = eng.Search(ctx, search.Query{Text: "invoice", Root: []string{"finance"}})
	if err != nil || len(got.Files) != 1 || got.Files[0].Agent != "vm-a" {
		t.Fatalf("root filter: %+v err=%v", got, err)
	}

	// Failing one mount leaves all other mounts intact and searchable.
	r1.Sentinel = ".must-exist"
	if _, err := agentA.Run(ctx, r1, scan.Options{}); err == nil {
		t.Fatal("expected finance root to fail")
	}
	got, err = eng.Search(ctx, search.Query{Text: "invoice"})
	if err != nil || len(got.Files) != 3 {
		t.Fatalf("failed root affected other roots: %d files", len(got.Files))
	}
}
