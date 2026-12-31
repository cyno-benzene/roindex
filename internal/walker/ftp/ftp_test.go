package ftp_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"roindex/internal/walker"
	"roindex/internal/walker/ftp"
)

func startMockFTP(t *testing.T, supportMLSD bool, tree map[string][]string) (url string, seenCmds func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu   sync.Mutex
		cmds []string
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				write := func(s string) { _, _ = fmt.Fprintf(conn, "%s\r\n", s) }
				write("220 mock ftp ready")
				var dataLn net.Listener
				defer func() {
					if dataLn != nil {
						_ = dataLn.Close()
					}
				}()
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					verb, arg, _ := strings.Cut(line, " ")
					verb = strings.ToUpper(verb)
					mu.Lock()
					cmds = append(cmds, verb)
					mu.Unlock()
					switch verb {
					case "USER":
						write("331 password required")
					case "PASS":
						write("230 logged in")
					case "TYPE":
						write("200 ok")
					case "EPSV":
						if dataLn != nil {
							_ = dataLn.Close()
						}
						dataLn, err = net.Listen("tcp", "127.0.0.1:0")
						if err != nil {
							write("425 cant open data")
							continue
						}
						port := dataLn.Addr().(*net.TCPAddr).Port
						write(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", port))
					case "MLSD":
						if !supportMLSD {
							if dataLn != nil {
								_ = dataLn.Close()
								dataLn = nil
							}
							write("502 command not implemented")
							continue
						}
						serveData(write, dataLn, tree[arg])
						dataLn = nil
					case "LIST":
						serveData(write, dataLn, tree[arg])
						dataLn = nil
					case "QUIT":
						write("221 bye")
						return
					default:
						write("502 unknown")
					}
				}
			}(c)
		}
	}()

	return "ftp://" + ln.Addr().String() + "/", func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(cmds))
		copy(out, cmds)
		return out
	}
}

func serveData(write func(string), dataLn net.Listener, lines []string) {
	if dataLn == nil {
		write("425 no data listener")
		return
	}
	dc, err := dataLn.Accept()
	_ = dataLn.Close()
	if err != nil {
		write("425 accept failed")
		return
	}
	write("150 opening data connection")
	for _, l := range lines {
		_, _ = fmt.Fprintf(dc, "%s\r\n", l)
	}
	_ = dc.Close()
	write("226 transfer complete")
}

func TestFTPWalkMLSDAndReadOnly(t *testing.T) {
	tree := map[string][]string{
		"/": {
			"type=dir;modify=20260409100000; DCIM",
			"type=file;size=42;modify=20260409100000; readme.txt",
		},
		"/DCIM": {
			"type=file;size=1024;modify=20260409100100; photo 1.jpg",
		},
	}
	u, seenCmds := startMockFTP(t, true, tree)
	src, root, err := ftp.ParseURL(u)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	w, err := walker.Start(context.Background(), walker.Options{Root: root, Source: src, Concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for d := range w.Out {
		for _, e := range d.Entries {
			if !e.IsDir {
				files = append(files, strings.TrimPrefix(d.Rel+"/"+e.Name, "/"))
			}
		}
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 files from MLSD walk, got %v", files)
	}
	for _, cmd := range seenCmds() {
		switch cmd {
		case "RETR", "STOR", "DELE", "MKD", "RMD", "RNFR", "RNTO":
			t.Fatalf("mutating/download FTP command sent: %s", cmd)
		}
	}
}

func TestFTPWalkLISTFallback(t *testing.T) {
	tree := map[string][]string{
		"/": {
			"total 4",
			"drwxr-xr-x 2 user group 4096 Apr 09 10:00 Music",
			"-rw-r--r-- 1 user group 1234 Apr 09 10:00 notes.txt",
			"lrwxrwxrwx 1 user group    5 Apr 09 10:00 link -> Music",
		},
		"/Music": {
			"-rw-r--r-- 1 user group 5678 Dec 31 2025 track one.mp3",
		},
	}
	u, _ := startMockFTP(t, false, tree)
	src, root, err := ftp.ParseURL(u)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	w, err := walker.Start(context.Background(), walker.Options{Root: root, Source: src, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for d := range w.Out {
		for _, e := range d.Entries {
			if !e.IsDir {
				files = append(files, strings.TrimPrefix(d.Rel+"/"+e.Name, "/"))
			}
		}
	}
	if len(files) != 2 || w.Skipped.Load() != 1 {
		t.Fatalf("expected 2 files and 1 skipped symlink, got files=%v skipped=%d", files, w.Skipped.Load())
	}
}
