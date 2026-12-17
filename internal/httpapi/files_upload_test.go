package httpapi

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Icewater1337/fridolin/internal/files"
)

// zeros reads as an endless run of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// TestAFailedFolderUploadLeavesNothingBehind: an upload to a folder that
// fails on a later file removes the files it wrote before, and only those.
func TestAFailedFolderUploadLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "a.txt"), []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	git("add", "-A")
	git("-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "start")

	root := files.Root{ID: "brain:main", Kind: files.KindBrain, Brain: "main", Path: dir, Writable: true}
	s := files.Scope{Private: true, All: true, Write: true, By: "dashboard"}
	var audits []FileAudit
	a := &FilesAPI{Roots: func() []files.Root { return []files.Root{root} }, Audit: func(f FileAudit) { audits = append(audits, f) }}
	post := func(t *testing.T, ct string, body io.Reader) {
		t.Helper()
		audits = nil
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/files/upload?root=brain:main&path=docs", body)
		r.Header.Set("Content-Type", ct)
		a.upload(w, r, s)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("upload: %d %s", w.Code, w.Body.String())
		}
		if len(audits) != 1 || audits[0].Action != "upload" || audits[0].Path != "docs" {
			t.Errorf("audited %+v", audits)
		}
		if st := git("status", "--porcelain", "--untracked-files=all"); st != "" {
			t.Errorf("not clean: %s", st)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "docs", "a.txt")); string(got) != "mine\n" {
			t.Errorf("the file there before became %q", got)
		}
	}

	t.Run("the third over the limit", func(t *testing.T) {
		var head bytes.Buffer
		mw := multipart.NewWriter(&head)
		for _, name := range []string{"one.txt", "two.txt", "big.bin"} {
			fw, err := mw.CreateFormFile("file", name)
			if err != nil {
				t.Fatal(err)
			}
			if name != "big.bin" {
				fw.Write([]byte(name))
			}
		}
		tail := "\r\n--" + mw.Boundary() + "--\r\n"
		// The big part's bytes stream from zeros, never held in memory.
		post(t, mw.FormDataContentType(), io.MultiReader(&head, io.LimitReader(zeros{}, maxUploadFile+1), bytes.NewBufferString(tail)))
	})

	t.Run("a name taken, then too many files", func(t *testing.T) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for i := range maxUploadN + 1 {
			name := fmt.Sprintf("f%d.txt", i)
			if i == 0 {
				name = "a.txt" // lands as "a (2).txt"
			}
			fw, err := mw.CreateFormFile("file", name)
			if err != nil {
				t.Fatal(err)
			}
			fw.Write([]byte("theirs\n"))
		}
		mw.Close()
		post(t, mw.FormDataContentType(), &body)
	})
}
