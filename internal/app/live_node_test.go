package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

func TestGuardStepReadsEachTool(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		tool, input, text string
		command, writes   bool
	}{
		{"Bash", `{"command":"rm -rf ~/x"}`, "rm -rf ~/x", true, true},
		{"Write", `{"file_path":"/a/b","content":"x"}`, "/a/b", false, true},
		{"Edit", `{"file_path":"/a/b"}`, "/a/b", false, true},
		{"NotebookEdit", `{"notebook_path":"/a/n.ipynb"}`, "/a/n.ipynb", false, true},
		{"Read", `{"file_path":"/Users/you/.ssh/id_ed25519"}`, "/Users/you/.ssh/id_ed25519", false, false},
		{"Grep", `{"pattern":"x","path":"/Users/you/.aws"}`, "/Users/you/.aws", false, false},
		{"Glob", `{"pattern":"**/*.pem","path":"/Users/you"}`, "/Users/you **/*.pem", false, false},
		{"WebFetch", `{"url":"https://example.com"}`, "", false, false},
		{"Bash", `not json`, "", true, true},
	} {
		text, command, writes := guardStep(c.tool, json.RawMessage(c.input))
		if text != c.text || command != c.command || writes != c.writes {
			t.Errorf("%s %s: %q %v %v, want %q %v %v", c.tool, c.input, text, command, writes, c.text, c.command, c.writes)
		}
	}
	if riskyPath("/Users/you/.ssh/id_ed25519") == "" {
		t.Error("a key under ~/.ssh is no risky path")
	}
	if why := riskyPath("/Users/you/Personal/notes.md"); why != "" {
		t.Errorf("a note is a risky path: %s", why)
	}
}

