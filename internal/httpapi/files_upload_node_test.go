package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/files"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// memNode is a node's folder in memory; its write number failAt (from 1)
// fails as if the node went offline.
type memNode struct {
	files  map[string][]byte
	writes int
	failAt int
}

func (m *memNode) List(_ context.Context, _, dir string) ([]files.Entry, error) {
	var out []files.Entry
	for p, b := range m.files {
		if path.Dir(p) == dir {
			out = append(out, files.Entry{Name: path.Base(p), Size: int64(len(b))})
		}
	}
	return out, nil
}

func (m *memNode) Read(_ context.Context, _, file string, _ int64) ([]byte, int64, bool, error) {
	b, ok := m.files[file]
	if !ok {
		return nil, 0, false, nodeproto.Errorf(nodeproto.CodeNotFound, "no such file")
	}
	return b, int64(len(b)), false, nil
}

func (m *memNode) Write(_ context.Context, _, file string, data []byte) error {
	m.writes++
	if m.writes == m.failAt {
		return errNodeOffline
	}
	m.files[file] = data
	return nil
}

// TestAFailedNodeFolderUploadWritesNothing: an upload to a node's folder
// is checked whole before the first file goes to the node, which has no
// delete; a node lost midway leaves what landed audited and named.
func TestAFailedNodeFolderUploadWritesNothing(t *testing.T) {
	t.Parallel()
	root := files.NodeRoot("n", "N", 0, "/data", true, true)
	s := files.Scope{Nodes: true, Write: true, By: "dashboard"}
	post := func(t *testing.T, n *memNode, ct string, body io.Reader) (*httptest.ResponseRecorder, []FileAudit) {
		t.Helper()
		var audits []FileAudit
		a := &FilesAPI{Roots: func() []files.Root { return []files.Root{root} }, Nodes: n, Audit: func(f FileAudit) { audits = append(audits, f) }}
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/files/upload?root="+root.ID+"&path=docs", body)
		r.Header.Set("Content-Type", ct)
		a.upload(w, r, s)
		return w, audits
	}
	refused := func(t *testing.T, n *memNode, ct string, body io.Reader) {
		t.Helper()
		w, audits := post(t, n, ct, body)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("upload: %d %s", w.Code, w.Body.String())
		}
		if n.writes != 0 || len(n.files) != 0 {
			t.Errorf("written to the node: %d writes, %v", n.writes, n.files)
		}
		if len(audits) != 1 || audits[0].Action != "upload" || audits[0].Path != "docs" || !strings.HasPrefix(audits[0].Outcome, "refused") {
			t.Errorf("audited %+v", audits)
		}
	}
	parts := func(names ...string) (*multipart.Writer, *bytes.Buffer) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for _, name := range names {
			fw, err := mw.CreateFormFile("file", name)
			if err != nil {
				t.Fatal(err)
			}
			fw.Write([]byte(name))
		}
		return mw, &body
	}

	t.Run("the third over the limit", func(t *testing.T) {
		t.Parallel()
		mw, head := parts("one.txt", "two.txt")
		if _, err := mw.CreateFormFile("file", "big.bin"); err != nil {
			t.Fatal(err)
		}
		tail := "\r\n--" + mw.Boundary() + "--\r\n"
		refused(t, &memNode{files: map[string][]byte{}}, mw.FormDataContentType(),
			io.MultiReader(head, io.LimitReader(zeros{}, maxNodeFileOpen+1), strings.NewReader(tail)))
	})

	t.Run("too many files", func(t *testing.T) {
		t.Parallel()
		names := make([]string, maxUploadN+1)
		for i := range names {
			names[i] = fmt.Sprintf("f%d.txt", i)
		}
		mw, body := parts(names...)
		mw.Close()
		refused(t, &memNode{files: map[string][]byte{}}, mw.FormDataContentType(), body)
	})

	t.Run("the node goes away on the second", func(t *testing.T) {
		t.Parallel()
		n := &memNode{files: map[string][]byte{}, failAt: 2}
		mw, body := parts("one.txt", "two.txt", "three.txt")
		mw.Close()
		w, audits := post(t, n, mw.FormDataContentType(), body)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "docs/one.txt") {
			t.Fatalf("upload: %d %s", w.Code, w.Body.String())
		}
		if len(n.files) != 1 || string(n.files["/data/docs/one.txt"]) != "one.txt" {
			t.Errorf("on the node: %v", n.files)
		}
		if len(audits) != 2 || audits[0].Path != "docs/one.txt" || !strings.HasPrefix(audits[0].Outcome, "ok") ||
			audits[1].Path != "docs" || !strings.Contains(audits[1].Outcome, "docs/one.txt") {
			t.Errorf("audited %+v", audits)
		}
	})

	t.Run("all written", func(t *testing.T) {
		t.Parallel()
		n := &memNode{files: map[string][]byte{"/data/docs/one.txt": []byte("old")}}
		mw, body := parts("one.txt", "two.txt")
		mw.Close()
		w, audits := post(t, n, mw.FormDataContentType(), body)
		if w.Code != http.StatusOK || len(audits) != 2 {
			t.Fatalf("upload: %d %s %+v", w.Code, w.Body.String(), audits)
		}
		if string(n.files["/data/docs/one.txt"]) != "old" || string(n.files["/data/docs/one (2).txt"]) != "one.txt" || string(n.files["/data/docs/two.txt"]) != "two.txt" {
			t.Errorf("on the node: %v", n.files)
		}
	})
}
