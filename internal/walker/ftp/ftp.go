// Package ftp provides a strictly read-only FTP directory listing Source for
// internal/walker. It supports MLSD (RFC 3659) with Unix LIST fallback and
// never downloads or mutates files.
package ftp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"roindex/internal/walker"
)

// Source is a pooled, read-only FTP directory lister implementing walker.Source.
type Source struct {
	addr    string // host:port
	host    string // host without port (for PASV/EPSV dial)
	user    string
	pass    string
	timeout time.Duration

	mu   sync.Mutex
	pool []*conn
	mlsd int // 0=unknown, 1=supported, -1=unsupported
}

// ParseURL parses an ftp://[user[:pass]@]host[:port]/path URI and returns a
// Source plus the starting remote directory path.
func ParseURL(raw string) (*Source, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", fmt.Errorf("invalid ftp URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "ftp") {
		return nil, "", fmt.Errorf("expected ftp:// URL, got %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return nil, "", errors.New("ftp URL missing host")
	}
	port := u.Port()
	if port == "" {
		port = "21"
	}
	user := "anonymous"
	pass := "roindex@local"
	if u.User != nil {
		if n := u.User.Username(); n != "" {
			user = n
		}
		if p, ok := u.User.Password(); ok {
			pass = p
		}
	}
	startPath := u.Path
	if startPath == "" {
		startPath = "/"
	}
	return &Source{
		addr:    net.JoinHostPort(host, port),
		host:    host,
		user:    user,
		pass:    pass,
		timeout: 20 * time.Second,
	}, startPath, nil
}

type conn struct {
	netConn net.Conn
	tp      *textproto.Conn
}

func (c *conn) close() {
	_ = c.tp.Close()
	_ = c.netConn.Close()
}

func (c *conn) cmd(expect int, format string, args ...any) (int, string, error) {
	id, err := c.tp.Cmd(format, args...)
	if err != nil {
		return 0, "", err
	}
	c.tp.StartResponse(id)
	defer c.tp.EndResponse(id)
	return c.tp.ReadResponse(expect)
}

func (s *Source) acquire(ctx context.Context) (*conn, error) {
	s.mu.Lock()
	if n := len(s.pool); n > 0 {
		c := s.pool[n-1]
		s.pool = s.pool[:n-1]
		s.mu.Unlock()
		return c, nil
	}
	s.mu.Unlock()

	d := net.Dialer{Timeout: s.timeout}
	nc, err := d.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, err
	}
	_ = nc.SetDeadline(time.Now().Add(s.timeout))
	tp := textproto.NewConn(nc)
	c := &conn{netConn: nc, tp: tp}
	if _, _, err := tp.ReadResponse(220); err != nil {
		c.close()
		return nil, fmt.Errorf("ftp greeting: %w", err)
	}
	code, _, err := c.cmd(0, "USER %s", s.user)
	if err != nil {
		c.close()
		return nil, err
	}
	if code == 331 {
		if _, _, err := c.cmd(230, "PASS %s", s.pass); err != nil {
			c.close()
			return nil, fmt.Errorf("ftp login: %w", err)
		}
	} else if code != 230 {
		c.close()
		return nil, fmt.Errorf("ftp USER rejected: %d", code)
	}
	_, _, _ = c.cmd(200, "TYPE I")
	return c, nil
}

