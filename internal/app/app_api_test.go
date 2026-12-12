package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/store"
)

func appChatOf(t *testing.T, h *harness) httpapi.AppChat {
	t.Helper()
	w := h.Do("GET", "/api/app/chat", nil)
	if w.Code != 200 {
		t.Fatalf("GET /api/app/chat: %d %s", w.Code, w.Body.String())
	}
	var c httpapi.AppChat
	if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func hasLine(c httpapi.AppChat, who, substr string) bool {
	for _, l := range c.Lines {
		if l.Who == who && strings.Contains(l.Text, substr) {
			return true
		}
	}
	return false
}

func hasVoice(c httpapi.AppChat) bool {
	for _, l := range c.Lines {
		if l.Who == "owner" && len(l.Files) == 1 && l.Files[0].Voice {
			return true
		}
	}
	return false
}

// What the owner writes in the app is their WhatsApp DM: the DM brain
// answers in that chat, and the app shows both lines from its history,
// the brain's with its Markdown as a tree.
func TestAppChatIsTheOwnersDM(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	if w := h.Do("POST", "/api/app/chat", map[string]string{"text": "hello from the app"}); w.Code != 202 {
		t.Fatalf("POST /api/app/chat: %d %s", w.Code, w.Body.String())
	}
	h.WaitSent(harnessDM, "hello from the app")
	var c httpapi.AppChat
	h.WaitFor("both lines in the app's chat", func() bool {
		c = appChatOf(t, h)
		return hasLine(c, "owner", "hello from the app") && hasLine(c, "brain", "hello from the app")
	})
	if c.Brain == "" {
		t.Error("the chat names no brain")
	}
	for _, l := range c.Lines {
		if l.Who == "brain" && len(l.Doc) == 0 {
			t.Errorf("the brain's line has no Markdown tree: %+v", l)
		}
	}
	if w := h.Do("POST", "/api/app/chat", map[string]string{"text": "  "}); w.Code != 422 {
		t.Errorf("an empty message: %d, want 422", w.Code)
	}
}

// A recording goes in as a voice note in the owner's DM: the brain gets
// the file, and the app shows a mark instead of its path.
func TestAppVoiceIsAVoiceNote(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	if w := h.DoRaw("POST", "/api/app/voice", "audio/webm;codecs=opus", []byte("not really opus")); w.Code != 202 {
		t.Fatalf("POST /api/app/voice: %d %s", w.Code, w.Body.String())
	}
	h.WaitFor("the voice note in the app's chat", func() bool { return hasVoice(appChatOf(t, h)) })
	if w := h.DoRaw("POST", "/api/app/voice", "text/plain", []byte("x")); w.Code != 415 {
		t.Errorf("a text body: %d, want 415", w.Code)
	}
	if w := h.DoRaw("POST", "/api/app/voice", "audio/x-unknown", []byte("x")); w.Code != 422 {
		t.Errorf("an unknown recording: %d, want 422", w.Code)
	}
	if w := h.DoRaw("POST", "/api/app/voice", "audio/webm", make([]byte, 16<<20+1)); w.Code != 413 {
		t.Errorf("a recording over 16 MiB: %d %s, want 413", w.Code, w.Body.String())
	}
}

// attachForm is a POST /api/app/attach body: a caption and files, by the
// name the sender gives them (raw, to try names a browser would not send),
// in the order of their names.
func attachForm(t *testing.T, text string, files map[string]string) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if text != "" {
		_ = mw.WriteField("text", text)
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		data := files[name]
		hdr := textproto.MIMEHeader{}
		hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, name))
		w, err := mw.CreatePart(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(data))
	}
	_ = mw.Close()
	return mw.FormDataContentType(), buf.Bytes()
}

