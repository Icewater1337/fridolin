package nodeagent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// fakeBrain stands in for the interactive claude of a brain's session: it
// writes its arguments and the environment it was given to dir/run.json,
// then waits to be killed, as a session does.
func fakeBrain(dir string) int {
	env := map[string]string{}
	for _, k := range []string{"FRIDOLIN_API", "FRIDOLIN_BRAIN_TOKEN_FILE", "FRIDOLIN_BIN", "FRIDOLIN_BRAIN_ID", "FRIDOLIN_BRAIN_INBOX", "MYVAR", "PATH", "HOME"} {
		env[k] = os.Getenv(k)
	}
	wd, _ := os.Getwd()
	data, _ := json.Marshal(map[string]any{"args": os.Args[1:], "env": env, "dir": wd})
	_ = os.WriteFile(filepath.Join(dir, "run.json.tmp"), data, 0o600)
	_ = os.Rename(filepath.Join(dir, "run.json.tmp"), filepath.Join(dir, "run.json"))
	time.Sleep(time.Hour)
	return 0
}

type fakeBrainRun struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
	Dir  string            `json:"dir"`
}

func readFakeBrain(t *testing.T, dir string) fakeBrainRun {
	t.Helper()
	var run fakeBrainRun
	waitFor(t, "the fake claude to start", func() bool {
		data, err := os.ReadFile(filepath.Join(dir, "run.json"))
		return err == nil && json.Unmarshal(data, &run) == nil
	})
	_ = os.Remove(filepath.Join(dir, "run.json"))
	return run
}

func brainCallOf(t *testing.T, a *Agent, eff nodeproto.Capabilities, method string, params any) (any, *nodeproto.Error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return a.brainCall(eff, method, raw)
}

// needsBrainSession skips a test that starts a session: Windows nodes
// refuse them (TestBrainStartIsRefusedOnWindows).
func needsBrainSession(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a brain session needs a macOS or Linux node")
	}
}

func TestBrainStartIsRefusedOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	a := &Agent{Dir: t.TempDir(), Executable: testExe(t), AgentPaths: map[string]string{nodeproto.ProviderClaude: testExe(t)}}
	_, perr := brainCallOf(t, a, nodeproto.Capabilities{FullAccess: true}, nodeproto.MethodBrainStart, nodeproto.BrainStartParams{Brain: "personal", Folder: t.TempDir(),
		Args: []string{"--x"}, MCPArgs: []string{"mcp"}, Token: "t", API: "http://127.0.0.1:1"})
	if perr == nil || perr.Code != nodeproto.CodeUnsupported || !strings.Contains(perr.Message, "macOS or Linux") {
		t.Fatalf("a start on Windows: %v, want unsupported naming macOS or Linux", perr)
	}
	if _, err := os.Stat(a.brainsDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused start left the sessions' folder: %v", err)
	}
}

