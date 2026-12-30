package outbound

import (
	"fmt"
	"strings"
)

// The parts of the disk watch's messages (docs/DISK.md): lines of a
// DiskAlert, and what the approval for a build folder says.

// DiskCleanNote says in a disk's alert what a cleanup before it did:
// deleted what it took ("" for nothing), or in a dry run would delete.
func DiskCleanNote(deleted string, dry bool) string {
	switch {
	case dry && deleted == "":
		return "There is nothing I could clean up."
	case dry:
		return "I could delete " + deleted + " of caches and leftovers, but disk.dry_run is on, so I deleted nothing."
	case deleted == "":
		return "I found no more caches or leftovers to delete."
	}
	return "I deleted " + deleted + " of caches and leftovers first; that was not enough."
}

// DiskCleanRefused says in a disk's alert why nothing was cleaned up.
func DiskCleanRefused(why string) string { return "I could not clean up there: " + why }

// DiskFolderInUse names a large build folder that cannot go now.
func DiskFolderInUse(path, size string) string {
	return "The build folder " + path + " takes " + size + "; a program is using it, so I leave it alone."
}

// DiskAsked says in a disk's alert that n questions follow.
func DiskAsked(n int) string {
	if n == 1 {
		return "One large build folder could go: I ask you about it."
	}
	return fmt.Sprintf("%d large build folders could go: I ask you about each.", n)
}

// DiskFolderQuestion is the action of the approval that asks for a build
// folder: path on the machine name takes size and last changed ago.
func DiskFolderQuestion(path, name, size, ago string) string {
	return "Delete the build folder " + path + " on " + name + " (" + size + ", last changed " + ago + " ago)"
}

// DiskFolderDetails say what the folder is; keys are files in it that
// look like keys.
func DiskFolderDetails(repo string, keys []string) string {
	text := "It is build output: git ignores it in " + repo + " and tracks no file in it. Building again makes it anew."
	if len(keys) > 0 {
		text += "\n\nIt holds files that look like keys, which building may make differently: " + strings.Join(keys, ", ") + "."
	}
	return text
}

// MovedFile is a line of MovedNote.
type MovedFile struct{ Path, Size, Changed string }

// MovedNote is the list of a brain folder's files that are in the cloud
// alone, which lies in the folder itself.
func MovedNote(files []MovedFile) string {
	var sb strings.Builder
	sb.WriteString("# Files in the cloud\n\n" +
		"Fridolin moved these files off this disk to make room, because nobody had used them for two months. " +
		"Nothing is lost: each has two encrypted copies, in Backblaze B2 and on Google Drive.\n\n" +
		"To have one back in its place, ask Fridolin for it, or run `fridolin vault get` with its full path. " +
		"Fridolin keeps this list up to date; the file goes away once all are back.\n\n" +
		"| File | Size | Last changed |\n| --- | --- | --- |\n")
	for _, f := range files {
		sb.WriteString("| " + strings.ReplaceAll(f.Path, "|", "\\|") + " | " + f.Size + " | " + f.Changed + " |\n")
	}
	return sb.String()
}
