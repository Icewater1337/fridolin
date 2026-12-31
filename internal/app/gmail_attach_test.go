package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/google"
	"github.com/Icewater1337/fridolin/internal/toolcli"
)

// TestGmailSendWithAttachments: files from the CLI's machine reach Gmail
// through the bridge, over its upload endpoint, still only with an
// approval, and the audit line names them.
func TestGmailSendWithAttachments(t *testing.T) {
	t.Parallel()
	f := newFakeGmail(t)
	tb, url, token := gmailBrain(t, f, (*google.Auth).GmailTokenPath, []string{google.GmailScope})
	approved(t, tb, "a", "a1")
	file := filepath.Join(t.TempDir(), "a1.docx")
	if err := os.WriteFile(file, []byte("PK\x03\x04"), 0o600); err != nil {
		t.Fatal(err)
	}
	send := []string{"send", "--to", "a@example.com", "--body", "Grüße", "--attach", file + "=Angebot Müller.docx"}
	if _, doc := brainTool(t, toolcli.Gmail, url, token, send...); !strings.Contains(doc["error"].(string), "attachments") {
		t.Fatalf("without an approval: %v", doc)
	}
	if strings.Contains(f.calls(), "send") {
		t.Fatalf("Gmail got %s before the approval", f.calls())
	}
	if _, doc := brainTool(t, toolcli.Gmail, url, token, append(send, "--approval-id", "a1")...); doc["id"] != "sent1" {
		t.Fatalf("approved: %v", doc)
	}
	if !strings.Contains(f.calls(), "POST /upload/gmail/v1/users/me/messages/send") {
		t.Fatalf("Gmail got %s", f.calls())
	}
	lines, err := audit.Read(tb.audit.Dir, audit.Filter{Kind: audit.MailWrite})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		if l.ID == "sent1" && l.Detail == "send to 1 with Angebot Müller.docx" {
			return
		}
	}
	t.Fatalf("no audit line names the attachment: %+v", lines)
}
