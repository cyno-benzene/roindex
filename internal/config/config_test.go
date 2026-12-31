package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadValidationAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	rootDir := filepath.Join(dir, "share")
	os.MkdirAll(rootDir, 0o755)
	dbPath := filepath.Join(dir, "data", "index.db")
	secretFile := filepath.Join(dir, "dsn.secret")
	os.WriteFile(secretFile, []byte("sqlite://"+filepath.ToSlash(dbPath)+"\n"), 0o600)

	cfgFile := filepath.Join(dir, "config.yaml")
	yaml := "agent: vm-01\n" +
		"database:\n  dsn_file: " + filepath.ToSlash(secretFile) + "\n" +
		"roots:\n  - name: finance\n    path: " + filepath.ToSlash(rootDir) + "\n    exclude: ['**/~$*']\n"
	os.WriteFile(cfgFile, []byte(yaml), 0o600)

	t.Setenv("ROINDEX_API_LISTEN", "0.0.0.0:9090")
	c, err := Load(cfgFile, Overrides{Listen: "127.0.0.1:9999", Interval: 15 * 60 * 1e9})
	if err != nil {
		t.Fatal(err)
	}
	if c.Agent != "vm-01" || c.API.Listen != "127.0.0.1:9999" {
		t.Fatalf("unexpected precedence: %+v", c)
	}
	if c.Scan.Interval != 15*60*1e9 || c.Roots[0].Interval != 15*60*1e9 {
		t.Fatalf("interval override did not apply: scan=%s root=%s", c.Scan.Interval, c.Roots[0].Interval)
	}
	if _, err := Load(cfgFile, Overrides{Interval: -1}); err == nil {
		t.Fatal("expected error for negative interval override")
	}
	if !strings.HasPrefix(c.Database.DSN, "sqlite://") {
		t.Fatalf("dsn_file not loaded: %q", c.Database.DSN)
	}

	// Unknown field is rejected.
	bad := filepath.Join(dir, "bad.yaml")
	os.WriteFile(bad, []byte("unknown_key: 1\n"), 0o600)
	if _, err := Load(bad, Overrides{}); err == nil {
		t.Fatal("expected error for unknown YAML key")
	}

	// SQLite database inside scanned root is rejected.
	inside := filepath.Join(dir, "inside.yaml")
	os.WriteFile(inside, []byte("database:\n  dsn: sqlite://"+filepath.ToSlash(filepath.Join(rootDir, "index.db"))+
		"\nroots:\n  - name: r\n    path: "+filepath.ToSlash(rootDir)+"\n"), 0o600)
	if _, err := Load(inside, Overrides{}); err == nil {
		t.Fatal("expected error when database sits inside a scanned root")
	}

	// Sentinel path traversal is rejected.
	trav := filepath.Join(dir, "trav.yaml")
	os.WriteFile(trav, []byte("database:\n  dsn: sqlite://"+filepath.ToSlash(dbPath)+
		"\nroots:\n  - name: r\n    path: "+filepath.ToSlash(rootDir)+"\n    sentinel: ../outside\n"), 0o600)
	if _, err := Load(trav, Overrides{}); err == nil {
		t.Fatal("expected error for non-local sentinel")
	}
}
