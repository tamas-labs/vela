package service

import (
	"fmt"
	"syscall"
)

// statfs returns the space on the volume of dir. The block counts are in
// units of the fragment size, as statvfs(3) has them; kernels before 2.6 do
// not set it, and the block size stands in.
func statfs(dir string) (Space, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return Space{}, fmt.Errorf("statfs %s: %w", dir, err)
	}
	unit := int64(st.Frsize)
	if unit <= 0 {
		unit = int64(st.Bsize)
	}
	//nolint:gosec // the counts of a volume fit in an int64.
	return Space{Free: int64(st.Bavail) * unit, Total: int64(st.Blocks) * unit}, nil
}
