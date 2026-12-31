//go:build linux

package mount

import (
	"os"
	"path/filepath"
)

func lookup(path string) (Info, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Info{}, err
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	return parseMountInfo(f, real)
}
