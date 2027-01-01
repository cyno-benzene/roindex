package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"roindex/internal/config"
	"roindex/internal/store"
	"roindex/internal/store/open"
)

func TestRunReportsProgress(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "root")
	if err := os.Mkdir(rootPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootPath, "file.txt"), []byte("contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := open.Open(ctx, config.Database{DSN: "sqlite://" + filepath.ToSlash(filepath.Join(dir, "index.db"))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	scanner := New(s, "test-agent", config.Scan{MinDeleteRows: 1000}, nil)
	root := config.Root{Name: "test-root", Path: rootPath, Concurrency: 1, MaxDeleteRatio: 0.3}
	var updates []store.Counts
	res, err := scanner.Run(ctx, root, Options{Progress: func(counts store.Counts) {
		updates = append(updates, counts)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != store.StatusSuccess || res.Dirs != 1 || res.Files != 1 {
		t.Fatalf("unexpected scan result: %+v", res)
	}
	if len(updates) < 2 {
		t.Fatalf("expected live and final progress updates, got %d", len(updates))
	}
	if got := updates[len(updates)-1]; got != res.Counts {
		t.Fatalf("final progress counts = %+v, scan result counts = %+v", got, res.Counts)
	}
}
