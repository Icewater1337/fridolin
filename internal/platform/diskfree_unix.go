//go:build unix

package platform

import "golang.org/x/sys/unix"

// DiskSpace returns the size of the file system that holds path, which
// must exist, and the bytes free to an unprivileged user on it.
func DiskSpace(path string) (total, free uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	total, free = spaceOf(&st)
	return total, free, nil
}

// spaceOf returns the size and the free bytes st tells of. Blocks and
// Bavail have other types on each system.
func spaceOf(st *unix.Statfs_t) (total, free uint64) {
	size := blockSize(st)
	return uint64(st.Blocks) * size, uint64(st.Bavail) * size
}
