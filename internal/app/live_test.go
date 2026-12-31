package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/ghapp/ghapptest"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodes"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	prompttext "github.com/Icewater1337/fridolin/internal/prompt"
	"github.com/Icewater1337/fridolin/internal/sched"
	"github.com/Icewater1337/fridolin/internal/testutil"
)

// liveLine is a line of the fake live CLI's log (FRIDOLIN_FAKE_LIVE_LOG).
type liveLine struct {
	Event   string `json:"event"`
	Kind    string `json:"kind"`
	Turn    string `json:"turn"`
	Content string `json:"content"`
	PID     int    `json:"pid"`
	// GH is the token of the gh login the CLI saw with a message, and
	// GHConfigDir its GH_CONFIG_DIR as it started.
	GH          string `json:"gh"`
	GHStatus    int    `json:"gh_status"`
	GHConfigDir string `json:"gh_config_dir"`
}

// liveHarness is a served bridge whose brain "main" keeps a live session
// for its owner's direct messages, with the fake live CLI's log in log.
func liveHarness(t *testing.T, mode string, extra func(h *harness)) (h *harness, log func() []liveLine) {
	t.Helper()
	return liveHarnessOf(t, manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, LiveSession: mode}, extra)
}

// liveHarnessOf is liveHarness with brain m.
func liveHarnessOf(t *testing.T, m manifest.Manifest, extra func(h *harness)) (h *harness, log func() []liveLine) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "live.log")
	setenv(t, "FRIDOLIN_FAKE_LIVE_LOG", logPath)
	optionsOf(t).waits.liveReady = 5 * time.Second
	optionsOf(t).waits.liveSettle = 0
	h = newServedHarness(t, `{"dangerously_skip_permissions": true, "selfheal": {"mode": "off"}}`)
	h.AddBrain(m)
	if extra != nil {
		extra(h)
	}
	return h, func() []liveLine {
		f, err := os.Open(logPath)
		if err != nil {
			return nil
		}
		defer f.Close()
		var out []liveLine
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 8<<20)
		for sc.Scan() {
			var l liveLine
			if json.Unmarshal(sc.Bytes(), &l) == nil {
				out = append(out, l)
			}
		}
		return out
	}
}

// waitLive waits until brain id's live session is ready for a turn.
func (h *harness) waitLive(id string) {
	h.t.Helper()
	h.WaitFor("the live session of "+id, func() bool {
		h.b.live.mu.Lock()
		defer h.b.live.mu.Unlock()
		s := h.b.live.sess[id]
		return s != nil && s.ready
	})
}

func messagesOf(lines []liveLine) (out []liveLine) {
	for _, l := range lines {
		if l.Event == "message" && l.Kind == "message" {
			out = append(out, l)
		}
	}
	return out
}

// TestLiveSessionTakesTheOwnersDMs: the first message of a brain with a
// live session runs as a one-off while the session starts and answers its
// check; the messages after it go to the session, which is told the whole
// prompt once and then only what is new, and each is admitted by the
// policy as a run is.
func TestLiveSessionTakesTheOwnersDMs(t *testing.T) {
	t.Parallel()
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)

	if got := h.Answer(inbound{JID: harnessDM, Text: "one"}); !strings.HasPrefix(got, "echo:") {
		t.Fatalf("with no session ready, the message runs as a one-off: %q", got)
	}
	h.waitLive("main")
	two := h.Answer(inbound{JID: harnessDM, Text: "two"})
	three := h.Answer(inbound{JID: harnessDM, Text: "three"})
	if !strings.HasPrefix(two, "live1:") || !strings.HasSuffix(two, ": says: two") && !strings.HasSuffix(two, "says: two") {
		t.Errorf("the session's answer to the second message: %q", two)
	}
	if !strings.HasPrefix(three, "live2:") || !strings.HasSuffix(three, "says: three") {
		t.Errorf("the session's answer to the third: %q", three)
	}

	lines := log()
	starts := 0
	for _, l := range lines {
		if l.Event == "start" {
			starts++
		}
	}
	msgs := messagesOf(lines)
	if starts != 1 || len(msgs) != 2 {
		t.Fatalf("one session, two messages in it; the log: %+v", lines)
	}
	if !strings.Contains(msgs[0].Content, "<live_session>") || !strings.Contains(msgs[0].Content, "<chat_history>") {
		t.Errorf("the session's first turn is told the history and how it differs from a one-off run:\n%s", msgs[0].Content)
	}
	if strings.Contains(msgs[1].Content, "<chat_history>") || strings.Contains(msgs[1].Content, "<live_session>") || !strings.Contains(msgs[1].Content, "<new_message>") {
		t.Errorf("a later turn is told the new message only:\n%s", msgs[1].Content)
	}
	// Each turn is a run of the policy's: three runs, one with the session.
	if n := len(h.auditOf("run_start")); n != 3 {
		t.Errorf("run_start lines: %d, want 3", n)
	}
	if n := len(h.auditOf("run_end")); n != 3 {
		t.Errorf("run_end lines: %d, want 3", n)
	}
}

