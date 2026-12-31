// Package config loads settings. Precedence: flags, ROINDEX_* environment, YAML file, defaults.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"
)

// Config is the complete configuration.
type Config struct {
	Agent    string   `yaml:"agent"`
	Database Database `yaml:"database"`
	API      API      `yaml:"api"`
	Scan     Scan     `yaml:"scan"`
	Roots    []Root   `yaml:"roots"`
}

// Database selects the connector by DSN scheme.
type Database struct {
	DSN     string `yaml:"dsn"`
	DSNFile string `yaml:"dsn_file"`
	Schema  string `yaml:"schema"` // PostgreSQL only
}

// API configures the HTTP server.
type API struct {
	Listen  string `yaml:"listen"`
	TLSCert string `yaml:"tls_cert"`
	TLSKey  string `yaml:"tls_key"`
}

// Scan holds scan defaults; most can be overridden per root.
type Scan struct {
	Concurrency    int           `yaml:"concurrency"`
	MaxConcurrency int           `yaml:"max_concurrency"` // across all roots
	Interval       time.Duration `yaml:"interval"`
	MaxDeleteRatio float64       `yaml:"max_delete_ratio"`
	MinDeleteRows  int           `yaml:"min_delete_rows"`
	Retention      time.Duration `yaml:"retention"`
	StallTimeout   time.Duration `yaml:"stall_timeout"`
}

// Root is one mount or directory to index.
type Root struct {
	Name           string        `yaml:"name"`
	Path           string        `yaml:"path"`
	RequireFSType  []string      `yaml:"require_fstype"`
	RequireSource  string        `yaml:"require_source"`
	Sentinel       string        `yaml:"sentinel"`
	Exclude        []string      `yaml:"exclude"`
	Interval       time.Duration `yaml:"interval"`
	Concurrency    int           `yaml:"concurrency"`
	MaxDepth       int           `yaml:"max_depth"`
	OneFileSystem  *bool         `yaml:"one_file_system"`
	MaxDeleteRatio float64       `yaml:"max_delete_ratio"`
}

// Overrides are command line flags.
type Overrides struct {
	DSN      string
	Listen   string
	Interval time.Duration
}

// DefaultPath is used when neither --config nor ROINDEX_CONFIG is set.
func DefaultPath() string {
	if runtime.GOOS == "windows" {
		return "roindex.yaml"
	}
	return "/etc/roindex/config.yaml"
}

// Load reads, overrides, defaults and validates the configuration.
func Load(path string, o Overrides) (*Config, error) {
	explicit := path != ""
	if path == "" {
		path = os.Getenv("ROINDEX_CONFIG")
		explicit = path != ""
	}
	if path == "" {
		path = DefaultPath()
	}
	c := &Config{}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		dec := yaml.NewDecoder(bytes.NewReader(b))
		dec.KnownFields(true)
		if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	case explicit || !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if err := c.applyEnv(); err != nil {
		return nil, err
	}
	if o.DSN != "" {
		c.Database.DSN, c.Database.DSNFile = o.DSN, ""
	}
	if o.Listen != "" {
		c.API.Listen = o.Listen
	}
	if o.Interval != 0 {
		if o.Interval < 0 {
			return nil, fmt.Errorf("interval must be positive (got %s)", o.Interval)
		}
		c.Scan.Interval = o.Interval
		for i := range c.Roots {
			c.Roots[i].Interval = o.Interval
		}
	}
	if c.Database.DSNFile != "" {
		v, err := readSecret(c.Database.DSNFile)
		if err != nil {
			return nil, err
		}
		c.Database.DSN = v
	}
	c.applyDefaults()
	return c, c.Validate()
}

func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

func (c *Config) applyEnv() error {
	str := func(key string, dst *string) {
		if v := os.Getenv(key); v != "" {
			*dst = v
		}
	}
	str("ROINDEX_AGENT", &c.Agent)
	if v := os.Getenv("ROINDEX_DATABASE_DSN"); v != "" {
		c.Database.DSN, c.Database.DSNFile = v, ""
	}
	str("ROINDEX_DATABASE_DSN_FILE", &c.Database.DSNFile)
	str("ROINDEX_DATABASE_SCHEMA", &c.Database.Schema)
	str("ROINDEX_API_LISTEN", &c.API.Listen)
	str("ROINDEX_API_TLS_CERT", &c.API.TLSCert)
	str("ROINDEX_API_TLS_KEY", &c.API.TLSKey)
	if v := os.Getenv("ROINDEX_SCAN_CONCURRENCY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("ROINDEX_SCAN_CONCURRENCY: %w", err)
		}
		c.Scan.Concurrency = n
	}
	if v := os.Getenv("ROINDEX_SCAN_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("ROINDEX_SCAN_INTERVAL: %w", err)
		}
		c.Scan.Interval = d
	}
	return nil
}

