package httpapi

import "testing"

func TestCheckFileType(t *testing.T) {
	t.Parallel()
	html := []byte("<!DOCTYPE html><html><body>sign in</body></html>")
	for _, c := range []struct {
		name, claimed string
		data          []byte
		mismatch      bool
	}{
		{"a.pdf", "application/pdf", []byte("%PDF-1.7\n"), false},
		{"a.pdf", "application/pdf", html, true},
		{"scan", "application/pdf", []byte("PK\x03\x04"), true},
		{"a.docx", "application/octet-stream", []byte("PK\x03\x04rest"), false},
		{"a.docx", "", []byte("%PDF-"), true},
		{"a.doc", "", []byte("\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1"), false},
		{"a.png", "image/png", []byte("\x89PNG\r\n\x1a\n0000"), false},
		{"a.jpg", "image/jpeg", html, true},
		{"notes.txt", "text/plain", []byte("plain words"), false},
		{"notes.txt", "text/plain", html, true},
		{"page.html", "text/html", html, false},
	} {
		if _, got := checkFileType(c.name, c.claimed, c.data); got != c.mismatch {
			t.Errorf("%s (%s): mismatch %v, want %v", c.name, c.claimed, got, c.mismatch)
		}
	}
}