// TestLiveSessionOnlyForTheOwnersDMs: a brain without the setting, a
// group, a message from anyone but an owner, or one the bridge hands in
// itself, never reaches a session.
func TestLiveSessionOnlyForTheOwnersDMs(t *testing.T) {
	t.Parallel()
	h, log := liveHarness(t, manifest.LiveSessionOff, nil)
	for i, text := range []string{"a", "b"} {
		if got := h.Answer(inbound{JID: harnessDM, Text: text}); !strings.HasPrefix(got, "echo:") {
			t.Errorf("message %d with live_session off: %q", i, got)
		}
	}
	if got := log(); len(got) != 0 {
		t.Errorf("a session started with live_session off: %+v", got)
	}

	const owner = "15551234567"
	dm := chat.Inbound{JID: harnessDM, Sender: owner, Source: chat.SourceWhatsApp}
	with := func(f func(*chat.Inbound), g func(*brain.Settings)) bool {
		m := dm
		if f != nil {
			f(&m)
		}
		s := &brain.Settings{Manifest: manifest.Manifest{LiveSession: manifest.LiveSessionOwnerDM}, Dangerously: true}
		if g != nil {
			g(s)
		}
		return h.b.live.eligible(brain.RunSpec{Settings: s, Message: m})
	}
	for _, c := range []struct {
		name string
		f    func(*chat.Inbound)
		g    func(*brain.Settings)
		want bool
	}{
		{"the owner's DM", nil, nil, true},
		{"the dev chat's", func(m *chat.Inbound) { m.Source = chat.SourceDev }, nil, true},
		{"a group", func(m *chat.Inbound) { m.JID = harnessGroup }, nil, false},
		{"another sender", func(m *chat.Inbound) { m.Sender = strangerNumber }, nil, false},
		{"an untagged message", func(m *chat.Inbound) { m.Silent = true }, nil, false},
		{"a scheduled agent's", func(m *chat.Inbound) { m.Source = chat.SourceScheduled }, nil, false},
		{"a delegated task", func(m *chat.Inbound) { m.Source = chat.SourceDelegate }, nil, false},
		{"an approval's answer", func(m *chat.Inbound) { m.Source = chat.SourceApprovalResult }, nil, false},
		{"a brain on Codex", nil, func(s *brain.Settings) { s.Provider = "codex" }, false},
		{"a brain that asks for permissions", nil, func(s *brain.Settings) { s.Dangerously = false }, false},
		{"a brain on the user's own Claude config", nil, func(s *brain.Settings) { s.InheritUser = true }, false},
		{"a brain with the setting off", nil, func(s *brain.Settings) { s.Manifest.LiveSession = "" }, false},
		{"a brain with a GitHub grant", nil, func(s *brain.Settings) { s.Manifest.GitHub = &chat.GitHubGrant{Repos: []string{"you/a"}} }, true},
		{"a message with a GitHub grant of its own", func(m *chat.Inbound) { m.GitHub = &chat.GitHubGrant{Repos: []string{"you/a"}} }, nil, false},
	} {
		if got := with(c.f, c.g); got != c.want {
			t.Errorf("%s: eligible = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestLiveSessionFallsBackWhenChannelsAreOff: a CLI that never answers the
// session's check (channels off, a login refused) leaves the brain on
// one-off runs, and is not asked again at once.
func TestLiveSessionFallsBackWhenChannelsAreOff(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_DEAF", "1")
	// The CLI keeps liveReady to connect, which a busy runner can take
	// longer than this test should wait for the answer (#727).
	optionsOf(t).waits.liveCheck = 300 * time.Millisecond
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)

	if got := h.Answer(inbound{JID: harnessDM, Text: "one"}); !strings.HasPrefix(got, "echo:") {
		t.Fatalf("first: %q", got)
	}
	h.WaitFor("the failed session to be given up", func() bool {
		h.b.live.mu.Lock()
		defer h.b.live.mu.Unlock()
		return h.b.live.fails["main"].n == 1 && h.b.live.sess["main"] == nil
	})
	if v := h.b.live.view("main", manifest.LiveSessionOwnerDM, ""); v.State != brain.LiveFailed || !strings.Contains(v.Error, "did not answer the check") || v.RetryAt == nil {
		t.Errorf("the brain page says of the failed session: %+v", v)
	}
	for _, text := range []string{"two", "three"} {
		if got := h.Answer(inbound{JID: harnessDM, Text: text}); !strings.HasPrefix(got, "echo:") {
			t.Errorf("%s: %q", text, got)
		}
	}
	starts := 0
	for _, l := range log() {
		if l.Event == "start" {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("the CLI was started %d times, want once: the failure holds for a while", starts)
	}
}

// TestLiveSessionDyingInATurn: a session that dies while it works on a
// message ends that message in an error, as a failed run would, without
// running it again; the messages after it run as one-offs until a new
// session is ready.
func TestLiveSessionDyingInATurn(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_EXIT_ON", "boom")
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "boom"}); strings.HasPrefix(got, "echo:") || strings.HasPrefix(got, "live") {
		t.Errorf("the message the session died on was answered as if it ran: %q", got)
	}
	if n := len(messagesOf(log())); n != 1 {
		t.Errorf("the message was handed to a session %d times, want once", n)
	}
	if got := h.Answer(inbound{JID: harnessDM, Text: "after"}); !strings.HasPrefix(got, "echo:") {
		t.Errorf("the message after it: %q", got)
	}
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "again"}); !strings.HasPrefix(got, "live1:") {
		t.Errorf("a new session answers from its first turn: %q", got)
	}
}

// TestLiveSessionHasTheBridgesTools: the session's MCP server serves the
// tools of the turn's token, catch_up among them.
func TestLiveSessionHasTheBridgesTools(t *testing.T) {
	t.Parallel()
	steps, _ := json.Marshal([]testutil.FakeMCPStep{{Tool: ""}, {Tool: "catch_up", Args: json.RawMessage(`{}`)}})
	setenv(t, "FRIDOLIN_FAKE_MCP", string(steps))
	h, _ := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	got := h.Answer(inbound{JID: harnessDM, Text: "tools please #mcp"})
	for _, want := range []string{"live1:", "[main:list] ", "catch_up", "[main:catch_up] ", "message(s) came in since you last answered"} {
		if !strings.Contains(got, want) {
			t.Errorf("the session's answer lacks %q:\n%s", want, got)
		}
	}
}

// TestStoppingALiveTurnEndsTheSession: !stop (the brain's StopCurrent)
// cancels the run the turn is, whose half-done turn must not leave a Stop
// hook to land in the next one: the session goes, and the next message
// runs as a one-off while a new session starts, also when it comes before
// the old session's process is gone.
func TestStoppingALiveTurnEndsTheSession(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_HANG_ON", "hang")
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	h.Inject(inbound{JID: harnessDM, Text: "hang"})
	h.WaitFor("the message to reach the session", func() bool { return len(messagesOf(log())) == 1 })
	if !h.b.brainMgr.Get("main").StopCurrent(false) {
		t.Fatal("nothing to stop")
	}
	if got := h.Answer(inbound{JID: harnessDM, Text: "after"}); !strings.HasPrefix(got, "echo:") {
		t.Errorf("the message after the stop: %q", got)
	}
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "later"}); !strings.HasPrefix(got, "live1:") {
		t.Errorf("a new session: %q", got)
	}
}