func def[T comparable](v *T, d T) {
	var zero T
	if *v == zero {
		*v = d
	}
}

func (c *Config) applyDefaults() {
	if c.Agent == "" {
		c.Agent, _ = os.Hostname()
	}
	if c.Database.DSN == "" {
		p := "/var/lib/roindex/index.db"
		if runtime.GOOS == "windows" {
			p = filepath.ToSlash(filepath.Join(os.Getenv("LOCALAPPDATA"), "roindex", "index.db"))
		}
		c.Database.DSN = "sqlite://" + p
	}
	def(&c.API.Listen, "127.0.0.1:8080")
	def(&c.Scan.Concurrency, 8)
	def(&c.Scan.MaxConcurrency, 32)
	def(&c.Scan.Interval, 6*time.Hour)
	def(&c.Scan.MaxDeleteRatio, 0.30)
	def(&c.Scan.MinDeleteRows, 1000)
	def(&c.Scan.Retention, 720*time.Hour)
	def(&c.Scan.StallTimeout, 5*time.Minute)
	for i := range c.Roots {
		r := &c.Roots[i]
		def(&r.Interval, c.Scan.Interval)
		def(&r.Concurrency, c.Scan.Concurrency)
		def(&r.MaxDeleteRatio, c.Scan.MaxDeleteRatio)
		if r.OneFileSystem == nil {
			t := true
			r.OneFileSystem = &t
		}
		if r.Path != "" && !IsRemotePath(r.Path) {
			if abs, err := filepath.Abs(r.Path); err == nil {
				r.Path = abs
			}
		}
	}
}

// SQLitePath returns the database file of a sqlite DSN.
func SQLitePath(dsn string) (string, bool) {
	rest, ok := strings.CutPrefix(dsn, "sqlite://")
	if !ok {
		return "", false
	}
	if p, err := url.PathUnescape(rest); err == nil {
		rest = p
	}
	// sqlite:///C:/x -> C:/x
	if len(rest) > 2 && rest[0] == '/' && rest[2] == ':' {
		rest = rest[1:]
	}
	return rest, true
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// IsRemotePath reports whether a root path uses a remote protocol URI.
func IsRemotePath(p string) bool {
	return strings.HasPrefix(strings.ToLower(p), "ftp://")
}

// Validate rejects configurations that are ambiguous or unsafe.
func (c *Config) Validate() error {
	if c.Agent == "" || strings.Contains(c.Agent, "/") {
		return errors.New("agent must be set and must not contain '/'")
	}
	if c.Scan.MaxDeleteRatio < 0 || c.Scan.MaxDeleteRatio > 1 {
		return errors.New("scan.max_delete_ratio must be between 0 and 1")
	}
	if (c.API.TLSCert == "") != (c.API.TLSKey == "") {
		return errors.New("api.tls_cert and api.tls_key must be set together")
	}
	db, isSQLite := SQLitePath(c.Database.DSN)
	if !isSQLite && !strings.HasPrefix(c.Database.DSN, "postgres://") && !strings.HasPrefix(c.Database.DSN, "postgresql://") {
		return errors.New("database.dsn must start with sqlite://, postgres:// or postgresql://")
	}
	if isSQLite {
		if db == "" {
			return errors.New("database.dsn: empty SQLite path")
		}
		db, _ = filepath.Abs(db)
	}
	seen := map[string]bool{}
	for _, r := range c.Roots {
		if r.Name == "" || strings.ContainsAny(r.Name, "/,") {
			return fmt.Errorf("root name %q must be set and must not contain '/' or ','", r.Name)
		}
		if seen[r.Name] {
			return fmt.Errorf("duplicate root name %q", r.Name)
		}
		seen[r.Name] = true
		if r.Path == "" {
			return fmt.Errorf("root %q: path is required", r.Name)
		}
		if IsRemotePath(r.Path) {
			u, err := url.Parse(r.Path)
			if err != nil || u.Hostname() == "" {
				return fmt.Errorf("root %q: invalid remote URI %q", r.Name, r.Path)
			}
		} else if isSQLite && within(db, r.Path) {
			return fmt.Errorf("root %q: the database (%s) must not be inside a scanned root", r.Name, db)
		}
		if r.Sentinel != "" && !filepath.IsLocal(r.Sentinel) {
			return fmt.Errorf("root %q: sentinel must be a path inside the root", r.Name)
		}
		for _, p := range r.Exclude {
			if !doublestar.ValidatePattern(p) {
				return fmt.Errorf("root %q: invalid exclude pattern %q", r.Name, p)
			}
		}
	}
	return nil
}
