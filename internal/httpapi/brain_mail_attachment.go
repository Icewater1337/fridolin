package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	brainruntime "github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/google"
)

// MailFile is a mail attachment on its way into a brain's media inbox.
type MailFile struct {
	Message string // the message's id
	Name    string // the file's name as the mail has it
	SHA256  string
	Data    []byte
	// Meta is the provenance written beside the file.
	Meta []byte
}

// MailInbox saves mail attachments into a brain's media inbox.
type MailInbox interface {
	// Take saves f for brain, unless the same content of the same message
	// was taken before: then it answers the path it got then, and true.
	Take(brain string, f MailFile) (path string, taken bool, err error)
}

// MailAttachmentRequest is the body of POST
// /brain/gmail/messages/{id}/attachments: one of its fields says which.
type MailAttachmentRequest struct {
	AttachmentID string `json:"attachment_id"`
	Name         string `json:"name"`
	All          bool   `json:"all"`
}

// SavedAttachment is one file the call saved, or had saved before.
type SavedAttachment struct {
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	Size     int    `json:"size"`
	SHA256   string `json:"sha256"`
	Path     string `json:"path"`
	// DetectedType is what the first bytes say the file is.
	DetectedType string `json:"detected_type"`
	TypeMismatch bool   `json:"type_mismatch,omitempty"`
	Warning      string `json:"warning,omitempty"`
	// AlreadyTaken: saved by an earlier call, at Path; nothing new written.
	AlreadyTaken bool `json:"already_taken,omitempty"`
}

// SavedAttachments is the answer of POST /brain/gmail/messages/{id}/attachments.
type SavedAttachments struct {
	Message   string            `json:"message"`
	From      string            `json:"from"`
	Subject   string            `json:"subject"`
	Date      string            `json:"date"`
	Files     []SavedAttachment `json:"files"`
	Untrusted bool              `json:"untrusted"`
	Notice    string            `json:"notice"`
}

var gmailIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// brainMailAttachment answers POST /brain/gmail/messages/{id}/attachments:
// it saves attachments into the brain's own media inbox. That writes nothing
// outside the bridge, so a run whose risk level is read may do it, as it
// may get the message.
func (a *BrainAPI) brainMailAttachment(w http.ResponseWriter, r *http.Request, br *brainruntime.Brain) {
	a.mailCall(func(ctx context.Context, r *http.Request, token func() (*google.Token, error)) (any, error) {
		return a.saveMailAttachments(ctx, r, br.ID(), token)
	})(w, r, br)
}

