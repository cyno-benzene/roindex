// Command roindex indexes file metadata from read-only mounts and serves an
// authenticated lookup API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"roindex/internal/api"
	"roindex/internal/config"
	"roindex/internal/mount"
	"roindex/internal/scan"
	"roindex/internal/search"
	"roindex/internal/search/sqlsearch"
	"roindex/internal/store"
	"roindex/internal/store/open"
	"roindex/internal/web"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func splitGlobalFlags(args []string) (global, rest []string) {
	isGlobal := func(name string) bool {
		switch name {
		case "config", "dsn", "listen", "interval", "web-host", "port":
			return true
		}
		return false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			trimmed := strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
			name, _, hasEq := strings.Cut(trimmed, "=")
			if isGlobal(name) {
				global = append(global, a)
				if !hasEq && i+1 < len(args) {
					i++
					global = append(global, args[i])
				}
				continue
			}
		}
		rest = append(rest, a)
	}
	return global, rest
}

func run(args []string) error {
	var cfgPath string
	var ov config.Overrides
	var webHost string
	var webPort int
	fs := flag.NewFlagSet("roindex", flag.ContinueOnError)
	fs.StringVar(&cfgPath, "config", "", "path to YAML config file")
	fs.StringVar(&ov.DSN, "dsn", "", "database DSN (overrides config)")
	fs.StringVar(&ov.Listen, "listen", "", "HTTP listen address (overrides config)")
	fs.DurationVar(&ov.Interval, "interval", 0, "rescan schedule interval, e.g. 15m, 1h, 6h (overrides config)")
	fs.StringVar(&webHost, "web-host", "false", "enable minimal web UI on host (false, localhost, 0.0.0.0, ...)")
	fs.IntVar(&webPort, "port", 8081, "port for the minimal web UI when --web-host is enabled")
	fs.Usage = usage
	globalArgs, restArgs := splitGlobalFlags(args)
	if err := fs.Parse(globalArgs); err != nil {
		return err
	}
	if err := fs.Parse(restArgs); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		usage()
		return errors.New("command required")
	}
	cmd, rest := fs.Arg(0), fs.Args()[1:]
	if cmd == "version" {
		fmt.Println("roindex", version)
		return nil
	}

	cfg, err := config.Load(cfgPath, ov)
	if err != nil {
		return err
	}
	webAddr, err := resolveWebAddr(webHost, webPort, cfg.API.Listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	switch cmd {
	case "serve":
		if len(rest) > 0 {
			return fmt.Errorf("serve takes no arguments (unexpected %v)", rest)
		}
		return serve(ctx, cfg, log, true, true, webAddr)
	case "agent":
		if len(rest) > 0 {
			return fmt.Errorf("agent takes no arguments (unexpected %v)", rest)
		}
		return serve(ctx, cfg, log, true, false, "")
	case "api":
		if len(rest) > 0 {
			return fmt.Errorf("api takes no arguments (unexpected %v)", rest)
		}
		return serve(ctx, cfg, log, false, true, webAddr)
	case "scan":
		return cmdScan(ctx, cfg, log, rest)
	case "search":
		return cmdSearch(ctx, cfg, rest)
	case "apikey":
		return cmdAPIKey(ctx, cfg, rest)
	case "config":
		return cmdConfig(ctx, cfg, rest)
	default:
		usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func resolveWebAddr(host string, port int, apiListen string) (string, error) {
	h := strings.TrimSpace(host)
	if h == "" || strings.EqualFold(h, "false") {
		return "", nil
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("--port must be between 1 and 65535 (got %d)", port)
	}
	addr := net.JoinHostPort(h, strconv.Itoa(port))
	if addr == apiListen {
		return "", fmt.Errorf("web UI address %s collides with API listen address", addr)
	}
	return addr, nil
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: roindex [--config file] [--dsn dsn] [--listen addr] [--interval dur] [--web-host false|host] [--port n] <command> [args]

commands:
  serve                        run scheduler, scanner and HTTP API (and optional web UI)
  agent                        run scheduler and scanner only (central PostgreSQL)
  api                          run HTTP API only (and optional web UI; central PostgreSQL)
  scan [root]                  one-shot scan (--dry-run, --accept-deletes, --verbose)
  search [flags] [terms...]    query the index
  apikey create|list|revoke    manage API keys
  config check                 validate configuration, mounts and database
  version                      print version`)
}

func serve(ctx context.Context, cfg *config.Config, log *slog.Logger, doScan, doAPI bool, webAddr string) error {
	s, err := open.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer s.Close()

	if doScan {
		sc := scan.New(s, cfg.Agent, cfg.Scan, log)
		if !doAPI {
			log.Info("agent starting", "agent", cfg.Agent, "roots", len(cfg.Roots))
			sc.Schedule(ctx, cfg.Roots)
			return nil
		}
		go sc.Schedule(ctx, cfg.Roots)
	}

	apiHandler := api.New(s, sqlsearch.New(s), log)
	newHTTPServer := func(addr string, h http.Handler) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           h,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
	}

	servers := []*http.Server{newHTTPServer(cfg.API.Listen, apiHandler)}
	labels := []string{"api"}
	if webAddr != "" {
		servers = append(servers, newHTTPServer(webAddr, web.New(apiHandler)))
		labels = append(labels, "web")
	}

	errCh := make(chan error, len(servers))
	for i, srv := range servers {
		go func(name string, srv *http.Server) {
			log.Info(name+" listening", "addr", srv.Addr, "tls", cfg.API.TLSCert != "")
			var err error
			if cfg.API.TLSCert != "" {
				err = srv.ListenAndServeTLS(cfg.API.TLSCert, cfg.API.TLSKey)
			} else {
				err = srv.ListenAndServe()
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(labels[i], srv)
	}

	var runErr error
	select {
	case runErr = <-errCh:
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shut); err != nil && runErr == nil {
			runErr = err
		}
	}
	return runErr
}

func cmdScan(ctx context.Context, cfg *config.Config, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	var opts scan.Options
	var conc int
	fs.BoolVar(&opts.DryRun, "dry-run", false, "walk and report counts without writing to the database")
	fs.BoolVar(&opts.AcceptDeletes, "accept-deletes", false, "apply removals even if they trip a delete guard")
	fs.IntVar(&conc, "concurrency", 0, "override per-root concurrency")
	var verbose bool
	fs.BoolVar(&verbose, "verbose", false, "show scan targets, settings and live progress")
	if err := fs.Parse(args); err != nil {
		return err
	}
	targets := cfg.Roots
	if fs.NArg() > 0 {
		name := fs.Arg(0)
		targets = nil
		for _, r := range cfg.Roots {
			if r.Name == name {
				targets = append(targets, r)
			}
		}
		if len(targets) == 0 {
			return fmt.Errorf("root %q is not configured", name)
		}
	}
	if len(targets) == 0 {
		return errors.New("no roots configured")
	}
	var s *store.Store
	if !opts.DryRun {
		var err error
		if s, err = open.Open(ctx, cfg.Database); err != nil {
			return err
		}
		defer s.Close()
	}
	sc := scan.New(s, cfg.Agent, cfg.Scan, log)
	var firstErr error
	for _, r := range targets {
		if conc > 0 {
			r.Concurrency = conc
		}
		t0 := time.Now()
		var res store.Scan
		var err error
		estimateDirs := int64(0)
		if verbose {
			if s != nil {
				estimateDirs, err = previousScanDirs(ctx, s, cfg.Agent, r.Name)
				if err != nil {
					return fmt.Errorf("read previous scan for root %q: %w", r.Name, err)
				}
			}
			mode := "apply"
			if opts.DryRun {
				mode = "dry-run"
			}
			oneFileSystem := r.OneFileSystem == nil || *r.OneFileSystem
			fmt.Fprintf(os.Stderr, "scan starting root=%q target=%q mode=%s concurrency=%d max_depth=%d exclude=%q require_fstype=%q one_file_system=%t previous_dirs=%d\n",
				r.Name, safeTargetPath(r.Path), mode, r.Concurrency, r.MaxDepth, r.Exclude, r.RequireFSType, oneFileSystem, estimateDirs)
			fmt.Fprintln(os.Stderr, formatScanProgress(r.Name, store.Counts{}, time.Since(t0), estimateDirs))

			var mu sync.Mutex
			var current store.Counts
			progressOpts := opts
			progressOpts.Progress = func(counts store.Counts) {
				mu.Lock()
				current = counts
				mu.Unlock()
			}
			type scanRunResult struct {
				scan store.Scan
				err  error
			}
			done := make(chan scanRunResult, 1)
			go func() {
				scanRes, runErr := sc.Run(ctx, r, progressOpts)
				done <- scanRunResult{scan: scanRes, err: runErr}
			}()
			ticker := time.NewTicker(time.Second)
		scanLoop:
			for {
				select {
				case <-ticker.C:
					mu.Lock()
					counts := current
					mu.Unlock()
					fmt.Fprintln(os.Stderr, formatScanProgress(r.Name, counts, time.Since(t0), estimateDirs))
				case result := <-done:
					ticker.Stop()
					res, err = result.scan, result.err
					break scanLoop
				}
			}
		} else {
			res, err = sc.Run(ctx, r, opts)
		}
		dt := time.Since(t0).Round(time.Millisecond)
		rate := float64(res.Files) / max(0.001, time.Since(t0).Seconds())
		fmt.Printf("root=%s status=%s dirs=%d files=%d added=%d updated=%d removed=%d excluded=%d held=%d errors=%d skipped=%d duration=%s rate=%.0f/s\n",
			r.Name, res.Status, res.Dirs, res.Files, res.Added, res.Updated, res.Removed, res.Excluded, res.Held, res.Errors, res.Skipped, dt, rate)
		if res.Error != "" {
			fmt.Fprintln(os.Stderr, "  note:", res.Error)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func previousScanDirs(ctx context.Context, s *store.Store, agent, rootName string) (int64, error) {
	roots, err := s.Roots(ctx)
	if err != nil {
		return 0, err
	}
	for _, root := range roots {
		if root.Agent != agent || root.Name != rootName {
			continue
		}
		scans, err := s.Scans(ctx, []int64{root.ID}, 20)
		if err != nil {
			return 0, err
		}
		for _, previous := range scans {
			switch previous.Status {
			case store.StatusSuccess, store.StatusPartial, store.StatusHeld:
				if previous.Dirs > 0 {
					return previous.Dirs, nil
				}
			}
		}
		return 0, nil
	}
	return 0, nil
}

func formatScanProgress(root string, counts store.Counts, elapsed time.Duration, estimateDirs int64) string {
	seconds := max(elapsed.Seconds(), 0.001)
	dirsPerSecond := float64(counts.Dirs) / seconds
	filesPerSecond := float64(counts.Files) / seconds
	eta := "unknown (no previous scan estimate)"
	switch {
	case estimateDirs > 0 && counts.Dirs >= estimateDirs:
		eta = "unknown (past previous scan estimate)"
	case estimateDirs > 0 && dirsPerSecond > 0:
		remaining := float64(estimateDirs-counts.Dirs) / dirsPerSecond
		eta = "~" + (time.Duration(remaining * float64(time.Second))).Round(time.Second).String()
	case estimateDirs > 0:
		eta = fmt.Sprintf("calculating (previous scan: %d dirs)", estimateDirs)
	}
	return fmt.Sprintf("scan progress root=%q dirs=%d files=%d errors=%d skipped=%d elapsed=%s dirs_per_sec=%.1f files_per_sec=%.1f ETA=%s",
		root, counts.Dirs, counts.Files, counts.Errors, counts.Skipped, elapsed.Round(time.Second), dirsPerSecond, filesPerSecond, eta)
}

func safeTargetPath(path string) string {
	u, err := url.Parse(path)
	if err != nil || !strings.EqualFold(u.Scheme, "ftp") {
		return path
	}
	if u.User != nil {
		u.User = url.User("redacted")
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func cmdSearch(ctx context.Context, cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	var q search.Query
	var ext, root, agent string
	var asJSON bool
	fs.StringVar(&q.Scope, "scope", search.ScopeBoth, "match scope: name, path or both")
	fs.StringVar(&q.Name, "name", "", "exact name or * ? glob")
	fs.StringVar(&q.PathPrefix, "path", "", "directory prefix")
	fs.StringVar(&ext, "ext", "", "comma-separated extensions")
	fs.StringVar(&q.Type, "type", "", "file type category")
	fs.StringVar(&root, "root", "", "comma-separated root names")
	fs.StringVar(&agent, "agent", "", "comma-separated agent names")
	fs.StringVar(&q.Sort, "sort", "name", "name, size, mtime (prefix with - for descending)")
	fs.IntVar(&q.Limit, "limit", 50, "maximum results")
	fs.BoolVar(&q.IncludeDeleted, "deleted", false, "include soft-deleted files")
	fs.BoolVar(&q.Count, "count", false, "also compute total count")
	fs.BoolVar(&asJSON, "json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	q.Text = strings.Join(fs.Args(), " ")
	if ext != "" {
		q.Ext = strings.Split(ext, ",")
	}
	if root != "" {
		q.Root = strings.Split(root, ",")
	}
	if agent != "" {
		q.Agent = strings.Split(agent, ",")
	}
	s, err := open.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer s.Close()
	eng := sqlsearch.New(s)
	res, err := eng.Search(ctx, q)
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(res)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	for _, f := range res.Files {
		fmt.Fprintf(tw, "%s/%s\t%d\t%s\t%s\n", f.Agent, f.Root, f.Size, f.Mtime.Format("2006-01-02 15:04"), f.Path)
	}
	tw.Flush()
	if res.Total != nil {
		fmt.Fprintf(os.Stderr, "%d total\n", *res.Total)
	}
	return nil
}

func cmdAPIKey(ctx context.Context, cfg *config.Config, args []string) error {
	if len(args) == 0 {
		return errors.New("apikey subcommand required: create, list, revoke")
	}
	s, err := open.Open(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer s.Close()
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("apikey create", flag.ContinueOnError)
		var label, role, roots string
		var ttl time.Duration
		fs.StringVar(&label, "label", "", "human label")
		fs.StringVar(&role, "role", "read", "read or admin")
		fs.StringVar(&roots, "roots", "", "comma-separated allowed roots (empty = all)")
		fs.DurationVar(&ttl, "ttl", 0, "optional lifetime, e.g. 720h")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var allowed []string
		if roots != "" {
			allowed = strings.Split(roots, ",")
		}
		token, k, err := api.CreateKey(ctx, s, label, role, allowed, ttl)
		if err != nil {
			return err
		}
		fmt.Printf("id:    %s\ntoken: %s\n(shown once; store it now)\n", k.ID, token)
		return nil
	case "list":
		keys, err := s.Keys(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tROLE\tROOTS\tREVOKED\tLABEL")
		for _, k := range keys {
			rt := "*"
			if len(k.Roots) > 0 {
				rt = strings.Join(k.Roots, ",")
			}
			rev := ""
			if k.Revoked > 0 {
				rev = time.Unix(k.Revoked, 0).UTC().Format("2006-01-02")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", k.ID, k.Role, rt, rev, k.Label)
		}
		return tw.Flush()
	case "revoke":
		if len(args) < 2 {
			return errors.New("usage: roindex apikey revoke <id>")
		}
		return s.RevokeKey(ctx, args[1])
	default:
		return fmt.Errorf("unknown apikey subcommand %q", args[0])
	}
}

func cmdConfig(ctx context.Context, cfg *config.Config, args []string) error {
	if len(args) == 0 || args[0] != "check" {
		return errors.New("usage: roindex config check")
	}
	s, err := open.Open(ctx, cfg.Database)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer s.Close()
	if err := s.Ping(ctx); err != nil {
		return fmt.Errorf("database ping: %w", err)
	}
	fmt.Printf("database ok (agent=%s)\n", cfg.Agent)
	for _, r := range cfg.Roots {
		id, err := mount.Verify(r)
		if err != nil {
			return fmt.Errorf("root %s: %w", r.Name, err)
		}
		if runtime.GOOS == "linux" && len(r.RequireFSType) == 0 && r.Sentinel == "" {
			fmt.Fprintf(os.Stderr, "warning: root %s has neither require_fstype nor sentinel set\n", r.Name)
		}
		fmt.Printf("root %s ok (%s %s)\n", r.Name, r.Path, id)
	}
	return nil
}