func TestBrainSessionRunsTheNodesClaudeWithTheCoresToken(t *testing.T) {
	needsBrainSession(t)
	fake := t.TempDir()
	t.Setenv("FAKE_BRAIN_DIR", fake)
	folder := t.TempDir()
	a := &Agent{Dir: t.TempDir(), Executable: "/opt/fridolin/fridolin", AgentPaths: map[string]string{nodeproto.ProviderClaude: testExe(t)}}
	t.Cleanup(func() { a.brainEndAll(func(*brainSession) bool { return true }) })
	full := nodeproto.Capabilities{FullAccess: true, Terminal: &nodeproto.WorkstationCap{Roots: []string{folder}}}
	start := nodeproto.BrainStartParams{Brain: "personal", Folder: folder,
		Args: []string{"--dangerously-skip-permissions", "--settings", "{}", "--dangerously-load-development-channels", "server:fridolin"}, MCPArgs: []string{"mcp", "--run", "r1", "--live"},
		Env: []string{"MYVAR=1", "PATH=/evil", "FRIDOLIN_API=http://evil.example", "HOME=/evil"}, Token: "tok-123", API: "https://core.example.ts.net/"}

	if _, perr := brainCallOf(t, a, nodeproto.Capabilities{Terminal: full.Terminal}, nodeproto.MethodBrainStart, start); perr == nil || perr.Code != nodeproto.CodeDenied {
		t.Fatalf("without full access: %v, want denied", perr)
	}
	out, perr := brainCallOf(t, a, full, nodeproto.MethodBrainStart, start)
	if perr != nil {
		t.Fatal(perr)
	}
	first := out.(nodeproto.BrainSession)
	if !first.Running || first.Brain != "personal" || first.ID == "" {
		t.Fatalf("started: %+v", first)
	}
	run := readFakeBrain(t, fake)
	sessDir := filepath.Dir(run.Env["FRIDOLIN_BRAIN_INBOX"])
	if filepath.Dir(sessDir) != a.brainsDir() {
		t.Errorf("the session's files are in %s, not below %s", sessDir, a.brainsDir())
	}
	cfgFile := filepath.Join(sessDir, "mcp.json")
	if want := append([]string{"--mcp-config", cfgFile}, start.Args...); !slices.Equal(run.Args, want) {
		t.Errorf("args %q, want %q", run.Args, want)
	}
	if got, _ := filepath.EvalSymlinks(run.Dir); got != mustReal(t, folder) {
		t.Errorf("ran in %s, want the brain's folder %s", run.Dir, folder)
	}
	if run.Env["FRIDOLIN_API"] != "https://core.example.ts.net" || run.Env["FRIDOLIN_BIN"] != a.Executable || run.Env["FRIDOLIN_BRAIN_ID"] != "personal" || run.Env["MYVAR"] != "1" {
		t.Errorf("env %v: the core's API, the node's own fridolin and the core's MYVAR", run.Env)
	}
	if strings.Contains(run.Env["PATH"], "/evil") || run.Env["HOME"] == "/evil" {
		t.Errorf("the core set PATH or HOME: %v", run.Env)
	}
	tok := run.Env["FRIDOLIN_BRAIN_TOKEN_FILE"]
	if data, err := os.ReadFile(tok); err != nil || strings.TrimSpace(string(data)) != "tok-123" {
		t.Errorf("token file %s: %q %v", tok, data, err)
	}
	if fi, err := os.Stat(tok); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode: %v %v", fi, err)
	}
	var cfg struct {
		Servers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	data, err := os.ReadFile(cfgFile)
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		t.Fatalf("mcp config: %s %v", data, err)
	}
	srv := cfg.Servers["fridolin"]
	if srv.Command != a.Executable || !slices.Equal(srv.Args, start.MCPArgs) || srv.Env["FRIDOLIN_BRAIN_TOKEN_FILE"] != tok || srv.Env["FRIDOLIN_API"] != "https://core.example.ts.net" {
		t.Errorf("mcp server %+v", srv)
	}
	if strings.Contains(string(data), "tok-123") {
		t.Error("the MCP config holds the token itself")
	}

	// A file that came with a message, in two parts.
	if _, perr := brainCallOf(t, a, full, nodeproto.MethodBrainFile, nodeproto.BrainFileParams{ID: first.ID, Name: "../x", Data: []byte("a")}); perr == nil || perr.Code != nodeproto.CodeBadRequest {
		t.Errorf("a path for a name: %v", perr)
	}
	if _, perr := brainCallOf(t, a, full, nodeproto.MethodBrainFile, nodeproto.BrainFileParams{ID: first.ID, Name: "voice.ogg", Data: []byte("hello ")}); perr != nil {
		t.Fatal(perr)
	}
	out, perr = brainCallOf(t, a, full, nodeproto.MethodBrainFile, nodeproto.BrainFileParams{ID: first.ID, Name: "voice.ogg", Data: []byte("world"), Append: true})
	if perr != nil {
		t.Fatal(perr)
	}
	f := out.(nodeproto.BrainFile)
	if got, _ := os.ReadFile(f.Path); string(got) != "hello world" || f.Size != 11 || filepath.Dir(f.Path) != run.Env["FRIDOLIN_BRAIN_INBOX"] {
		t.Errorf("file %+v holds %q", f, got)
	}

	// A new start of the same brain ends the one before.
	out, perr = brainCallOf(t, a, full, nodeproto.MethodBrainStart, start)
	if perr != nil {
		t.Fatal(perr)
	}
	second := out.(nodeproto.BrainSession)
	readFakeBrain(t, fake)
	out, _ = brainCallOf(t, a, full, nodeproto.MethodBrainStatus, nodeproto.BrainRef{ID: first.ID})
	if st := out.(nodeproto.BrainSession); st.Running {
		t.Errorf("the first session still runs: %+v", st)
	}
	if _, err := os.Stat(sessDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the first session's files stay: %v", err)
	}

	// Full access taken away ends it.
	a.stopUnapproved(nodeproto.Capabilities{Terminal: full.Terminal}, false)
	out, _ = brainCallOf(t, a, full, nodeproto.MethodBrainStatus, nodeproto.BrainRef{ID: second.ID})
	if st := out.(nodeproto.BrainSession); st.Running {
		t.Errorf("the session outlived full access: %+v", st)
	}
}

