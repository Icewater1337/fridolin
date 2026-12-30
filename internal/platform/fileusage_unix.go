//go:build unix

package platform

import (
	"io/fs"
	"syscall"
	"time"
)

// FileUsage is what the file fi describes takes on its disk: less than its
// size for a sparse one, such as a virtual machine's disk.
func FileUsage(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Blocks) * 512
	}
	return uint64(max(fi.Size(), 0))
}

// LastChange is when the file fi describes was last written, renamed or
// given other permissions: a file unpacked from an archive a minute ago
// says so, whatever date the archive gave it.
func LastChange(fi fs.FileInfo) time.Time {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if c := changeTime(st); c.After(fi.ModTime()) {
			return c
		}
	}
	return fi.ModTime()
}
