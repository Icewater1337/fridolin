package google

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"
)

// mixedParts parses raw as a multipart/mixed message.
func mixedParts(t *testing.T, raw []byte) []*multipart.Part {
	t.Helper()
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" {
		t.Fatalf("Content-Type %q %v", m.Header.Get("Content-Type"), err)
	}
	r := multipart.NewReader(m.Body, params["boundary"])
	var parts []*multipart.Part
	for {
		p, err := r.NextRawPart()
		if err == io.EOF {
			return parts
		}
		if err != nil {
			t.Fatal(err)
		}
		// Read now: the next NextRawPart discards what is left.
		data, _ := io.ReadAll(p)
		p.Header.Set("X-Test-Body", string(data))
		parts = append(parts, p)
	}
}

func TestBuildMIMEAttachments(t *testing.T) {
	t.Parallel()
	doc := bytes.Repeat([]byte{0, 1, 2, 0xff}, 100)
	raw, n, err := buildMIME(MailDraft{To: []string{"a@example.com"}, Subject: "Angebot", Body: "Schöne Grüße\nAnbei.",
		Attachments: []MailFile{{Name: "Angebot Müller.docx", Data: doc}, {Name: "my notes.pdf", Data: []byte("%PDF")}, {Name: "x.unknownext", Data: []byte("?")}}}, threading{})
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	parts := mixedParts(t, raw)
	if len(parts) != 4 {
		t.Fatalf("%d parts", len(parts))
	}
	if ct := parts[0].Header.Get("Content-Type"); ct != "text/plain; charset=UTF-8" {
		t.Fatalf("text part %q", ct)
	}
	text, _ := io.ReadAll(quotedprintable.NewReader(strings.NewReader(parts[0].Header.Get("X-Test-Body"))))
	if string(text) != "Schöne Grüße\r\nAnbei." {
		t.Fatalf("text %q", text)
	}
	for i, want := range []struct{ name, ct string }{
		{"Angebot Müller.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"my notes.pdf", "application/pdf"},
		{"x.unknownext", "application/octet-stream"},
	} {
		p := parts[i+1]
		disp, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
		if err != nil || disp != "attachment" || params["filename"] != want.name {
			t.Fatalf("part %d disposition %q → %q %v %v", i, p.Header.Get("Content-Disposition"), disp, params, err)
		}
		if ct, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type")); ct != want.ct {
			t.Fatalf("part %d type %q", i, ct)
		}
		if p.Header.Get("Content-Transfer-Encoding") != "base64" {
			t.Fatalf("part %d not base64", i)
		}
	}
	if d := parts[1].Header.Get("Content-Disposition"); !strings.Contains(d, "filename*=utf-8''Angebot%20M%C3%BCller.docx") {
		t.Fatalf("umlaut name not RFC 2231: %q", d)
	}
	b64 := parts[1].Header.Get("X-Test-Body")
	for _, line := range strings.Split(strings.TrimSpace(b64), "\r\n") {
		if len(line) > 76 {
			t.Fatalf("base64 line of %d", len(line))
		}
	}
	got, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(b64, "\r\n", ""))
	if err != nil || !bytes.Equal(got, doc) {
		t.Fatalf("attachment bytes differ: %v", err)
	}
	for _, c := range raw {
		if c > 127 {
			t.Fatal("message is not 7-bit")
		}
	}
}

func TestBuildMIMEAttachmentLimits(t *testing.T) {
	t.Parallel()
	big := MailDraft{To: []string{"a@example.com"}, Attachments: []MailFile{{Name: "a.bin", Data: make([]byte, MaxMailAttachments/2+1)}, {Name: "b.bin", Data: make([]byte, MaxMailAttachments/2)}}}
	if _, _, err := buildMIME(big, threading{}); err == nil || !strings.Contains(err.Error(), "25 MB") {
		t.Fatalf("over 25 MB: %v", err)
	}
	if _, _, err := buildMIME(MailDraft{To: []string{"a@example.com"}, Attachments: []MailFile{{Name: " "}}}, threading{}); err == nil {
		t.Fatal("an attachment without a name was accepted")
	}
	// A line break in a name cannot start a header of its own.
	raw, _, err := buildMIME(MailDraft{To: []string{"a@example.com"}, Attachments: []MailFile{{Name: "a\r\nBcc: evil@example.com", Data: []byte("x")}}}, threading{})
	if err != nil || bytes.Contains(raw, []byte("\r\nBcc:")) {
		t.Fatalf("%v\n%s", err, raw)
	}
}

func TestSendMailWithAttachmentUploads(t *testing.T) {
	t.Parallel()
	var meta map[string]string
	var msg []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages/orig":
			fmt.Fprint(w, `{"id":"orig","threadId":"T1","payload":{"headers":[{"name":"From","value":"joerg@example.com"},{"name":"Subject","value":"Termin"},{"name":"Message-ID","value":"<o@example.com>"}]}}`)
		case r.URL.Path == "/upload/gmail/v1/users/me/messages/send" && r.URL.Query().Get("uploadType") == "multipart" && r.Header.Get("Authorization") == "Bearer x":
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			mr := multipart.NewReader(r.Body, params["boundary"])
			p, _ := mr.NextPart()
			_ = json.NewDecoder(p).Decode(&meta)
			p, _ = mr.NextPart()
			if p.Header.Get("Content-Type") == "message/rfc822" {
				msg, _ = io.ReadAll(p)
			}
			fmt.Fprint(w, `{"id":"new","threadId":"T1"}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"message":"not faked"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	g := New(googleTestOptions(Options{CredsDir: t.TempDir, ClientPath: t.TempDir() + "/c.json"}, srv))
	tok := &Token{Token: "x", Scopes: []string{GmailScope}}
	p, err := g.PrepareMail(t.Context(), tok, MailDraft{Body: "anbei", ReplyTo: "orig", Attachments: []MailFile{{Name: "a.txt", Data: []byte("hallo")}}})
	if err != nil {
		t.Fatal(err)
	}
	sent, err := g.SendMail(t.Context(), tok, p)
	if err != nil || sent.ID != "new" {
		t.Fatal(sent, err)
	}
	if meta["threadId"] != "T1" {
		t.Fatalf("metadata %v", meta)
	}
	if parts := mixedParts(t, msg); len(parts) != 2 {
		t.Fatalf("%d parts", len(parts))
	}
}