func TestBrainStopEndsTheSession(t *testing.T) {
	needsBrainSession(t)
	fake := t.TempDir()
	t.Setenv("FAKE_BRAIN_DIR", fake)
	a := &Agent{Dir: t.TempDir(), Executable: "/opt/fridolin/fridolin", AgentPaths: map[string]string{nodeproto.ProviderClaude: testExe(t)}}
	full := nodeproto.Capabilities{FullAccess: true}
	out, perr := brainCallOf(t, a, full, nodeproto.MethodBrainStart, nodeproto.BrainStartParams{Brain: "personal", Folder: t.TempDir(),
		Args: []string{"--x"}, MCPArgs: []string{"mcp"}, Token: "t", API: "http://127.0.0.1:1"})
	if perr != nil {
		t.Fatal(perr)
	}
	id := out.(nodeproto.BrainSession).ID
	readFakeBrain(t, fake)
	out, perr = brainCallOf(t, a, full, nodeproto.MethodBrainStop, nodeproto.BrainRef{ID: id})
	if perr != nil {
		t.Fatal(perr)
	}
	if st := out.(nodeproto.BrainSession); st.Running {
		t.Errorf("stopped: %+v", st)
	}
	out, _ = brainCallOf(t, a, full, nodeproto.MethodBrainStatus, nodeproto.BrainRef{ID: id})
	if st := out.(nodeproto.BrainSession); st.Running || st.Err == "" {
		t.Errorf("after stop: %+v", st)
	}
	if _, perr := brainCallOf(t, a, full, nodeproto.MethodBrainStart, nodeproto.BrainStartParams{Brain: "personal", Folder: filepath.Join(t.TempDir(), "gone"),
		Args: []string{"--x"}, Token: "t", API: "http://127.0.0.1:1"}); perr == nil || perr.Code != nodeproto.CodeNotFound {
		t.Errorf("a folder the node lacks: %v", perr)
	}
}

func mustReal(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A folder an agent that died uncleanly left behind never fails a start
// (#1027), and the agent's start removes it.
func TestBrainStartSurvivesALeftoverSessionFolder(t *testing.T) {
	needsBrainSession(t)
	fake := t.TempDir()
	t.Setenv("FAKE_BRAIN_DIR", fake)
	a := &Agent{Dir: t.TempDir(), Executable: "/opt/fridolin/fridolin", AgentPaths: map[string]string{nodeproto.ProviderClaude: testExe(t)}}
	t.Cleanup(func() { a.brainEndAll(func(*brainSession) bool { return true }) })
	for _, n := range []string{"1", "2"} {
		left := filepath.Join(a.brainsDir(), n)
		if err := os.MkdirAll(filepath.Join(left, "inbox"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(left, "token"), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	full := nodeproto.Capabilities{FullAccess: true}
	if _, perr := brainCallOf(t, a, full, nodeproto.MethodBrainStart, nodeproto.BrainStartParams{Brain: "personal", Folder: t.TempDir(),
		Args: []string{"--x"}, MCPArgs: []string{"mcp"}, Token: "t", API: "http://127.0.0.1:1"}); perr != nil {
		t.Fatalf("a start after an unclean restart: %v", perr)
	}
	readFakeBrain(t, fake)
	a.brainEndAll(func(*brainSession) bool { return true })

	a.pruneBrains()
	if _, err := os.Stat(a.brainsDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover session folders stay after the agent's start: %v", err)
	}
}

// A session whose claude exits by itself leaves neither its entry nor its
// folder and token behind (#1027).
func TestBrainSessionThatExitsIsCleanedUp(t *testing.T) {
	needsBrainSession(t)
	fake := t.TempDir()
	t.Setenv("FAKE_BRAIN_DIR", fake)
	a := &Agent{Dir: t.TempDir(), Executable: "/opt/fridolin/fridolin", AgentPaths: map[string]string{nodeproto.ProviderClaude: testExe(t)}}
	t.Cleanup(func() { a.brainEndAll(func(*brainSession) bool { return true }) })
	full := nodeproto.Capabilities{FullAccess: true}
	out, perr := brainCallOf(t, a, full, nodeproto.MethodBrainStart, nodeproto.BrainStartParams{Brain: "personal", Folder: t.TempDir(),
		Args: []string{"--x"}, MCPArgs: []string{"mcp"}, Token: "t", API: "http://127.0.0.1:1"})
	if perr != nil {
		t.Fatal(perr)
	}
	st := out.(nodeproto.BrainSession)
	run := readFakeBrain(t, fake)
	sessDir := filepath.Dir(run.Env["FRIDOLIN_BRAIN_INBOX"])
	p, err := os.FindProcess(st.PID)
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Kill()
	waitFor(t, "the ended session to be cleaned up", func() bool {
		_, err := os.Stat(sessDir)
		return a.brainSession(st.ID) == nil && errors.Is(err, os.ErrNotExist)
	})
}
