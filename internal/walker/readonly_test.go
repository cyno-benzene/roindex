package walker

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadOnlySource verifies that internal/walker never references any
// filesystem-mutating API in the standard library.
func TestReadOnlySource(t *testing.T) {
	forbidden := map[string]bool{
		"Create": true, "CreateTemp": true, "OpenFile": true, "WriteFile": true,
		"Mkdir": true, "MkdirAll": true, "MkdirTemp": true,
		"Remove": true, "RemoveAll": true, "Rename": true,
		"Chmod": true, "Chown": true, "Lchown": true, "Chtimes": true,
		"Link": true, "Symlink": true, "Truncate": true,
	}
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "os" && forbidden[sel.Sel.Name] {
				t.Errorf("%s uses mutating os.%s", e.Name(), sel.Sel.Name)
			}
			return true
		})
	}
}

func snapshot(t *testing.T, root string) map[string][2]int64 {
	t.Helper()
	m := map[string][2]int64{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		m[rel] = [2]int64{info.Size(), info.ModTime().UnixNano()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestWalkReadOnlyAndExcludes(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, ".snapshot", "old"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "a", "keep.txt"), []byte("hello"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "a", "~$temp.docx"), []byte("tmp"), 0o644))
	must(os.WriteFile(filepath.Join(dir, ".snapshot", "old", "snap.txt"), []byte("s"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "a", "b", "deep.txt"), []byte("d"), 0o644))

	before := snapshot(t, dir)
	w, err := Start(context.Background(), Options{
		Root:        dir,
		Concurrency: 4,
		Matcher:     Matcher{Patterns: []string{"**/~$*", "**/.snapshot/**"}, MaxDepth: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for d := range w.Out {
		for _, e := range d.Entries {
			if !e.IsDir {
				seen = append(seen, d.Rel+"/"+e.Name)
			}
		}
	}
	if len(seen) != 1 || seen[0] != "a/keep.txt" {
		t.Fatalf("expected only a/keep.txt, got %v", seen)
	}
	after := snapshot(t, dir)
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("file %s changed during read-only walk: %v -> %v", k, v, after[k])
		}
	}
}
