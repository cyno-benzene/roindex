//go:build !unix

package walker

import "io/fs"

// Windows junctions and volume mount points are reparse points, which the walker
// already skips because they are neither directories nor regular files.
func device(fs.FileInfo) uint64 { return 0 }

func crossesDevice(fs.DirEntry, uint64) bool { return false }
