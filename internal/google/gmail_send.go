package google

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strings"
)

// Attachments of a sent message. They are kept apart from gmail.go, whose
// reading side changes on its own.

// MailFile is a file attached to a draft. Data travels as base64 in the
// draft's JSON, from the machine the brain's CLI runs on.
type MailFile struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

// MaxMailAttachments is Gmail's limit on a message's attachments together.
const MaxMailAttachments = 25 << 20

// officeTypes are types mime.TypeByExtension does not know without the
// system's mime.types, which a container may lack.
var officeTypes = map[string]string{
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".doc":  "application/msword",
	".xls":  "application/vnd.ms-excel",
	".ppt":  "application/vnd.ms-powerpoint",
	".odt":  "application/vnd.oasis.opendocument.text",
	".ods":  "application/vnd.oasis.opendocument.spreadsheet",
	".zip":  "application/zip",
	".txt":  "text/plain; charset=utf-8",
	".csv":  "text/csv; charset=utf-8",
	".ics":  "text/calendar; charset=utf-8",
	".heic": "image/heic",
	".mp3":  "audio/mpeg",
	".mp4":  "video/mp4",
	".m4a":  "audio/mp4",
}

// AttachmentType is the MIME type of a file called name, from its
// extension, application/octet-stream when it is not known.
func AttachmentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if t, ok := officeTypes[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

// CheckAttachments refuses attachments Gmail would not take, before
// anything is sent or approved.
func CheckAttachments(files []MailFile) error {
	total := 0
	for _, f := range files {
		if strings.TrimSpace(f.Name) == "" {
			return errors.New("an attachment needs a file name")
		}
		total += len(f.Data)
	}
	if total > MaxMailAttachments {
		return fmt.Errorf("the attachments come to %.1f MB, and Gmail takes at most 25 MB per message: send fewer or smaller files, or share a link instead", float64(total)/(1<<20))
	}
	return nil
}

// writeMixed ends the headers buildMIME wrote with a multipart/mixed body:
// the text as UTF-8 quoted-printable, then each file in base64, its name
// RFC 2231-encoded when it is not plain ASCII.
func writeMixed(b *bytes.Buffer, d MailDraft) error {
	if err := CheckAttachments(d.Attachments); err != nil {
		return err
	}
	mw := multipart.NewWriter(b)
	fmt.Fprintf(b, "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=%q\r\n\r\n", mw.Boundary())
	text, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {"text/plain; charset=UTF-8"},
		"Content-Transfer-Encoding": {"quoted-printable"},
	})
	if err != nil {
		return err
	}
	qp := quotedprintable.NewWriter(text)
	body := strings.ReplaceAll(strings.ReplaceAll(d.Body, "\r\n", "\n"), "\n", "\r\n")
	if _, err := qp.Write([]byte(body)); err != nil {
		return err
	}
	if err := qp.Close(); err != nil {
		return err
	}
	for _, f := range d.Attachments {
		name := filepath.Base(f.Name)
		// FormatMediaType percent-encodes (RFC 2231) any name that is not
		// plain printable ASCII, a line break included.
		ct, _, _ := mime.ParseMediaType(AttachmentType(name))
		part, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {mime.FormatMediaType(ct, map[string]string{"name": name})},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": name})},
			"Content-Transfer-Encoding": {"base64"},
		})
		if err != nil {
			return err
		}
		enc := base64.StdEncoding.EncodeToString(f.Data)
		for len(enc) > 76 {
			io.WriteString(part, enc[:76]+"\r\n")
			enc = enc[76:]
		}
		io.WriteString(part, enc+"\r\n")
	}
	return mw.Close()
}

// uploadMail sends p through Gmail's upload endpoint, which takes a
// message of up to 35 MB, with the thread in its metadata part.
func (g *Auth) uploadMail(ctx context.Context, tok *Token, p *PreparedMail) (*MailSent, error) {
	if !HasGmail(tok.Scopes) {
		return nil, ErrNoGmail
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	meta := map[string]string{}
	if p.thread != "" {
		meta["threadId"] = p.thread
	}
	mj, _ := json.Marshal(meta)
	for _, part := range []struct {
		ct   string
		data []byte
	}{{"application/json; charset=UTF-8", mj}, {"message/rfc822", p.raw}} {
		w, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {part.ct}})
		if err != nil {
			return nil, err
		}
		w.Write(part.data)
	}
	mw.Close()
	u := g.options.Endpoints.APIBase + "/upload" + gmailAPI + "/messages/send?uploadType=multipart"
	req, err := http.NewRequestWithContext(ctx, "POST", u, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	req.Header.Set("Content-Type", "multipart/related; boundary="+mw.Boundary())
	resp, err := g.options.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach Gmail (%w); this is usually temporary, try again in a minute", err)
	}
	var sent struct{ ID, ThreadID string }
	if err := googleAnswer(resp, "Gmail", "Gmail", &sent); err != nil {
		return nil, err
	}
	return &MailSent{ID: sent.ID, ThreadID: sent.ThreadID}, nil
}