// A picture sent from the app lands in the incoming folder like WhatsApp
// media, reaches the DM as a message with files, shows as an image, and
// the chat can fetch it back; a name that tries to leave the folder is
// cut to its base.
func TestAppAttachIsWhatsAppMedia(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"max_media_mb": 1}`)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	ct, body := attachForm(t, "my screenshot", map[string]string{"../../etc/shot.png": "png bytes"})
	if w := h.DoRaw("POST", "/api/app/attach", ct, body); w.Code != 202 {
		t.Fatalf("POST /api/app/attach: %d %s", w.Code, w.Body.String())
	}
	var c httpapi.AppChat
	h.WaitFor("the picture in the app's chat", func() bool {
		c = appChatOf(t, h)
		for _, l := range c.Lines {
			if l.Who == "owner" && len(l.Files) == 1 && l.Files[0].Image {
				return true
			}
		}
		return false
	})
	// Under the brain's inbox once it took the message, never above the media folder.
	if got, err := os.ReadFile(filepath.Join(h.b.cfgs.Get().MediaDir, "main", "shot.png")); err != nil || string(got) != "png bytes" {
		t.Fatalf("the saved file: %q, %v", got, err)
	}
	w := h.Do("GET", "/api/app/media/shot.png", nil)
	if w.Code != 200 || w.Body.String() != "png bytes" || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("GET media: %d %q %s", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
	// Another file is a download, never shown inline.
	ct, body = attachForm(t, "", map[string]string{"page.html": "<script>1</script>"})
	if w := h.DoRaw("POST", "/api/app/attach", ct, body); w.Code != 202 {
		t.Fatalf("a file without caption: %d %s", w.Code, w.Body.String())
	}
	w = h.Do("GET", "/api/app/media/page.html", nil)
	if w.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Errorf("an HTML file is served as %q, %q", w.Header().Get("Content-Type"), w.Header().Get("Content-Disposition"))
	}
	for _, name := range []string{"..%2Fconfig.json", "%2e%2e%2f%2e%2e%2fconfig.json", ".download-x", "missing.png"} {
		if w := h.Do("GET", "/api/app/media/"+name, nil); w.Code != 404 && w.Code != 400 {
			t.Errorf("GET media %q: %d, want 404", name, w.Code)
		}
	}
}

// The limits are the server's: a file over max_media_mb, too many files,
// and nothing at all are refused, a refused message leaves none of its
// files in the incoming folder, and the endpoint wants the same sign-in
// and header as the chat.
func TestAppAttachRefusals(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"max_media_mb": 1}`)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	incoming := func() int {
		entries, _ := os.ReadDir(filepath.Join(h.b.cfgs.Get().MediaDir, ".incoming"))
		return len(entries)
	}
	// a.txt is saved before big.bin is refused.
	ct, body := attachForm(t, "big", map[string]string{"a.txt": "x", "big.bin": strings.Repeat("x", 1<<20+1)})
	if w := h.DoRaw("POST", "/api/app/attach", ct, body); w.Code != 413 {
		t.Errorf("a file over max_media_mb: %d %s, want 413", w.Code, w.Body.String())
	}
	if n := incoming(); n != 0 {
		t.Errorf("a message with a file over the limit left %d files behind", n)
	}
	many := map[string]string{}
	for i := range 11 {
		many[fmt.Sprintf("f%02d.txt", i)] = "x"
	}
	ct, body = attachForm(t, "", many)
	if w := h.DoRaw("POST", "/api/app/attach", ct, body); w.Code != 422 {
		t.Errorf("11 files: %d, want 422", w.Code)
	}
	if n := incoming(); n != 0 {
		t.Errorf("11 files left %d files behind", n)
	}
	ct, body = attachForm(t, "", nil)
	if w := h.DoRaw("POST", "/api/app/attach", ct, body); w.Code != 422 {
		t.Errorf("an empty message: %d, want 422", w.Code)
	}
	if w := h.DoRaw("POST", "/api/app/attach", "application/json", []byte("{}")); w.Code != 400 && w.Code != 415 {
		t.Errorf("JSON to attach: %d, want 400 or 415", w.Code)
	}
	ct, body = attachForm(t, "hi", map[string]string{"a.txt": "x"})
	for name, mutate := range map[string]func(*http.Request){
		"no token":  func(r *http.Request) { r.Header.Del("X-Bridge-Token") },
		"bad token": func(r *http.Request) { r.Header.Set("X-Bridge-Token", "wrong") },
	} {
		r := httptest.NewRequest("POST", "http://"+h.listen+"/api/app/attach", bytes.NewReader(body))
		r.Header.Set("Content-Type", ct)
		r.Header.Set("X-Bridge-Dashboard", "1")
		r.Header.Set("X-Bridge-Token", h.token())
		mutate(r)
		w := httptest.NewRecorder()
		h.h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Errorf("%s: %d, want 401", name, w.Code)
		}
	}
	r := httptest.NewRequest("POST", "http://"+h.listen+"/api/app/attach", bytes.NewReader(body))
	r.Header.Set("Content-Type", ct)
	r.Header.Set("X-Bridge-Token", h.token())
	w := httptest.NewRecorder()
	h.h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("without the dashboard header: %d, want 403", w.Code)
	}
	if w := h.Do("GET", "/api/app/media/a.txt", nil, func(r *http.Request) { r.Header.Del("X-Bridge-Token") }); w.Code != 401 {
		t.Errorf("media without a token: %d, want 401", w.Code)
	}
}

