//go:build unix

package platform

import "golang.org/x/sys/unix"

// DiskSpace returns the size of the file system that holds path, which
// must exist, and the bytes free to an unprivileged user on it.
func DiskSpace(path string) (total, free uint64, err error) {
	// Blocks, Bavail and Bsize have other types on each system.
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return uint64(st.Blocks) * uint64(st.Bsize), uint64(st.Bavail) * uint64(st.Bsize), nil
}
