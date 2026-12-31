//go:build unix && !linux

package platform

import "golang.org/x/sys/unix"

// blockSize is the size of the blocks st counts in.
func blockSize(st *unix.Statfs_t) uint64 {
	return uint64(st.Bsize) // another type on each system
}