// A question a scheduled agent asks is in the Questions tab, not in the
// chat; one asked in the owner's DM is in the chat. An answer settles it
// once, and an approval takes only approve or deny.
func TestAppQuestionsAreTheRunsAsks(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	ctx := context.Background()
	now := time.Now()
	for _, a := range []store.Approval{
		{ID: "qrun", Kind: questionKind, Brain: "main", Notify: "main", Thread: "schedule:fix-bugs", Chat: harnessDM, Action: "Which repo first?", Options: []string{"api", "web"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
		{ID: "arun", Kind: approvalKind, Brain: "main", Notify: "main", Thread: "schedule:fix-bugs", Chat: harnessDM, Action: "Close issue 4", Risk: "irreversible", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
		{ID: "qdm", Kind: questionKind, Brain: "main", Notify: "main", Thread: harnessDM, Chat: harnessDM, Action: "Tea or coffee?", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	} {
		if err := h.b.store.AddApproval(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	questions := func() httpapi.AppQuestions {
		w := h.Do("GET", "/api/app/questions", nil)
		var q httpapi.AppQuestions
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &q) != nil {
			t.Fatalf("GET /api/app/questions: %d %s", w.Code, w.Body.String())
		}
		return q
	}
	q := questions()
	ids := map[string]httpapi.AppQuestion{}
	for _, o := range q.Open {
		ids[o.ID] = o
	}
	if len(q.Open) != 2 || ids["qrun"].Source != "scheduled agent fix-bugs" || len(ids["qrun"].Options) != 2 || ids["arun"].Kind != approvalKind {
		t.Errorf("open questions: %+v", q.Open)
	}
	if c := appChatOf(t, h); len(c.Asks) != 1 || c.Asks[0].ID != "qdm" {
		t.Errorf("the chat's asks: %+v", c.Asks)
	}

	if w := h.Do("POST", "/api/app/questions/arun", map[string]string{"answer": "maybe"}); w.Code != 422 {
		t.Errorf("an approval answered maybe: %d, want 422", w.Code)
	}
	if w := h.Do("POST", "/api/app/questions/arun", map[string]string{"answer": "deny"}); w.Code != 200 {
		t.Errorf("deny: %d %s", w.Code, w.Body.String())
	}
	if w := h.Do("POST", "/api/app/questions/qrun", map[string]string{"answer": "web"}); w.Code != 200 {
		t.Errorf("answer: %d %s", w.Code, w.Body.String())
	}
	if w := h.Do("POST", "/api/app/questions/qrun", map[string]string{"answer": "api"}); w.Code != 409 {
		t.Errorf("a second answer: %d, want 409", w.Code)
	}
	if w := h.Do("POST", "/api/app/questions/nope", map[string]string{"answer": "x"}); w.Code != 404 {
		t.Errorf("an unknown question: %d, want 404", w.Code)
	}
	a, err := h.b.store.ApprovalByID(ctx, "qrun")
	if err != nil || a.Status != store.ApprovalAnswered || a.Answer != "web" || a.DecidedBy != "app" {
		t.Errorf("qrun after the answer: %+v %v", a, err)
	}
	q = questions()
	if len(q.Open) != 0 || len(q.Answered) != 2 {
		t.Errorf("after answering: open %+v, answered %+v", q.Open, q.Answered)
	}
}

func TestAppTextHidesAttachmentPaths(t *testing.T) {
	t.Parallel()
	text, files := appText("look\n[attachment: /Users/you/.fridolin/media/main/voice-1.ogg]\n[attachment: /Users/you/x/scan.pdf]")
	want := []httpapi.AppFile{{Name: "voice-1.ogg", Voice: true}, {Name: "scan.pdf"}}
	if text != "look" || !slices.Equal(files, want) {
		t.Errorf("appText: %q %+v", text, files)
	}
}

// The app subscribes a browser with the bridge's key: a push service's
// endpoint is kept once, anything else refused, and the key stays.
func TestAppPushSubscriptions(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	key := func() httpapi.AppPush {
		w := h.Do("GET", "/api/app/push", nil)
		var p httpapi.AppPush
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.PublicKey == "" {
			t.Fatalf("GET /api/app/push: %d %s", w.Code, w.Body.String())
		}
		return p
	}
	first := key()
	sub := map[string]any{"endpoint": "https://fcm.googleapis.com/fcm/send/abc", "keys": map[string]string{"p256dh": "x", "auth": "y"}}
	for range 2 {
		if w := h.Do("POST", "/api/app/push", sub); w.Code != 200 {
			t.Fatalf("subscribe: %d %s", w.Code, w.Body.String())
		}
	}
	if w := h.Do("POST", "/api/app/push", map[string]any{"endpoint": "https://127.0.0.1/x"}); w.Code != 422 {
		t.Errorf("a made-up endpoint: %d, want 422", w.Code)
	}
	if p := key(); p.PublicKey != first.PublicKey || p.Devices != 1 {
		t.Errorf("after subscribing: %+v, first key %s", p, first.PublicKey)
	}
}

// A run that asks while no browser subscribed writes nothing: the push
// key is made only once the app asks for it.
func TestAppNotifyWithoutSubscribersWritesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	h.b.notifyApp()
	if _, err := os.Stat(h.b.appPushPath()); !os.IsNotExist(err) {
		t.Fatalf("notifyApp made %s: %v", h.b.appPushPath(), err)
	}
}
