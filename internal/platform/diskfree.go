package platform

// FreeBytes returns the bytes free to an unprivileged user on the file
// system that holds path, which must exist.
func FreeBytes(path string) (uint64, error) {
	_, free, err := DiskSpace(path)
	return free, err
}
