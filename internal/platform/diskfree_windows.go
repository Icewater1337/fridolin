//go:build windows

package platform

import "golang.org/x/sys/windows"

// DiskSpace returns the size of the volume that holds path, which must
// exist, and the bytes free to the calling user on it.
func DiskSpace(path string) (total, free uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, nil); err != nil {
		return 0, 0, err
	}
	return total, free, nil
}