func (a *BrainAPI) saveMailAttachments(ctx context.Context, r *http.Request, brain string, token func() (*google.Token, error)) (any, error) {
	id := r.PathValue("id")
	if !gmailIDPattern.MatchString(id) {
		return nil, badCall("%q is not a Gmail message id", id)
	}
	var req MailAttachmentRequest
	if err := decodeSingleJSON(r.Body, &req); err != nil {
		return nil, badCall("the request is not valid JSON: %v", google.DecodeError(err))
	}
	if n := btoi(req.AttachmentID != "") + btoi(req.Name != "") + btoi(req.All); n != 1 {
		return nil, badCall("say which attachment: an attachment id, a file name, or all")
	}
	if a.MailInbox == nil {
		return nil, &callError{status: http.StatusServiceUnavailable, msg: "this bridge has no media inbox to save attachments into"}
	}
	tok, err := mailToken(token)
	if err != nil {
		return nil, err
	}
	m, err := a.Google().GetMail(ctx, tok, id)
	if err != nil {
		return nil, err
	}
	picked, err := pickAttachments(m.Attachments, req)
	if err != nil {
		return nil, err
	}
	out := SavedAttachments{Message: id, From: m.From, Subject: m.Subject, Date: m.Date, Files: []SavedAttachment{},
		Untrusted: true, Notice: google.UntrustedNotice}
	for _, att := range picked {
		data, err := a.Google().MailAttachmentData(ctx, tok, id, att)
		if err != nil {
			if errors.Is(err, google.ErrAttachmentTooLarge) {
				return nil, &callError{status: http.StatusRequestEntityTooLarge, msg: att.Filename + ": " + err.Error()}
			}
			return nil, err
		}
		if att.Filename == "" {
			att = nameBySize(m.Attachments, att, len(data))
		}
		sum := sha256.Sum256(data)
		s := SavedAttachment{Filename: att.Filename, MimeType: att.MimeType, Size: len(data), SHA256: hex.EncodeToString(sum[:])}
		s.DetectedType, s.TypeMismatch = checkFileType(att.Filename, att.MimeType, data)
		if s.TypeMismatch {
			s.Warning = "the file's first bytes say " + s.DetectedType + ", not what its name and type claim: do not file it as one; tell the owner"
		}
		meta, _ := json.MarshalIndent(map[string]any{
			"source": "gmail", "message": id, "from": m.From, "subject": m.Subject, "date": m.Date,
			"filename": att.Filename, "mime_type": att.MimeType, "sha256": s.SHA256,
			"detected_type": s.DetectedType, "type_mismatch": s.TypeMismatch,
			"untrusted": true, "notice": google.UntrustedNotice,
		}, "", "  ")
		s.Path, s.AlreadyTaken, err = a.MailInbox.Take(brain, MailFile{Message: id, Name: att.Filename, SHA256: s.SHA256, Data: data, Meta: meta})
		if err != nil {
			return nil, err
		}
		out.Files = append(out.Files, s)
	}
	return out, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// pickAttachments is what req names among atts. An attachment id that is not
// among them still goes to Gmail: it issues new ids each time a message is
// read, so the id an earlier `gmail get` printed is not this read's, yet
// still valid.
func pickAttachments(atts []google.MailAttachment, req MailAttachmentRequest) ([]google.MailAttachment, error) {
	if len(atts) == 0 {
		return nil, &callError{status: http.StatusNotFound, msg: "the message has no attachments"}
	}
	switch {
	case req.All:
		return atts, nil
	case req.AttachmentID != "":
		for _, att := range atts {
			if att.AttachmentID == req.AttachmentID {
				return []google.MailAttachment{att}, nil
			}
		}
		return []google.MailAttachment{{AttachmentID: req.AttachmentID}}, nil
	}
	var named []google.MailAttachment
	for _, att := range atts {
		if strings.EqualFold(att.Filename, req.Name) {
			named = append(named, att)
		}
	}
	if len(named) == 0 {
		names := make([]string, len(atts))
		for i, att := range atts {
			names[i] = att.Filename
		}
		return nil, &callError{status: http.StatusNotFound, msg: "no attachment named " + req.Name + "; the message has: " + strings.Join(names, ", ")}
	}
	return named, nil
}

// nameBySize names a file fetched by an id of an earlier read after the one
// attachment of its size, else "attachment".
func nameBySize(atts []google.MailAttachment, att google.MailAttachment, size int) google.MailAttachment {
	i := slices.IndexFunc(atts, func(x google.MailAttachment) bool { return x.Size == size })
	if i >= 0 && !slices.ContainsFunc(atts[i+1:], func(x google.MailAttachment) bool { return x.Size == size }) {
		att.Filename, att.MimeType = atts[i].Filename, atts[i].MimeType
	} else {
		att.Filename = "attachment"
	}
	return att
}

// checkFileType is what the first bytes of data say it is, and whether that
// contradicts its name or claimed type: a "PDF" that is an HTML page.
func checkFileType(name, claimed string, data []byte) (detected string, mismatch bool) {
	detected = http.DetectContentType(data)
	if semi := strings.IndexByte(detected, ';'); semi >= 0 {
		detected = detected[:semi]
	}
	claimed = strings.ToLower(claimed)
	switch ext := strings.ToLower(filepath.Ext(name)); {
	case ext == ".pdf" || claimed == "application/pdf":
		return detected, !bytes.HasPrefix(data, []byte("%PDF-"))
	case slices.Contains([]string{".docx", ".xlsx", ".pptx", ".odt", ".ods", ".odp", ".zip", ".epub"}, ext):
		return detected, !bytes.HasPrefix(data, []byte("PK\x03\x04"))
	case slices.Contains([]string{".doc", ".xls", ".ppt", ".msg"}, ext):
		return detected, !bytes.HasPrefix(data, []byte("\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1"))
	case slices.Contains([]string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp"}, ext) || strings.HasPrefix(claimed, "image/"):
		return detected, !strings.HasPrefix(detected, "image/")
	case ext == ".html" || ext == ".htm" || claimed == "text/html":
		return detected, false
	default:
		// Anything else may be what it likes, but not a web page in disguise.
		return detected, detected == "text/html"
	}
}
