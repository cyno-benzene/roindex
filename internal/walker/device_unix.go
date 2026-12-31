//go:build unix

package walker

import (
	"io/fs"
	"syscall"
)

func device(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}

// crossesDevice stats a subdirectory to detect a different filesystem mounted on it.
func crossesDevice(e fs.DirEntry, dev uint64) bool {
	info, err := e.Info()
	if err != nil {
		return false // listing it will report the problem
	}
	return device(info) != dev
}
