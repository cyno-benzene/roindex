package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"roindex/internal/store"
)

func TestSplitGlobalFlags(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantGlobal []string
		wantRest   []string
	}{
		{
			name:       "before subcommand",
			args:       []string{"--config", "/tmp/a.yaml", "serve"},
			wantGlobal: []string{"--config", "/tmp/a.yaml"},
			wantRest:   []string{"serve"},
		},
		{
			name:       "after subcommand",
			args:       []string{"serve", "--config", "/tmp/a.yaml"},
			wantGlobal: []string{"--config", "/tmp/a.yaml"},
			wantRest:   []string{"serve"},
		},
		{
			name:       "mixed with subcommand flags",
			args:       []string{"scan", "--dry-run", "--config=/tmp/a.yaml", "-listen", "0.0.0.0:9000", "finance"},
			wantGlobal: []string{"--config=/tmp/a.yaml", "-listen", "0.0.0.0:9000"},
			wantRest:   []string{"scan", "--dry-run", "finance"},
		},
		{
			name:       "web-host and port after subcommand",
			args:       []string{"serve", "--web-host", "localhost", "--port", "9090", "--interval", "30m"},
			wantGlobal: []string{"--web-host", "localhost", "--port", "9090", "--interval", "30m"},
			wantRest:   []string{"serve"},
		},
		{
			name:       "stops at double dash",
			args:       []string{"search", "--", "--config", "literal"},
			wantGlobal: nil,
			wantRest:   []string{"search", "--", "--config", "literal"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, r := splitGlobalFlags(tc.args)
			if !slices.Equal(g, tc.wantGlobal) || !slices.Equal(r, tc.wantRest) {
				t.Fatalf("got global=%v rest=%v, want global=%v rest=%v", g, r, tc.wantGlobal, tc.wantRest)
			}
		})
	}
}

func TestResolveWebAddr(t *testing.T) {
	if addr, err := resolveWebAddr("false", 8081, "127.0.0.1:8080"); err != nil || addr != "" {
		t.Fatalf("false should disable web UI, got addr=%q err=%v", addr, err)
	}
	if addr, err := resolveWebAddr("localhost", 8081, "127.0.0.1:8080"); err != nil || addr != "localhost:8081" {
		t.Fatalf("expected localhost:8081, got %q err=%v", addr, err)
	}
	if addr, err := resolveWebAddr("0.0.0.0", 9091, "127.0.0.1:8080"); err != nil || addr != "0.0.0.0:9091" {
		t.Fatalf("expected 0.0.0.0:9091, got %q err=%v", addr, err)
	}
	if _, err := resolveWebAddr("localhost", 0, "127.0.0.1:8080"); err == nil {
		t.Fatal("expected error for invalid port 0")
	}
	if _, err := resolveWebAddr("127.0.0.1", 8080, "127.0.0.1:8080"); err == nil {
		t.Fatal("expected error for API/web address collision")
	}
}

func TestFormatScanProgress(t *testing.T) {
	counts := store.Counts{Dirs: 50, Files: 100, Errors: 2, Skipped: 3}
	line := formatScanProgress("media", counts, 10*time.Second, 100)
	for _, want := range []string{`root="media"`, "dirs=50", "files=100", "errors=2", "skipped=3", "ETA=~10s"} {
		if !strings.Contains(line, want) {
			t.Errorf("progress line %q does not contain %q", line, want)
		}
	}

	line = formatScanProgress("media", counts, 10*time.Second, 0)
	if !strings.Contains(line, "ETA=unknown (no previous scan estimate)") {
		t.Fatalf("first-scan ETA should be unknown, got %q", line)
	}

	line = formatScanProgress("media", store.Counts{}, 0, 100)
	if !strings.Contains(line, "ETA=calculating (previous scan: 100 dirs)") {
		t.Fatalf("ETA should wait for throughput data, got %q", line)
	}
}

func TestSafeTargetPathRedactsFTPCredentials(t *testing.T) {
	got := safeTargetPath("ftp://user:secret@example.test/share?token=private#fragment")
	if strings.Contains(got, "secret") || strings.Contains(got, "private") || strings.Contains(got, "user") {
		t.Fatalf("target leaked URL credentials: %q", got)
	}
	if got != "ftp://redacted@example.test/share" {
		t.Fatalf("unexpected sanitized target %q", got)
	}
	if got := safeTargetPath("/mnt/media"); got != "/mnt/media" {
		t.Fatalf("local path changed: %q", got)
	}
}

func TestRunRejectsExtraArgsAndReadsConfigAfterSubcommand(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	cfgPath := filepath.Join(dir, "custom.yaml")
	cfg := "agent: test-agent\ndatabase:\n  dsn: sqlite://" + filepath.ToSlash(dbPath) + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// --config after subcommand must actually load custom.yaml (not default path).
	if err := run([]string{"config", "check", "--config", cfgPath}); err != nil {
		t.Fatalf("config check with trailing --config failed: %v", err)
	}

	// Extra/unknown args on serve/agent/api must fail instead of being silently ignored.
	for _, cmd := range []string{"serve", "agent", "api"} {
		if err := run([]string{"--config", cfgPath, cmd, "--bogus"}); err == nil {
			t.Fatalf("expected error for extra arg on %s", cmd)
		}
	}
}