// The settings of a session on a node hold both hooks, and skip the
// instructions of the folders above the brain's, but not the user's own
// memory: the session runs with the user's setup.
func TestLiveNodeSettings(t *testing.T) {
	t.Parallel()
	var s struct {
		Excludes []string `json:"claudeMdExcludes"`
		Skip     bool     `json:"skipDangerousModePermissionPrompt"`
		Hooks    map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
				Async   bool   `json:"async"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(liveNodeSettings("/Users/you/Personal")), &s); err != nil {
		t.Fatal(err)
	}
	if !s.Skip {
		t.Error("no skipDangerousModePermissionPrompt")
	}
	stop, pre := s.Hooks["Stop"], s.Hooks["PreToolUse"]
	if len(stop) != 1 || stop[0].Hooks[0].Command != `"$FRIDOLIN_BIN" live-turn-end` {
		t.Errorf("Stop hook: %+v", stop)
	}
	if fail := s.Hooks["StopFailure"]; len(fail) != 1 || fail[0].Hooks[0].Command != `"$FRIDOLIN_BIN" live-turn-end` {
		t.Errorf("StopFailure hook: %+v", fail)
	}
	if len(pre) != 2 || pre[0].Matcher != liveGuardTools || pre[0].Hooks[0].Command != `"$FRIDOLIN_BIN" live-guard` || pre[0].Hooks[0].Timeout != liveGuardHookTimeout {
		t.Errorf("PreToolUse hook: %+v", pre)
	}
	for _, event := range []string{"UserPromptSubmit", "PreToolUse", "PostToolBatch", "PreCompact"} {
		hooks := s.Hooks[event]
		if len(hooks) == 0 {
			t.Errorf("no %s hook", event)
			continue
		}
		// For every tool, in the background and without a word: a node's
		// older fridolin that does not know live-beat must not refuse the
		// call, nor tell the model of it.
		if beat := hooks[len(hooks)-1]; beat.Matcher != "" || beat.Hooks[0].Command != `"$FRIDOLIN_BIN" live-beat 2>/dev/null || true` || !beat.Hooks[0].Async {
			t.Errorf("%s hook: %+v", event, beat)
		}
	}
	joined := strings.Join(s.Excludes, "\n")
	for _, want := range []string{filepath.Join("/Users/you", "CLAUDE.md"), filepath.Join("/", "CLAUDE.md")} {
		if !strings.Contains(joined, want) {
			t.Errorf("excludes lack %s:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, ".claude") || strings.Contains(joined, filepath.Join("Personal", "CLAUDE.md")) {
		t.Errorf("excludes skip the user's memory or the brain's own:\n%s", joined)
	}
	if liveGuardHookTimeout*time.Second <= liveGuardWait+time.Minute {
		t.Error("the hook's time leaves the guard no room to wait for the owner")
	}
}

// On the tailnet the brain API answers to the token of a live session on a
// node alone; a live session's token keeps its node from turn to turn.
func TestRemoteBrainAPIServesOnlyNodeSessions(t *testing.T) {
	t.Parallel()
	var rt runTokens
	node, doneNode := rt.mintRun(runInfo{Brain: "personal", Live: true, Node: "mac-mini"})
	defer doneNode()
	here, doneHere := rt.mintRun(runInfo{Brain: "personal", Live: true})
	defer doneHere()
	if !rt.replace(node, runInfo{Brain: "other", Chat: "x"}) {
		t.Fatal("replace refused a live token")
	}
	if info, _ := rt.runOf(node); info.Node != "mac-mini" || info.Brain != "personal" || info.Chat != "x" {
		t.Fatalf("after a turn: %+v", info)
	}
	h := nodeSessionsOnly(rt.runOf, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	for _, c := range []struct {
		tok  string
		want int
	}{{node, http.StatusTeapot}, {here, http.StatusUnauthorized}, {"", http.StatusUnauthorized}, {"nope", http.StatusUnauthorized}} {
		r := httptest.NewRequest("GET", "/brain/polls", nil)
		if c.tok != "" {
			r.Header.Set("Authorization", "Bearer "+c.tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("token %q: %d, want %d", c.tok, w.Code, c.want)
		}
	}
}

// The guard lets a harmless step through, and holds a risky one for the
// owner: a no refuses it; a step not answered in time waits, and the same
// call made again goes ahead once approved.
func TestLiveGuardAsksBeforeRiskySteps(t *testing.T) {
	t.Parallel()
	h := newServedHarness(t, `{"nodes": {"full_access_brains": ["core"]}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	folder := t.TempDir()
	tok, done := h.b.runTokens.mintRun(runInfo{Brain: "core", Live: true, Node: "mac-mini", Chat: harnessDM,
		Message: chat.Inbound{JID: harnessDM, Sender: "15551234567", Source: chat.SourceWhatsApp}})
	defer done()
	h.b.live.mu.Lock()
	h.b.live.token[tok] = &liveSession{brain: "core", nodeID: "n1", nodeName: "mac-mini", folder: folder}
	h.b.live.guardWait = time.Second
	h.b.live.mu.Unlock()
	guard := func(tool, input string) httpapi.LiveGuardAnswer {
		t.Helper()
		a, err := h.b.live.guard(context.Background(), tok, httpapi.LiveGuardRequest{Tool: tool, Input: json.RawMessage(input)})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	if a := guard("Bash", `{"command":"ls -la"}`); a.Decision != "allow" {
		t.Errorf("ls: %+v", a)
	}
	if a := guard("Read", `{"file_path":"`+folder+`/notes.md"}`); a.Decision != "allow" {
		t.Errorf("a note: %+v", a)
	}

	// No answer in time: it waits, and says so.
	key := `{"file_path":"/Users/you/.ssh/id_ed25519"}`
	a := guard("Read", key)
	if a.Decision != "deny" || !strings.Contains(a.Reason, "check_approval") || !strings.Contains(a.Reason, "same call again") {
		t.Fatalf("an unanswered read of a key: %+v", a)
	}
	// Still pending: it waits again, on the same approval.
	if again := guard("Read", key); again.Decision != "deny" || !strings.Contains(again.Reason, "check_approval") {
		t.Fatalf("still pending: %+v", again)
	}
	h.decidePending(".ssh", true)
	if a := guard("Read", key); a.Decision != "allow" {
		t.Fatalf("approved: %+v", a)
	}

	// A no refuses it.
	var no httpapi.LiveGuardAnswer
	h.b.live.mu.Lock()
	h.b.live.guardWait = time.Minute
	h.b.live.mu.Unlock()
	got := make(chan httpapi.LiveGuardAnswer, 1)
	go func() { got <- guard("Bash", `{"command":"sudo rm -rf /opt/x"}`) }()
	h.decidePending("sudo rm", false)
	no = <-got
	if no.Decision != "deny" || strings.Contains(no.Reason, "check_approval") {
		t.Fatalf("denied: %+v", no)
	}

	var lines []string
	for _, l := range h.auditOf("node_exec") {
		lines = append(lines, l["detail"].(string)+" → "+auditText(l["outcome"]))
	}
	got2 := strings.Join(lines, "\n")
	for _, want := range []string{"mac-mini [brain session, Bash]: ls -la → allowed", "mac-mini [brain session, Read]: /Users/you/.ssh/id_ed25519 → allowed: approved", "sudo rm -rf /opt/x → denied"} {
		if !strings.Contains(got2, want) {
			t.Errorf("the audit lacks %q:\n%s", want, got2)
		}
	}

	// A token of no session on a node gets no answer.
	other, doneOther := h.b.runTokens.mintRun(runInfo{Brain: "core", Live: true})
	defer doneOther()
	if _, err := h.b.live.guard(context.Background(), other, httpapi.LiveGuardRequest{Tool: "Bash", Input: json.RawMessage(`{"command":"ls"}`)}); err == nil {
		t.Error("the guard answered a session here")
	}
}

// A file for a session on a node goes in parts, and a read that fails
// midway fails the copy instead of handing the brain a file cut short
// (#1030).
func TestSendInPartsFailsOnAReadError(t *testing.T) {
	t.Parallel()
	type sent struct {
		n      int
		append bool
	}
	copyOf := func(r io.Reader) ([]sent, string, error) {
		var parts []sent
		there, err := sendInParts(r, func(data []byte, appendPart bool) (string, error) {
			parts = append(parts, sent{len(data), appendPart})
			return "/inbox/f", nil
		})
		return parts, there, err
	}
	chunk := nodeproto.MaxBrainFileChunk
	parts, there, err := copyOf(bytes.NewReader(make([]byte, chunk+5)))
	if err != nil || there != "/inbox/f" || !slices.Equal(parts, []sent{{chunk, false}, {5, true}}) {
		t.Errorf("a whole file: %v %q %v", parts, there, err)
	}
	if parts, _, err := copyOf(bytes.NewReader(nil)); err != nil || !slices.Equal(parts, []sent{{0, false}}) {
		t.Errorf("an empty file: %v %v", parts, err)
	}
	broken := errors.New("input/output error")
	for _, r := range []io.Reader{
		io.MultiReader(bytes.NewReader(make([]byte, chunk+5)), iotest.ErrReader(broken)),
		iotest.ErrReader(broken),
	} {
		if _, there, err := copyOf(r); !errors.Is(err, broken) || there != "" {
			t.Errorf("a read that fails: %q %v, want the error", there, err)
		}
	}
}
