package nodeproto

import "time"

// DiskCleanCap (disk-clean) lets the core free space on the node's disk
// (docs/DISK.md): delete leftovers from a list the node's own code holds
// (internal/diskclean), and remove one of the build folders the node
// found itself, once the owner said yes to it. The core says how much may
// go, never which files. "disk_clean": false in node.json keeps the node
// from offering it.
type DiskCleanCap struct {
	// Sessions lets the core ask which of its own files the node owner's
	// Claude Code and Codex sessions used (disk.sessions): a file they
	// still use does not go to the cloud when the disk is full.
	Sessions bool `json:"sessions,omitempty"`
}

// The disk-clean methods.
const (
	MethodDiskClean    = "disk.clean"
	MethodDiskFolders  = "disk.folders"
	MethodDiskRemove   = "disk.remove"
	MethodDiskSessions = "disk.sessions"
)

// DiskCleanMethods are the methods of disk-clean.
var DiskCleanMethods = []string{MethodDiskClean, MethodDiskFolders, MethodDiskRemove, MethodDiskSessions}

// DiskCleanParams ask for a cleanup.
type DiskCleanParams struct {
	// All takes every cache that can be made again, not only what nobody
	// used for a day.
	All bool `json:"all,omitempty"`
	// DryRun deletes nothing and answers what would go.
	DryRun bool `json:"dry_run,omitempty"`
}

// DiskCleanItem is one thing a cleanup deleted, or would delete.
type DiskCleanItem struct {
	What string `json:"what"`
	// Bytes is what it took, 0 when the program that deleted it does not
	// say.
	Bytes uint64 `json:"bytes,omitempty"`
	Error string `json:"error,omitempty"`
}

// DiskCleanResult is what a cleanup did.
type DiskCleanResult struct {
	Items []DiskCleanItem `json:"items"`
	// Free are the bytes free afterwards.
	Free uint64 `json:"free,omitempty"`
}

// DiskFolder is a large folder of build output that git ignores.
type DiskFolder struct {
	Path string `json:"path"`
	// Repo is the repository it belongs to.
	Repo  string `json:"repo"`
	Bytes uint64 `json:"bytes"`
	// Changed is when the newest file in it was written.
	Changed time.Time `json:"changed"`
	// Keys are files in it that look like keys, which building again may
	// not bring back as they were.
	Keys []string `json:"keys,omitempty"`
	// InUse is set while a program has a file in it open.
	InUse bool `json:"in_use,omitempty"`
}

// DiskFoldersResult lists the folders, the largest first.
type DiskFoldersResult struct {
	Folders []DiskFolder `json:"folders"`
}

// DiskRemoveParams name one of DiskFoldersResult's folders.
type DiskRemoveParams struct {
	Path string `json:"path"`
}

// DiskRemoveResult is what removing it freed.
type DiskRemoveResult struct {
	Bytes uint64 `json:"bytes"`
	Free  uint64 `json:"free,omitempty"`
}

// DiskSessionsParams ask which of the core's files the owner's sessions
// used.
type DiskSessionsParams struct {
	// Since is from when on a use counts.
	Since time.Time `json:"since"`
	// Folders are the brain folders the files lie in. A node without them
	// is not on the core's machine, whose sessions count, and refuses.
	Folders []string `json:"folders"`
	// Names are the files' names (usedfiles.Word).
	Names []string `json:"names"`
}

// DiskSessionsResult are those of the names that a session used. What else
// the sessions hold stays on the node.
type DiskSessionsResult struct {
	Used []string `json:"used"`
}
