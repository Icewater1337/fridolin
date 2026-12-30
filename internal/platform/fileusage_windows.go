//go:build windows

package platform

import (
	"io/fs"
	"time"
)

// FileUsage is what the file fi describes takes on its disk; Windows
// answers its size.
func FileUsage(fi fs.FileInfo) uint64 { return uint64(max(fi.Size(), 0)) }

// LastChange is when the file fi describes was last written.
func LastChange(fi fs.FileInfo) time.Time { return fi.ModTime() }
