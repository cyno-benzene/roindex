package mount

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"roindex/internal/config"
)

func TestParseMountInfo(t *testing.T) {
	sample := `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
54 22 0:45 / /mnt/finance rw,relatime - cifs //fileserver/finance ro,vers=3.0
55 22 0:46 / /mnt/my\040share rw,relatime - smb3 //fileserver/my\040share ro
56 22 0:47 / /mnt/finance rw,relatime - cifs //fileserver/finance2 ro
57 22 259:6 / /run/media/user/win rw,nosuid,nodev - fuseblk /dev/nvme0n1p6 rw,allow_other
`
	info, err := parseMountInfo(strings.NewReader(sample), "/mnt/finance/sub")
	if err != nil {
		t.Fatal(err)
	}
	if info.FSType != "cifs" || info.Source != "//fileserver/finance2" {
		t.Fatalf("expected shadowing mount, got %+v", info)
	}

	info, err = parseMountInfo(strings.NewReader(sample), "/mnt/my share")
	if err != nil {
		t.Fatal(err)
	}
	if info.FSType != "smb3" || info.Source != "//fileserver/my share" {
		t.Fatalf("escaped space failed: %+v", info)
	}

	info, err = parseMountInfo(strings.NewReader(sample), "/run/media/user/win/Users")
	if err != nil {
		t.Fatal(err)
	}
	if info.FSType != "fuseblk" || info.Source != "/dev/nvme0n1p6" {
		t.Fatalf("expected fuseblk block mount, got %+v", info)
	}

	// Unmounted mount point falls back to root filesystem (ext4).
	info, err = parseMountInfo(strings.NewReader(sample), "/mnt/unmounted")
	if err != nil {
		t.Fatal(err)
	}
	if info.FSType != "ext4" {
		t.Fatalf("expected ext4 fallback, got %+v", info)
	}
}

func TestVerifyFSTypeCaseInsensitive(t *testing.T) {
	dir := t.TempDir()
	info, err := lookup(dir)
	if err != nil {
		t.Skipf("mount lookup unavailable: %v", err)
	}
	r := config.Root{Name: "local", Path: dir, RequireFSType: []string{strings.ToUpper(info.FSType)}}
	if _, err := Verify(r); err != nil {
		t.Fatalf("expected case-insensitive fstype match for %q: %v", info.FSType, err)
	}
}

func TestVerifySentinel(t *testing.T) {
	dir := t.TempDir()
	r := config.Root{Name: "test", Path: dir, Sentinel: ".mounted"}
	if _, err := Verify(r); err == nil {
		t.Fatal("expected failure when sentinel is missing")
	}
	if err := os.WriteFile(filepath.Join(dir, ".mounted"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(r); err != nil {
		t.Fatalf("expected sentinel check to pass: %v", err)
	}
}
