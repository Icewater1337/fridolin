package platform

import "golang.org/x/sys/unix"

// blockSize is the size of the blocks st counts in. On Linux that is
// Frsize. Bsize is the best size of a transfer, which is another on some
// file systems: a Mac's folder bound into a container counts blocks of
// 4 KiB and has a Bsize of 1 MiB. Kernels before 2.6 leave Frsize 0.
func blockSize(st *unix.Statfs_t) uint64 {
	if st.Frsize > 0 {
		return uint64(st.Frsize)
	}
	return uint64(st.Bsize)
}
