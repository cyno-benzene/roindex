//go:build !linux

package mount

import "errors"

func lookup(string) (Info, error) {
	return Info{}, errors.New("mount verification is only supported on Linux; use a sentinel file")
}
