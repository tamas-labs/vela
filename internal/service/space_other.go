//go:build !linux

package service

import (
	"errors"
	"fmt"
	"runtime"
)

// statfs cannot tell the space on this operating system: the block counts
// of statfs(2) differ between systems, and the daemon runs on Linux.
func statfs(string) (Space, error) {
	return Space{}, fmt.Errorf("the space of a volume on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