func (s *Source) release(c *conn, broken bool) {
	if broken {
		c.close()
		return
	}
	s.mu.Lock()
	if len(s.pool) < 16 {
		s.pool = append(s.pool, c)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	c.close()
}

// Close closes all pooled FTP control connections.
func (s *Source) Close() error {
	s.mu.Lock()
	conns := s.pool
	s.pool = nil
	s.mu.Unlock()
	for _, c := range conns {
		_, _, _ = c.cmd(221, "QUIT")
		c.close()
	}
	return nil
}

func (s *Source) openData(ctx context.Context, c *conn) (net.Conn, error) {
	// Prefer EPSV (IPv4/IPv6 friendly), fall back to PASV.
	code, msg, err := c.cmd(0, "EPSV")
	if err == nil && code == 229 {
		if port, ok := parseEPSVPort(msg); ok {
			d := net.Dialer{Timeout: s.timeout}
			return d.DialContext(ctx, "tcp", net.JoinHostPort(s.host, strconv.Itoa(port)))
		}
	}
	code, msg, err = c.cmd(227, "PASV")
	if err != nil {
		return nil, fmt.Errorf("ftp passive mode: %w", err)
	}
	addr, ok := parsePASVAddr(msg)
	if !ok {
		return nil, fmt.Errorf("ftp PASV parse failed: %q", msg)
	}
	d := net.Dialer{Timeout: s.timeout}
	return d.DialContext(ctx, "tcp", addr)
}

// ListDir lists a single remote directory using MLSD (preferred) or LIST.
func (s *Source) ListDir(ctx context.Context, path string, progress func()) ([]walker.RawEntry, error) {
	c, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	_ = c.netConn.SetDeadline(time.Now().Add(s.timeout))

	s.mu.Lock()
	mode := s.mlsd
	s.mu.Unlock()

	useMLSD := mode >= 0
	var (
		entries []walker.RawEntry
		broken  bool
	)
	if useMLSD {
		entries, err = s.listWithCmd(ctx, c, "MLSD", path, progress, parseMLSDLine)
		if err != nil && isUnsupported(err) {
			s.mu.Lock()
			s.mlsd = -1
			s.mu.Unlock()
			useMLSD = false
			entries, err = s.listWithCmd(ctx, c, "LIST", path, progress, parseLISTLine)
		} else if err == nil && mode == 0 {
			s.mu.Lock()
			s.mlsd = 1
			s.mu.Unlock()
		}
	} else {
		entries, err = s.listWithCmd(ctx, c, "LIST", path, progress, parseLISTLine)
	}
	if err != nil {
		broken = true
	}
	s.release(c, broken)
	return entries, err
}

type ftpErr struct {
	code int
	msg  string
}

func (e ftpErr) Error() string { return fmt.Sprintf("ftp %d: %s", e.code, e.msg) }

func isUnsupported(err error) bool {
	var fe ftpErr
	return errors.As(err, &fe) && (fe.code == 500 || fe.code == 502 || fe.code == 504)
}

func (s *Source) listWithCmd(ctx context.Context, c *conn, verb, path string, progress func(), parse func(string) (walker.RawEntry, bool)) ([]walker.RawEntry, error) {
	data, err := s.openData(ctx, c)
	if err != nil {
		return nil, err
	}
	_ = data.SetDeadline(time.Now().Add(s.timeout))

	id, err := c.tp.Cmd("%s %s", verb, path)
	if err != nil {
		_ = data.Close()
		return nil, err
	}
	c.tp.StartResponse(id)
	code, msg, err := c.tp.ReadCodeLine(0)
	if err != nil || (code != 125 && code != 150) {
		c.tp.EndResponse(id)
		_ = data.Close()
		if err != nil {
			return nil, err
		}
		return nil, ftpErr{code: code, msg: msg}
	}

	var out []walker.RawEntry
	sc := bufio.NewScanner(data)
	sc.Buffer(make([]byte, 32*1024), 512*1024)
	for sc.Scan() {
		if progress != nil {
			progress()
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if e, ok := parse(line); ok {
			out = append(out, e)
		}
	}
	scanErr := sc.Err()
	_ = data.Close()

	_, _, endErr := c.tp.ReadResponse(226)
	c.tp.EndResponse(id)
	if scanErr != nil && !errors.Is(scanErr, io.EOF) {
		return nil, scanErr
	}
	if endErr != nil {
		return nil, endErr
	}
	return out, nil
}

func parseEPSVPort(msg string) (int, bool) {
	start := strings.Index(msg, "(|||")
	end := strings.Index(msg, "|)")
	if start < 0 || end <= start+4 {
		return 0, false
	}
	p, err := strconv.Atoi(msg[start+4 : end])
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

func parsePASVAddr(msg string) (string, bool) {
	start := strings.IndexByte(msg, '(')
	end := strings.IndexByte(msg, ')')
	if start < 0 || end <= start+1 {
		return "", false
	}
	parts := strings.Split(msg[start+1:end], ",")
	if len(parts) != 6 {
		return "", false
	}
	nums := make([]int, 6)
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 || n > 255 {
			return "", false
		}
		nums[i] = n
	}
	host := fmt.Sprintf("%d.%d.%d.%d", nums[0], nums[1], nums[2], nums[3])
	port := nums[4]*256 + nums[5]
	return net.JoinHostPort(host, strconv.Itoa(port)), true
}

// parseMLSDLine parses an RFC 3659 MLSD line: "fact=val;fact=val; filename".
func parseMLSDLine(line string) (walker.RawEntry, bool) {
	factsPart, name, ok := strings.Cut(line, " ")
	if !ok || name == "" || name == "." || name == ".." {
		return walker.RawEntry{}, false
	}
	var e walker.RawEntry
	e.Name = name
	e.Regular = true
	for _, fact := range strings.Split(factsPart, ";") {
		k, v, ok := strings.Cut(fact, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(k) {
		case "type":
			switch strings.ToLower(v) {
			case "dir":
				e.IsDir = true
				e.Regular = false
			case "cdir", "pdir":
				return walker.RawEntry{}, false
			case "file":
				e.Regular = true
			default:
				e.Regular = false
			}
		case "size":
			if sz, err := strconv.ParseInt(v, 10, 64); err == nil {
				e.Size = sz
			}
		case "modify":
			if t, err := time.Parse("20060102150405", v); err == nil {
				e.MtimeNS = t.UTC().UnixNano()
			} else if t, err := time.Parse("20060102150405.999999999", v); err == nil {
				e.MtimeNS = t.UTC().UnixNano()
			}
		}
	}
	return e, true
}

// parseLISTLine parses standard Unix-style FTP LIST output.
func parseLISTLine(line string) (walker.RawEntry, bool) {
	if strings.HasPrefix(line, "total ") {
		return walker.RawEntry{}, false
	}
	fields := strings.Fields(line)
	if len(fields) < 9 || len(fields[0]) < 10 {
		return walker.RawEntry{}, false
	}
	mode := fields[0]
	var e walker.RawEntry
	switch mode[0] {
	case 'd':
		e.IsDir = true
	case '-':
		e.Regular = true
	default:
		// symlink or special file
		e.Regular = false
	}
	if sz, err := strconv.ParseInt(fields[4], 10, 64); err == nil && e.Regular {
		e.Size = sz
	}
	// Reconstruct name preserving internal spaces (after 8th field).
	name := extractNthField(line, 8)
	if i := strings.Index(name, " -> "); i >= 0 && !e.IsDir && !e.Regular {
		name = name[:i]
	}
	if name == "" || name == "." || name == ".." {
		return walker.RawEntry{}, false
	}
	e.Name = name
	if t, ok := parseLISTTime(fields[5], fields[6], fields[7]); ok {
		e.MtimeNS = t.UTC().UnixNano()
	}
	return e, true
}

func extractNthField(line string, n int) string {
	i := 0
	for field := 0; field < n; field++ {
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		for i < len(line) && line[i] != ' ' && line[i] != '\t' {
			i++
		}
	}
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return line[i:]
}

func parseLISTTime(month, day, yearOrTime string) (time.Time, bool) {
	if strings.Contains(yearOrTime, ":") {
		now := time.Now().UTC()
		t, err := time.Parse("Jan 2 15:04 2006", fmt.Sprintf("%s %s %s %d", month, day, yearOrTime, now.Year()))
		if err != nil {
			return time.Time{}, false
		}
		if t.After(now.Add(24 * time.Hour)) {
			t = t.AddDate(-1, 0, 0)
		}
		return t, true
	}
	t, err := time.Parse("Jan 2 2006", fmt.Sprintf("%s %s %s", month, day, yearOrTime))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
