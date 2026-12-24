package media

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// A download that fails partway, as an upload cut off by its read
// deadline does, leaves no temp file in the folder.
func TestSaveFailedDownloadLeavesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cut := errors.New("i/o timeout")
	_, err := Inbox{Dir: dir}.Save(context.Background(), "attachment", "a.m4a", 0, 1<<20, func(_ context.Context, f File) error {
		if _, err := io.Copy(f, strings.NewReader("partial")); err != nil {
			return err
		}
		return cut
	})
	if !errors.Is(err, cut) {
		t.Fatalf("err = %v, want the download's", err)
	}
	if names := mediaDirNames(t, dir); len(names) != 0 {
		t.Fatalf("left behind: %v", names)
	}
}