// TestLiveSessionStartsAnewAfterItsTurns: past liveTurns the next message
// runs as a one-off while a fresh session, told the history again, starts.
func TestLiveSessionStartsAnewAfterItsTurns(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.liveTurns = 2
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	for _, text := range []string{"a", "b"} {
		if got := h.Answer(inbound{JID: harnessDM, Text: text}); !strings.HasPrefix(got, "live") {
			t.Fatalf("%s: %q", text, got)
		}
	}
	if got := h.Answer(inbound{JID: harnessDM, Text: "c"}); !strings.HasPrefix(got, "echo:") {
		t.Errorf("past its turns, the old session takes no more: %q", got)
	}
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "d"}); !strings.HasPrefix(got, "live1:") {
		t.Errorf("the new session: %q", got)
	}
	starts := 0
	for _, l := range log() {
		if l.Event == "start" {
			starts++
		}
	}
	if starts != 2 {
		t.Errorf("sessions started: %d, want 2", starts)
	}
}

// TestLiveSessionView: what the dashboard shows of a brain's session, in
// each state it can be in, and why the bridge's settings rule one out.
func TestLiveSessionView(t *testing.T) {
	t.Parallel()
	h := newLiveHost(&App{waits: defaultWaits()})
	t.Cleanup(h.Stop)
	started := time.Now().Add(-time.Minute)
	set := func(s *liveSession, f *liveFailure) {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.sess, "main")
		delete(h.fails, "main")
		if s != nil {
			s.brain, s.started = "main", started
			h.sess["main"] = s
		}
		if f != nil {
			h.fails["main"] = *f
		}
	}
	for _, c := range []struct {
		name    string
		s       *liveSession
		f       *liveFailure
		blocked string
		want    string
		turns   int
		err     string
	}{
		{name: "none yet", want: brain.LiveDown},
		{name: "starting", s: &liveSession{}, want: brain.LiveStarting},
		{name: "ready", s: &liveSession{ready: true, turns: 3}, want: brain.LiveReady, turns: 3},
		{name: "in a turn", s: &liveSession{ready: true, busy: true, turns: 4}, want: brain.LiveBusy, turns: 4},
		{name: "on its way out", s: &liveSession{ready: true, stopped: true}, want: brain.LiveDown},
		{name: "failed lately", f: &liveFailure{n: 1, until: time.Now().Add(time.Hour), err: "claude did not answer the check"}, want: brain.LiveFailed, err: "claude did not answer the check"},
		{name: "failed long ago", f: &liveFailure{n: 1, until: time.Now().Add(-time.Second), err: "old"}, want: brain.LiveDown},
		{name: "ruled out", s: &liveSession{ready: true}, blocked: "no", want: brain.LiveUnavailable},
	} {
		set(c.s, c.f)
		v := h.view("main", manifest.LiveSessionOwnerDM, c.blocked)
		switch {
		case v == nil:
			t.Errorf("%s: no view", c.name)
		case v.State != c.want || v.Turns != c.turns || v.Error != c.err:
			t.Errorf("%s: %+v, want state %s, %d turns, error %q", c.name, v, c.want, c.turns, c.err)
		case (v.Started != nil) != (c.s != nil && !c.s.stopped && c.blocked == ""):
			t.Errorf("%s: started %v", c.name, v.Started)
		case (v.RetryAt != nil) != (c.want == brain.LiveFailed):
			t.Errorf("%s: retry_at %v", c.name, v.RetryAt)
		case c.blocked != "" && v.Reason != c.blocked:
			t.Errorf("%s: reason %q", c.name, v.Reason)
		}
	}
	for _, mode := range []string{"", manifest.LiveSessionOff} {
		if v := h.view("main", mode, ""); v != nil {
			t.Errorf("live_session %q: %+v, want none", mode, v)
		}
	}
	if v := (*liveHost)(nil).view("main", manifest.LiveSessionOwnerDM, ""); v == nil || v.State != brain.LiveDown {
		t.Errorf("without a host: %+v", v)
	}

	for _, c := range []struct {
		provider              string
		dangerously, inherits bool
		want                  string
	}{
		{"claude", true, false, ""},
		{"codex", true, false, "Codex"},
		{"antigravity", true, false, "Antigravity"},
		{"claude", false, false, "dangerously_skip_permissions"},
		{"claude", true, true, "inherit_claude_user_config"},
	} {
		got := liveBlocker(manifest.Provider(c.provider), c.dangerously, c.inherits)
		if (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("liveBlocker(%s, %v, %v) = %q, want one naming %q", c.provider, c.dangerously, c.inherits, got, c.want)
		}
	}
}

