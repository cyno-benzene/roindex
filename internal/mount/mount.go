// Package mount verifies that a root is what the configuration expects before it
// is scanned, so that an unmounted share is never mistaken for deleted files.
package mount

import (
	"bufio"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"roindex/internal/config"
)

// Info describes the mount that holds a path.
type Info struct {
	Point  string
	FSType string
	Source string
}

// Verify checks the root and returns an identifier of its backing mount, which is
// empty where the platform cannot tell.
func Verify(r config.Root) (string, error) {
	if config.IsRemotePath(r.Path) {
		u, err := url.Parse(r.Path)
		if err != nil || u.Hostname() == "" {
			return "", fmt.Errorf("invalid remote root URI %q", r.Path)
		}
		return strings.ToLower(u.Scheme) + " " + u.Host, nil
	}
	st, err := os.Stat(r.Path)
	if err != nil {
		return "", fmt.Errorf("root unavailable: %w", err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", r.Path)
	}
	id := ""
	info, err := lookup(r.Path)
	if err == nil {
		id = info.FSType + " " + info.Source
	}
	if len(r.RequireFSType) > 0 || r.RequireSource != "" {
		if err != nil {
			return "", fmt.Errorf("cannot verify mount: %w", err)
		}
		if len(r.RequireFSType) > 0 && !slices.ContainsFunc(r.RequireFSType, func(want string) bool {
			return strings.EqualFold(want, info.FSType)
		}) {
			return "", fmt.Errorf("%s is on filesystem %q, want one of %v (not mounted?)", r.Path, info.FSType, r.RequireFSType)
		}
		if r.RequireSource != "" && !strings.EqualFold(strings.TrimRight(info.Source, "/"), strings.TrimRight(r.RequireSource, "/")) {
			return "", fmt.Errorf("%s is mounted from %q, want %q", r.Path, info.Source, r.RequireSource)
		}
	}
	if r.Sentinel != "" {
		if _, err := os.Lstat(filepath.Join(r.Path, r.Sentinel)); err != nil {
			return "", fmt.Errorf("sentinel file missing: %w", err)
		}
	}
	return id, nil
}

// parseMountInfo returns the mount that holds path, reading /proc/self/mountinfo
// format. Later entries shadow earlier ones on the same mount point.
func parseMountInfo(r io.Reader, path string) (Info, error) {
	var best Info
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		before, after, ok := strings.Cut(sc.Text(), " - ")
		if !ok {
			continue
		}
		left, right := strings.Fields(before), strings.Fields(after)
		if len(left) < 5 || len(right) < 2 {
			continue
		}
		point := unescape(left[4])
		if point != "/" && path != point && !strings.HasPrefix(path, point+"/") {
			continue
		}
		if len(point) >= len(best.Point) {
			best = Info{Point: point, FSType: right[0], Source: unescape(right[1])}
		}
	}
	if err := sc.Err(); err != nil {
		return Info{}, err
	}
	if best.Point == "" {
		return Info{}, fmt.Errorf("no mount found for %s", path)
	}
	return best, nil
}

// unescape decodes the octal escapes (\040 for space) used in mountinfo.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
