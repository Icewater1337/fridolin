package toolcli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAttachArg(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	odd := filepath.Join(dir, "a=b.pdf")
	if err := os.WriteFile(odd, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ in, path, name string }{
		{"/x/Angebot.docx", "/x/Angebot.docx", "Angebot.docx"},
		{"/x/a1.docx=Angebot Müller.docx", "/x/a1.docx", "Angebot Müller.docx"},
		{odd, odd, "a=b.pdf"}, // exists as given: the = is part of the name
		{"/x/trailing=", "/x/trailing=", "trailing="},
	} {
		if p, n := attachArg(c.in); p != c.path || n != c.name {
			t.Errorf("attachArg(%q) = %q, %q", c.in, p, n)
		}
	}
}

// TestGmailSendAttach: each --attach reaches the bridge as a name and its
// bytes; without --attach the draft has no attachments field; a missing
// file or one over 25 MB stops before the bridge is asked.
func TestGmailSendAttach(t *testing.T) {
	t.Parallel()
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d map[string]any
		_ = json.NewDecoder(r.Body).Decode(&d)
		got = append(got, d)
		w.Write([]byte(`{"id":"s1"}`))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "tok")
	a, b, big := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.docx"), filepath.Join(dir, "big.bin")
	for f, data := range map[string]string{tokFile: "tok", a: "hallo", b: "PK"} {
		if err := os.WriteFile(f, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(big, make([]byte, 25<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"FRIDOLIN_API": srv.URL, "FRIDOLIN_BRAIN_TOKEN_FILE": tokFile}
	send := func(args ...string) (int, string) {
		code, out, errs := runTool(t, Gmail, dir, env, time.Now(), append([]string{"send", "--to", "x@example.com", "--body", "hi", "--approval-id", "a1"}, args...)...)
		return code, out + errs
	}
	if code, errs := send("--attach", a, "--attach", b+"=Angebot Müller.docx"); code != 0 {
		t.Fatal(errs)
	}
	if code, errs := send(); code != 0 {
		t.Fatal(errs)
	}
	if len(got) != 2 {
		t.Fatalf("%d calls", len(got))
	}
	atts, _ := got[0]["attachments"].([]any)
	if len(atts) != 2 {
		t.Fatalf("attachments %v", got[0])
	}
	// "aGFsbG8=" is base64 of hallo, "UEs=" of PK.
	if a0 := atts[0].(map[string]any); a0["name"] != "a.txt" || a0["data"] != "aGFsbG8=" {
		t.Errorf("first %v", a0)
	}
	if a1 := atts[1].(map[string]any); a1["name"] != "Angebot Müller.docx" || a1["data"] != "UEs=" {
		t.Errorf("second %v", a1)
	}
	if _, ok := got[1]["attachments"]; ok {
		t.Errorf("a send without --attach has attachments: %v", got[1])
	}
	if code, errs := send("--attach", filepath.Join(dir, "missing.pdf")); code == 0 || !strings.Contains(errs, "--attach") {
		t.Errorf("a missing file: %d %q", code, errs)
	}
	if code, errs := send("--attach", big); code == 0 || !strings.Contains(errs, "25 MB") {
		t.Errorf("too big: %d %q", code, errs)
	}
	if len(got) != 2 {
		t.Errorf("the bridge was asked for a draft that cannot go: %d calls", len(got))
	}
	_, _, help := runTool(t, Gmail, dir, env, time.Now(), "send", "-h")
	if !strings.Contains(help, "-attach") {
		t.Errorf("send -h does not document --attach: %q", help)
	}
}