// TestLiveSessionOnTheBrainPage: the dashboard's brain and status answers
// say how the brain's session is, from none to ready and through its
// turns; a brain without the setting has nothing to say.
func TestLiveSessionOnTheBrainPage(t *testing.T) {
	t.Parallel()
	h, _ := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	live := func() *brain.LiveView {
		t.Helper()
		w := h.Do(http.MethodGet, "/api/brains/main", nil)
		var v struct {
			Runtime *brain.Runtime `json:"runtime"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Runtime == nil {
			t.Fatalf("GET /api/brains/main: %d %s", w.Code, w.Body)
		}
		return v.Runtime.Live
	}
	if v := live(); v == nil || v.State != brain.LiveDown {
		t.Fatalf("before any message: %+v", v)
	}
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if v := live(); v == nil || v.State != brain.LiveReady || v.Turns != 0 || v.Started == nil {
		t.Fatalf("once ready: %+v", v)
	}
	h.Answer(inbound{JID: harnessDM, Text: "two"})
	if v := live(); v == nil || v.State != brain.LiveReady || v.Turns != 1 {
		t.Errorf("after a turn: %+v", v)
	}

	w := h.Do(http.MethodGet, "/api/status", nil)
	var st struct {
		Brains []brain.Runtime `json:"brains"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil || len(st.Brains) != 1 || st.Brains[0].Live == nil || st.Brains[0].Live.State != brain.LiveReady {
		t.Errorf("GET /api/status: %d %s", w.Code, w.Body)
	}

	h.AddBrain(manifest.Manifest{ID: "other", Name: "Other"})
	w = h.Do(http.MethodGet, "/api/brains/other", nil)
	if strings.Contains(w.Body.String(), `"live":`) {
		t.Errorf("a brain without a session: %s", w.Body)
	}
}

// TestSeedLiveState: the session's Claude Code state says onboarding is
// done and the brain's folder trusted, and keeps what else it held.
func TestSeedLiveState(t *testing.T) {
	t.Parallel()
	dir, folder := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"userID":"u","projects":{"/elsewhere":{"allowedTools":["x"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 { // and again: it is no harm to do twice
		if err := seedLiveState(dir, folder); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		UserID    string                    `json:"userID"`
		Onboarded bool                      `json:"hasCompletedOnboarding"`
		Projects  map[string]map[string]any `json:"projects"`
		Theme     string                    `json:"theme"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.UserID != "u" || !got.Onboarded || got.Theme == "" || got.Projects["/elsewhere"]["allowedTools"] == nil || got.Projects[AbsPath(folder)]["hasTrustDialogAccepted"] != true {
		t.Errorf("the state: %s", data)
	}
}

// TestLiveSettings: the session's --settings carry the Stop hook that
// brings its answers to the bridge.
func TestLiveSettings(t *testing.T) {
	t.Parallel()
	var got struct {
		Skip  bool `json:"skipDangerousModePermissionPrompt"`
		Hooks struct {
			Stop, StopFailure []struct {
				Hooks []struct{ Type, Command string } `json:"hooks"`
			}
		}
		Excludes []string `json:"claudeMdExcludes"`
	}
	if err := json.Unmarshal([]byte(liveSettings(t.TempDir(), t.TempDir())), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Skip || len(got.Hooks.Stop) != 1 || len(got.Hooks.Stop[0].Hooks) != 1 || got.Hooks.Stop[0].Hooks[0].Command != `"$FRIDOLIN_BIN" live-turn-end` || len(got.Excludes) == 0 {
		t.Errorf("settings: %+v", got)
	}
	if f := got.Hooks.StopFailure; len(f) != 1 || len(f[0].Hooks) != 1 || f[0].Hooks[0].Command != `"$FRIDOLIN_BIN" live-turn-end` {
		t.Errorf("StopFailure hook: %+v", f)
	}
}

// TestLiveSessionTokenIsItsOwn: the session's brain API token, which
// speaks for the owner's direct messages for as long as it lives, is in a
// folder of its own, not in the run-tokens folder every run of the brain
// reads.
func TestLiveSessionTokenIsItsOwn(t *testing.T) {
	t.Parallel()
	h, _ := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	h.b.live.mu.Lock()
	access := h.b.live.sess["main"].access
	h.b.live.mu.Unlock()
	data := h.b.cfgs.Boot().DataDir
	if access.TokenDir != liveTokenDir(data, "main") {
		t.Errorf("the session's token folder: %s", access.TokenDir)
	}
	files, _ := filepath.Glob(filepath.Join(runTokenDir(data, "main"), "*"))
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), access.Token) {
			t.Errorf("%s holds the session's token", f)
		}
	}
	held := false
	files, _ = filepath.Glob(filepath.Join(access.TokenDir, "run-*.token"))
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && string(b) == access.Token {
			held = true
		}
	}
	if !held {
		t.Errorf("no file in %s holds the session's token: %v", access.TokenDir, files)
	}
}

// TestLiveSessionLogsInToGitHubPerTurn: a brain with a github grant of its
// own keeps its live session, whose gh has a login only while a turn is
// under way: a token of the grant minted for that turn, live as the turn
// uses it, and revoked once the turn is over, as a one-off run's. The
// session's gh folder is in its own token folder, and goes with it, also
// when it dies in a turn.
func TestLiveSessionLogsInToGitHubPerTurn(t *testing.T) {
	t.Parallel()
	fake := ghapptest.New()
	t.Cleanup(fake.Close)
	setenv(t, "FRIDOLIN_FAKE_GH_API", fake.URL)
	setenv(t, "FRIDOLIN_FAKE_LIVE_EXIT_ON", "boom")
	grant := &chat.GitHubGrant{Repos: []string{"you/fridolin"}, Permissions: map[string]string{"issues": "write"}}
	h, log := liveHarnessOf(t, manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, LiveSession: manifest.LiveSessionOwnerDM, GitHub: grant}, func(h *harness) {
		h.b.github.client.API, h.b.github.web = fake.URL, fake.URL
		creds, err := h.b.github.client.Convert(context.Background(), ghapptest.Code)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.b.github.secrets.save(creds); err != nil {
			t.Fatal(err)
		}
	})
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	for _, text := range []string{"two", "three"} {
		if got := h.Answer(inbound{JID: harnessDM, Text: text}); !strings.HasPrefix(got, "live") {
			t.Fatalf("the session did not answer %q: %q", text, got)
		}
	}
	var dir string
	for _, l := range log() {
		if l.Event == "start" {
			dir = l.GHConfigDir
		}
	}
	if filepath.Dir(dir) != liveTokenDir(h.b.cfgs.Boot().DataDir, "main") {
		t.Fatalf("the session's GH_CONFIG_DIR: %q", dir)
	}
	testutil.WaitFor(t, 5*time.Second, "every token revoked", func() bool { return len(fake.Live()) == 0 })
	if _, err := os.Stat(filepath.Join(dir, "hosts.yml")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("between turns the session's gh has a login: %v", err)
	}

	// It dies in a turn: that turn's token is revoked all the same, and
	// the folder goes.
	h.Answer(inbound{JID: harnessDM, Text: "boom"})
	testutil.WaitFor(t, 5*time.Second, "the token of the turn it died in revoked", func() bool { return len(fake.Live()) == 0 })
	testutil.WaitFor(t, 5*time.Second, "the session's gh folder removed", func() bool { _, err := os.Stat(dir); return errors.Is(err, fs.ErrNotExist) })

	all := fake.AllMinted()
	minted := map[string]bool{}
	for _, m := range all {
		minted[m.Token] = fmt.Sprint(m.Repos, m.Permissions) == "[fridolin] map[issues:write]"
	}
	msgs := messagesOf(log())
	seen := map[string]bool{}
	for _, m := range msgs {
		if m.GH == "" || seen[m.GH] || !minted[m.GH] || m.GHStatus != 200 {
			t.Errorf("each turn is logged in with a live token of the grant minted for it; the turns saw %+v, minted %+v", msgs, all)
			break
		}
		seen[m.GH] = true
	}
	if len(msgs) != 3 {
		t.Errorf("turns: %d, want 3", len(msgs))
	}
}

// TestStoppingALiveTurnWhileItsTokenIsMinted: a turn stopped while the
// token of its gh login is minted delivers nothing: its message never
// reaches the session, which stays and takes the next message.
func TestStoppingALiveTurnWhileItsTokenIsMinted(t *testing.T) {
	t.Parallel()
	fake := ghapptest.New()
	t.Cleanup(fake.Close)
	setenv(t, "FRIDOLIN_FAKE_GH_API", fake.URL)
	target, err := url.Parse(fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var gate atomic.Bool
	minting, over := make(chan struct{}, 1), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate.Load() && strings.HasSuffix(r.URL.Path, "/access_tokens") {
			select {
			case minting <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-over:
			}
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(over) })
	grant := &chat.GitHubGrant{Repos: []string{"you/fridolin"}, Permissions: map[string]string{"issues": "write"}}
	h, log := liveHarnessOf(t, manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, LiveSession: manifest.LiveSessionOwnerDM, GitHub: grant}, func(h *harness) {
		h.b.github.client.API, h.b.github.web = slow.URL, slow.URL
		creds, err := h.b.github.client.Convert(context.Background(), ghapptest.Code)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.b.github.secrets.save(creds); err != nil {
			t.Fatal(err)
		}
	})
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	gate.Store(true)
	h.Inject(inbound{JID: harnessDM, Text: "two"})
	select {
	case <-minting:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn never asked for a token")
	}
	if !h.b.brainMgr.Get("main").StopCurrent(false) {
		t.Fatal("nothing to stop")
	}
	gate.Store(false)
	if got := h.Answer(inbound{JID: harnessDM, Text: "three"}); !strings.HasPrefix(got, "live") {
		t.Errorf("the session after the stop: %q", got)
	}
	// Only "three" reached the session, and as its first turn, told the
	// chat's history: the stopped turn did not count (#1050).
	msgs := messagesOf(log())
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "three") {
		t.Fatalf("the stopped turn's message reached the session, or three did not: %+v", msgs)
	}
	if msgs[0].Turn != "1" || !strings.Contains(msgs[0].Content, "<chat_history>") {
		t.Errorf("the turn after the stopped one is not the session's first: turn %s\n%s", msgs[0].Turn, msgs[0].Content)
	}
}

// TestLiveSessionSendsWhatItSaysAfterATurn: a session that goes on after
// its answer (a background task it started ends) and says more has that
// sent to its chat, not dropped; its next turn is not taken for it.
func TestLiveSessionSendsWhatItSaysAfterATurn(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_LATE_ON", "#bg")
	h, _ := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "start it #bg"}); !strings.HasPrefix(got, "live1:") {
		t.Fatalf("the turn's own answer: %q", got)
	}
	if got := h.WaitSent(harnessDM, "later:"); !strings.Contains(got, "start it #bg") {
		t.Errorf("what the session said after its turn: %q", got)
	}
	if got := h.Answer(inbound{JID: harnessDM, Text: "three"}); !strings.HasPrefix(got, "live2:") || !strings.HasSuffix(got, "says: three") {
		t.Errorf("the next turn gets its own answer: %q", got)
	}
}

// TestLiveSessionReady: a session takes a message only while it is up, for
// the chat it serves, and as long as the brain's settings are those it was
// started with; one that ended, or was started with other settings, makes
// way for a new one, with the message a one-off meanwhile. The reaper ends
// an idle session, never one in a turn.
func TestLiveSessionReady(t *testing.T) {
	t.Parallel()
	b := &App{waits: defaultWaits()}
	b.waits.liveIdle = 40 * time.Millisecond
	h := newLiveHost(b)
	t.Cleanup(h.Stop)
	r := &commandRunner{}
	spec := brain.RunSpec{ID: "main", Dir: t.TempDir(), Settings: &brain.Settings{Model: "opus"}, Message: chat.Inbound{JID: harnessDM}}
	session := func() *liveSession {
		s := &liveSession{brain: "main", chat: harnessDM, fingerprint: liveFingerprint(r, spec), hub: claudecli.NewLiveHub(),
			ready: true, started: time.Now(), idleSince: time.Now(), busy: true}
		h.mu.Lock()
		h.sess["main"] = s
		h.fails["main"] = liveFailure{until: time.Now().Add(time.Hour)} // no new session starts here
		h.mu.Unlock()
		return s
	}
	free := func(s *liveSession) {
		h.mu.Lock()
		s.busy, s.idleSince = false, time.Now()
		h.mu.Unlock()
	}
	stopped := func(s *liveSession) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return s.stopped
	}

	s := session()
	time.Sleep(4 * b.waits.liveIdle)
	if stopped(s) {
		t.Fatal("the reaper ended a session in a turn")
	}
	free(s)
	if got := h.ready(r, spec); got != s {
		t.Fatalf("the session for its chat and settings: %v", got)
	}
	other := spec
	other.Message.JID = "15557654321@s.whatsapp.net" // personal-data:ignore (a placeholder number)
	if got := h.ready(r, other); got != nil || stopped(s) {
		t.Errorf("another chat's message got the session, or ended it: %v", got)
	}
	changed := spec
	changed.Settings = &brain.Settings{Model: "sonnet"}
	if got := h.ready(r, changed); got != nil || !stopped(s) {
		t.Errorf("with other settings, the session took the message, or stayed: %v", got)
	}
	if got := h.ready(r, spec); got != nil {
		t.Errorf("a session that ended took a message: %v", got)
	}

	s = session()
	free(s)
	deadline := time.Now().Add(5 * time.Second)
	for !stopped(s) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !stopped(s) {
		t.Error("the reaper left an idle session")
	}
}

// TestScheduledReportInTheSessionsChatEndsIt: a scheduled agent's run has
// the JID schedule:<name>, not the chat it reports to; its result, or its
// failure notice, sent into the chat a session serves ends the session, as
// its later turns would never see it. A run that sends nothing does not,
// nor does one before the session's first turn, which is told the chat's
// history anyway (#1051).
func TestScheduledReportInTheSessionsChatEndsIt(t *testing.T) {
	t.Parallel()
	fakeRuns(t)
	h, _ := liveHarnessOf(t, manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, LiveSession: manifest.LiveSessionOwnerDM, Notifications: manifest.NotificationsWhatsApp}, nil)
	if w := h.Do("PUT", "/api/schedules/main/inbox", map[string]any{"when": "every 6h", "prompt": "Check the inbox folder.", "report": "worth"}); w.Code != 200 {
		t.Fatalf("PUT: %d", w.Code)
	}
	h.WaitFor("the agent", func() bool { return len(h.schedules().Agents) == 1 })
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	stopped := func() bool {
		h.b.live.mu.Lock()
		defer h.b.live.mu.Unlock()
		s := h.b.live.sess["main"]
		return s == nil || s.stopped
	}
	run := func(n int) sched.Run {
		h.waitLive("main")
		if w := h.Do("POST", "/api/schedules/main/inbox/run", nil); w.Code != 200 {
			t.Fatalf("run now: %d %s", w.Code, w.Body.String())
		}
		r := h.waitRunEnded("main", "inbox", n)
		// The run ends once its report is in the outbox, which sends it
		// later: until it went out, it would be taken for the answer to
		// the next message, and that message's run would still be going.
		h.WaitFor("the outbox to empty", func() bool {
			rows, err := h.b.store.PendingOutbox(context.Background())
			return err == nil && len(rows) == 0
		})
		return r
	}
	prime := func() {
		if got := h.Answer(inbound{JID: harnessDM, Text: "hello"}); !strings.HasPrefix(got, "live") {
			t.Fatalf("the session did not take the message: %q", got)
		}
	}
	if r := run(1); !r.Sent || stopped() {
		t.Fatalf("a result sent before the session's first turn: sent = %v, stopped = %v", r.Sent, stopped())
	}
	prime()
	setenv(t, "FRIDOLIN_FAKE_RESULT", `{"type":"result","result":"NOTHING_TO_REPORT"}`)
	if r := run(2); r.Sent || stopped() {
		t.Fatalf("a run with nothing to report ended the session: %+v", r)
	}
	setenv(t, "FRIDOLIN_FAKE_RESULT", "")
	if r := run(3); !r.Sent || !stopped() {
		t.Fatalf("a result sent into the session's chat: sent = %v, stopped = %v", r.Sent, stopped())
	}
	h.Answer(inbound{JID: harnessDM, Text: "again"})
	h.waitLive("main")
	prime()
	setenv(t, "FRIDOLIN_FAKE_RESULT", `{"type":"result","is_error":true,"result":"overloaded"}`)
	if r := run(4); !r.Sent || !stopped() {
		t.Fatalf("a failure notice sent into the session's chat: sent = %v, stopped = %v", r.Sent, stopped())
	}
}

// TestScheduledReportDuringATurnEndsTheSessionAfterIt: a one-off run that
// answers in the session's chat while a turn runs leaves the turn be, but
// the next turn starts a fresh session, told the chat's history (#1105).
func TestScheduledReportDuringATurnEndsTheSessionAfterIt(t *testing.T) {
	t.Parallel()
	h := newLiveHost(&App{waits: defaultWaits()})
	t.Cleanup(h.Stop)
	r := &commandRunner{}
	spec := brain.RunSpec{ID: "main", Dir: t.TempDir(), Settings: &brain.Settings{Model: "opus"}, Message: chat.Inbound{JID: harnessDM}}
	s := &liveSession{brain: "main", chat: harnessDM, fingerprint: liveFingerprint(r, spec), hub: claudecli.NewLiveHub(),
		ready: true, primed: true, busy: true, started: time.Now(), idleSince: time.Now()}
	h.mu.Lock()
	h.sess["main"] = s
	h.fails["main"] = liveFailure{until: time.Now().Add(time.Hour)} // no new session starts here
	h.mu.Unlock()

	h.endIfAnswersInChat("main", harnessDM)
	h.mu.Lock()
	stopped := s.stopped
	s.busy, s.idleSince = false, time.Now() // the turn ends
	h.mu.Unlock()
	if stopped {
		t.Fatal("the report stopped the session in its turn")
	}
	if got := h.ready(r, spec); got == s {
		t.Fatal("the next turn ran in the session that never saw the report")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !s.stopped {
		t.Error("the stale session was not ended")
	}
}

// TestLiveSessionMovesToItsNodeOnceItCanTakeIt: a session that fell back
// here because the start on its node failed keeps serving, untouched, while
// the node keeps failing, and moves to the node once a start there
// succeeds (#1026).
func TestLiveSessionMovesToItsNodeOnceItCanTakeIt(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.liveMoveRetry = 0
	var nodeUp atomic.Bool
	var nodeStarts atomic.Int32
	node := nodes.View{Node: &nodes.Node{ID: "n1", Name: "mac"}}
	optionsOf(t).hooks.liveHostNode = func(string) (nodes.View, string) { return node, "" }
	// The fake node runs the session here, as one on the node.
	optionsOf(t).hooks.liveStartOnNode = func(h *liveHost, r *commandRunner, spec brain.RunSpec, s *liveSession, v nodes.View) error {
		nodeStarts.Add(1)
		if !nodeUp.Load() {
			return errors.New("Claude Code is not on this node")
		}
		if err := h.launchHere(r, spec, s); err != nil {
			return err
		}
		h.mu.Lock()
		s.nodeID, s.nodeName = v.ID, v.Name
		h.mu.Unlock()
		return nil
	}
	h, _ := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	current := func() *liveSession {
		h.b.live.mu.Lock()
		defer h.b.live.mu.Unlock()
		return h.b.live.sess["main"]
	}

	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	here := current()
	if here.nodeID != "" || here.hostNote == "" {
		t.Fatalf("the session fell back here: node %q, note %q", here.nodeID, here.hostNote)
	}
	// The node still fails: the session here serves on, its turns go on.
	if got := h.Answer(inbound{JID: harnessDM, Text: "two"}); !strings.HasPrefix(got, "live1:") {
		t.Fatalf("two: %q", got)
	}
	h.WaitFor("a try on the node", func() bool { return nodeStarts.Load() >= 2 })
	h.WaitFor("the try to end", func() bool {
		h.b.live.mu.Lock()
		defer h.b.live.mu.Unlock()
		return !here.moving
	})
	if got := h.Answer(inbound{JID: harnessDM, Text: "three"}); !strings.HasPrefix(got, "live2:") || current() != here {
		t.Fatalf("while the node fails, the session here serves on: %q", got)
	}

	// The node recovers: the next message starts the session there, and
	// the one after runs on it.
	nodeUp.Store(true)
	h.Answer(inbound{JID: harnessDM, Text: "four"})
	h.WaitFor("the session on the node to be ready", func() bool {
		h.b.live.mu.Lock()
		defer h.b.live.mu.Unlock()
		return here.next != nil
	})
	if got := h.Answer(inbound{JID: harnessDM, Text: "five"}); !strings.HasPrefix(got, "live1:") {
		t.Errorf("the first turn on the node: %q", got)
	}
	if s := current(); s == here || s.nodeID != "n1" {
		t.Errorf("the session runs on %q, want the node", s.nodeID)
	}
	h.WaitFor("the session here to end", func() bool {
		select {
		case <-here.proc.Done():
			return true
		default:
			return false
		}
	})
}

// TestLiveTurnThatIsNotDeliveredKeepsTheStartPrompt: a turn whose message
// never reaches the session does not count, so the next turn is still the
// session's first, with the LiveStart prompt and the host rule (#1050).
func TestLiveTurnThatIsNotDeliveredKeepsTheStartPrompt(t *testing.T) {
	t.Parallel()
	h := newLiveHost(&App{waits: defaultWaits()})
	t.Cleanup(h.Stop)
	r := &commandRunner{waits: defaultWaits()}
	s := &liveSession{brain: "main", chat: harnessDM, hub: claudecli.NewLiveHub(), proc: &idleProcess{done: make(chan struct{})},
		hostNote: "its node is away", ready: true, started: time.Now(), idleSince: time.Now()}
	spec := brain.RunSpec{ID: "main", Settings: &brain.Settings{}, Message: chat.Inbound{JID: harnessDM},
		LivePrompt: func(k prompttext.LiveTurn) string { return fmt.Sprintf("kind %d", k) }}
	cb := claudecli.Callbacks{Started: func(int) func() { return nil }, Reaped: func() {}, Notice: func() {},
		OpenStream: func(int, func(claudecli.Result)) (claudecli.StreamSink, func()) { return nopSink{}, func() {} }}
	state := func() (int, bool) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return s.turns, s.primed
	}

	// Nobody reads the hub: its queue fills, and Deliver fails.
	for range 4 {
		if err := s.hub.Deliver(claudecli.LiveEvent{}); err != nil {
			t.Fatal(err)
		}
	}
	if res := h.turn(context.Background(), r, s, spec, cb, nil); !errors.Is(res.Err, claudecli.ErrLiveFull) {
		t.Fatalf("the undelivered turn: %+v", res)
	}
	if n, primed := state(); n != 0 || primed {
		t.Fatalf("an undelivered turn counted: turns %d, primed %v", n, primed)
	}
	for range 4 {
		s.hub.Next(context.Background(), time.Second)
	}

	answer := func(want prompttext.LiveTurn, rule bool) {
		t.Helper()
		got := make(chan claudecli.Result, 1)
		go func() { got <- h.turn(context.Background(), r, s, spec, cb, nil) }()
		ev, ok := s.hub.Next(context.Background(), 5*time.Second)
		if !ok {
			t.Fatal("no message reached the session")
		}
		if !strings.HasSuffix(ev.Content, fmt.Sprintf("kind %d", want)) || strings.Contains(ev.Content, "<host_rule>") != rule {
			t.Errorf("turn %s was told %q, want kind %d, host rule %v", ev.Meta["turn"], ev.Content, want, rule)
		}
		s.hub.Ack(ev.Meta["turn"])
		for !s.hub.End(claudecli.LiveAnswer{Text: "ok"}) {
			time.Sleep(time.Millisecond)
		}
		if res := <-got; res.Err != nil || res.Text != "ok" {
			t.Fatalf("turn: %+v", res)
		}
	}
	answer(prompttext.LiveStart, true)
	answer(prompttext.LiveFollow, false)
	if n, primed := state(); n != 2 || !primed {
		t.Errorf("after two delivered turns: turns %d, primed %v", n, primed)
	}
}

// TestLiveSessionStillStartingIsLeftAlone: a one-off run that answers in
// the chat of a session still starting leaves it be, and a session stopped
// on purpose while it starts is no failed start: no backoff, and the brain
// page does not show it as failed (#1051). A start that really fails still
// counts (TestLiveSessionFallsBackWhenChannelsAreOff).
func TestLiveSessionStillStartingIsLeftAlone(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_DEAF", "1") // it never answers its check: it stays starting
	h, _ := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	var s *liveSession
	h.WaitFor("the session's CLI to start", func() bool {
		h.b.live.mu.Lock()
		defer h.b.live.mu.Unlock()
		s = h.b.live.sess["main"]
		return s != nil && s.proc != nil
	})
	h.b.live.endIfAnswersInChat("main", harnessDM)
	h.b.live.mu.Lock()
	stopped := s.stopped
	h.b.live.mu.Unlock()
	if stopped {
		t.Fatal("a one-off run's answer stopped a session that was still starting")
	}

	h.b.live.mu.Lock()
	h.b.live.stopLocked(s)
	h.b.live.mu.Unlock()
	h.b.live.Stop() // waits for start() to record how it ended
	h.b.live.mu.Lock()
	f := h.b.live.fails["main"]
	h.b.live.mu.Unlock()
	if f.n != 0 || !f.until.IsZero() {
		t.Errorf("a start stopped on purpose counted as a failure: %+v", f)
	}
	if v := h.b.live.view("main", manifest.LiveSessionOwnerDM, ""); v.State != brain.LiveDown {
		t.Errorf("the brain page shows the stopped start as %+v", v)
	}
}

// idleProcess is a live session's process that runs until the test ends.
type idleProcess struct{ done chan struct{} }

func (p *idleProcess) PID() int              { return 1 }
func (p *idleProcess) Done() <-chan struct{} { return p.done }
func (p *idleProcess) Kill()                 {}
func (p *idleProcess) Screen() string        { return "" }

// nopSink is a stream sink that keeps nothing.
type nopSink struct{}

func (nopSink) Log(string)              {}
func (nopSink) Question(string) bool    { return false }
func (nopSink) Result(claudecli.Result) {}

// TestLiveTurnThatFailsOnAnAPIErrorIsAskedOnceMore: a turn that ends in
// the session's StopFailure hook is asked once more in the same session,
// whose answer is the reply; the queue goes on to the next message.
func TestLiveTurnThatFailsOnAnAPIErrorIsAskedOnceMore(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_FAIL_ON", "flaky")
	optionsOf(t).waits.liveTurnIdle = 0 // the hook alone
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "flaky"}); !strings.HasPrefix(got, "live2:") || !strings.Contains(got, "API error") {
		t.Errorf("the reply after the retry: %q", got)
	}
	msgs := messagesOf(log())
	if len(msgs) != 2 || msgs[1].Content != liveRetry {
		t.Fatalf("the session was given %+v, want the message and the retry", msgs)
	}
	if got := h.Answer(inbound{JID: harnessDM, Text: "after"}); !strings.HasPrefix(got, "live3:") {
		t.Errorf("the message after it: %q", got)
	}
}

// TestLiveTurnThatFailsOnAuthIsNotAskedOnceMore: a turn that ends on
// authentication_failed is not retried, which cannot help, and the person
// is told Claude is not signed in.
func TestLiveTurnThatFailsOnAuthIsNotAskedOnceMore(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_FAIL_ON", "signin")
	setenv(t, "FRIDOLIN_FAKE_LIVE_FAIL_ERROR", "authentication_failed")
	optionsOf(t).waits.liveTurnIdle = 0
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "signin"}); got != outboundmsg.ChatErrNotSignedIn {
		t.Errorf("the reply: %q", got)
	}
	if msgs := messagesOf(log()); len(msgs) != 1 {
		t.Errorf("the session was given %+v, want the message and no retry", msgs)
	}
}

// TestLiveTurnThatFailsTwiceTellsThePerson: a turn whose retry fails on an
// API error too tells the person so, instead of leaving them without an
// answer, and the session takes the next message.
func TestLiveTurnThatFailsTwiceTellsThePerson(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_FAIL_ON", "*")
	optionsOf(t).waits.liveTurnIdle = 0
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "two"}); got != outboundmsg.ChatErrAPI {
		t.Errorf("the reply: %q", got)
	}
	if got := h.Answer(inbound{JID: harnessDM, Text: "three"}); got != outboundmsg.ChatErrAPI {
		t.Errorf("the next message: %q", got)
	}
	if n := len(messagesOf(log())); n != 4 {
		t.Errorf("the session was given %d messages, want 2 and a retry of each", n)
	}
}

// TestLiveTurnThatShowsAnAPIErrorWithoutAHook: a CLI that runs no hook for
// the error, but shows it and goes idle, fails the turn after
// liveTurnIdle, and the retry answers.
func TestLiveTurnThatShowsAnAPIErrorWithoutAHook(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_SCREEN_FAIL_ON", "stall")
	optionsOf(t).waits.liveTurnIdle = 300 * time.Millisecond
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	// Each answer takes longer than liveTurnIdle, while the screen still
	// shows the failed turn's error: the retry must wait for its answer
	// all the same (#1194).
	setenv(t, "FRIDOLIN_FAKE_SLEEP_MS", "600")
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "stall"}); !strings.HasPrefix(got, "live2:") {
		t.Errorf("the reply after the retry: %q", got)
	}
	if msgs := messagesOf(log()); len(msgs) != 2 || msgs[1].Content != liveRetry {
		t.Errorf("the session was given %+v, want the message and the retry", msgs)
	}
}

// TestLiveTurnAwaitLeavesAWorkingScreenAlone: an API error on a screen
// that keeps changing (the CLI retrying, a long tool call) does not end
// the turn; one on a screen that stays still does, once liveTurnIdle has
// passed, and not before.
func TestLiveTurnAwaitLeavesAWorkingScreenAlone(t *testing.T) {
	t.Parallel()
	w := defaultWaits()
	w.liveTurnIdle = 200 * time.Millisecond
	h := newLiveHost(&App{waits: w})
	t.Cleanup(h.Stop)
	p := &screenProcess{idleProcess: idleProcess{done: make(chan struct{})}}
	p.set("⎿ API Error (Request timed out) · Retrying in 5 seconds… (attempt 2/10)")
	s := &liveSession{brain: "main", hub: claudecli.NewLiveHub(), proc: p}
	spec := brain.RunSpec{ID: "main", Settings: &brain.Settings{}}

	answer, err := s.hub.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	go func() { // the spinner: the screen changes every 20ms for 600ms
		for i := range 30 {
			p.set(fmt.Sprintf("⎿ API Error (Request timed out) · Retrying… ✻ %ds", i))
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		_ = s.hub.Deliver(claudecli.LiveEvent{Meta: map[string]string{"turn": "1"}})
		s.hub.Ack("1")
		s.hub.End(claudecli.LiveAnswer{Text: "done"})
	}()
	a, err := h.await(context.Background(), s, p, spec, answer)
	close(stop)
	if err != nil || a.Failed != "" || a.Text != "done" {
		t.Fatalf("a working screen ended the turn: %+v, %v", a, err)
	}

	answer, _ = s.hub.Begin()
	p.set("> ")
	p.then = "⎿  APIError: The response stopped arriving.\n>" // as Screen strips "API\x1b[1CError"
	start := time.Now()
	a, err = h.await(context.Background(), s, p, spec, answer)
	if err != nil || a.Failed == "" {
		t.Fatalf("a still screen with an API error: %+v, %v", a, err)
	}
	if d := time.Since(start); d < w.liveTurnIdle {
		t.Errorf("it failed the turn after %s, before liveTurnIdle", d)
	}
}

// screenProcess is an idle process whose screen a test sets; then, when
// set, is what the screen shows once it was read once.
type screenProcess struct {
	idleProcess
	mu     sync.Mutex
	screen string
	then   string
}

func (p *screenProcess) set(s string) {
	p.mu.Lock()
	p.screen = s
	p.mu.Unlock()
}

func (p *screenProcess) Screen() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.screen
	if p.then != "" {
		p.screen, p.then = p.then, ""
	}
	return s
}
