package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// A brain on its node (nodeproto/brain.go): the core runs a trusted
// brain's live session here, natively, as this machine's user, when the
// owner turned full access on here and approved it. The session is the
// same interactive Claude Code the core runs in its container, with the
// user's own Claude Code setup instead of the brain's, and no sandbox: what
// guards it is the core's PreToolUse hook (fridolin live-guard), which asks
// the owner before a step that looks destructive or touches secrets.
//
// One session per brain: a new start ends the one before. A session ends
// with brain.stop, when full access is no longer approved, and when the
// connection to the core ends, since the core then counts it gone and
// starts another.

// brainHost keeps the brain sessions.
type brainHost struct {
	mu   sync.Mutex
	sess map[string]*brainSession // by id
	n    int
}

// brainSession is one brain's session.
type brainSession struct {
	id, brain string
	dir       string // its folder in the node's state: token, MCP config, inbox
	proc      *claudecli.LiveProc
}

// brainsDir is where the sessions keep their files.
func (a *Agent) brainsDir() string { return filepath.Join(a.Dir, "brains") }

// brainCall serves the brain methods.
func (a *Agent) brainCall(eff nodeproto.Capabilities, method string, params json.RawMessage) (any, *nodeproto.Error) {
	if !eff.FullAccess {
		return nil, nodeproto.Errorf(nodeproto.CodeDenied, "full access is not approved on this node")
	}
	decode := func(v any) *nodeproto.Error {
		if err := json.Unmarshal(params, v); err != nil {
			return nodeproto.Errorf(nodeproto.CodeBadRequest, "%s params: %v", method, err)
		}
		return nil
	}
	switch method {
	case nodeproto.MethodBrainStart:
		var p nodeproto.BrainStartParams
		if e := decode(&p); e != nil {
			return nil, e
		}
		return a.brainStart(p)
	case nodeproto.MethodBrainStatus, nodeproto.MethodBrainStop:
		var p nodeproto.BrainRef
		if e := decode(&p); e != nil {
			return nil, e
		}
		s := a.brainSession(p.ID)
		if s == nil {
			// Gone: ended, or the node restarted since. The core counts it
			// ended, as it is.
			return nodeproto.BrainSession{ID: p.ID, Err: "no such session on this node"}, nil
		}
		if method == nodeproto.MethodBrainStop {
			a.brainEnd(s)
		}
		return s.view(), nil
	case nodeproto.MethodBrainFile:
		var p nodeproto.BrainFileParams
		if e := decode(&p); e != nil {
			return nil, e
		}
		return a.brainFile(p)
	}
	return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "no method %q", method)
}

func (a *Agent) brainSession(id string) *brainSession {
	a.brains.mu.Lock()
	defer a.brains.mu.Unlock()
	return a.brains.sess[id]
}

func (s *brainSession) view() nodeproto.BrainSession {
	v := nodeproto.BrainSession{ID: s.id, Brain: s.brain, PID: s.proc.PID(), Running: true, Screen: tailOf(s.proc.Screen(), 2000)}
	select {
	case <-s.proc.Done():
		v.Running, v.PID = false, 0
		v.Err = "the CLI exited"
		if err := s.proc.Err(); err != nil {
			v.Err = "the CLI exited: " + err.Error()
		}
	default:
	}
	return v
}

// brainStart starts p's session, ending the brain's session before.
func (a *Agent) brainStart(p nodeproto.BrainStartParams) (any, *nodeproto.Error) {
	// The session runs in a pseudo-terminal, which claudecli.StartLive has
	// on Unix only: refuse before any folder or token exists.
	if runtime.GOOS == "windows" {
		return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "a brain session needs a macOS or Linux node; this node runs Windows")
	}
	if err := p.Check(); err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeBadRequest, "%v", err)
	}
	// The node's own fridolin, which `fridolin node run` sets: the
	// session's MCP server and hooks.
	self := a.Executable
	if self == "" {
		return nil, nodeproto.Errorf(nodeproto.CodeUnavailable, "this node does not know its own fridolin (run it with fridolin node run)")
	}
	claude, err := a.agentPath(nodeproto.ProviderClaude)
	if err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeUnavailable, "Claude Code is not on this node: %v", err)
	}
	a.brainEndAll(func(s *brainSession) bool { return s.brain == p.Brain })

	a.brains.mu.Lock()
	a.brains.n++
	n := a.brains.n
	a.brains.mu.Unlock()
	id := fmt.Sprintf("%s-%d", p.Brain, n)
	// The session's files go in a folder of a name no earlier agent process
	// used: one that died uncleanly leaves its folders behind (pruneBrains).
	if err := os.MkdirAll(a.brainsDir(), 0o700); err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "the session's folder: %v", err)
	}
	dir, err := os.MkdirTemp(a.brainsDir(), "")
	if err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "the session's folder: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "inbox"), 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "the session's folder: %v", err)
	}
	fail := func(format string, args ...any) (any, *nodeproto.Error) {
		_ = os.RemoveAll(dir)
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, format, args...)
	}
	tokenFile := filepath.Join(dir, "token")
	if err := fsx.CreateFileAtomic(tokenFile, []byte(p.Token+"\n"), 0o600); err != nil {
		return fail("the session's token: %v", err)
	}
	api := strings.TrimSuffix(p.API, "/")
	cfg, err := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{
		"fridolin": map[string]any{"type": "stdio", "command": self, "args": p.MCPArgs,
			"env": map[string]string{"FRIDOLIN_API": api, "FRIDOLIN_BRAIN_TOKEN_FILE": tokenFile}},
	}}, "", "  ")
	if err != nil {
		return fail("the session's MCP config: %v", err)
	}
	cfgFile := filepath.Join(dir, "mcp.json")
	if err := fsx.CreateFileAtomic(cfgFile, append(cfg, '\n'), 0o600); err != nil {
		return fail("the session's MCP config: %v", err)
	}
	// Our MCP config first: --mcp-config takes every file after it up to
	// the next option, and p.Args starts with one (Check).
	args := append([]string{"--mcp-config", cfgFile}, p.Args...)
	env := append(filteredEnv(), "TERM=xterm-256color", "PATH="+brainPATH(),
		"FRIDOLIN_BIN="+self, "FRIDOLIN_API="+api, "FRIDOLIN_BRAIN_TOKEN_FILE="+tokenFile,
		"FRIDOLIN_BRAIN_ID="+p.Brain, "FRIDOLIN_BRAIN_INBOX="+filepath.Join(dir, "inbox"), "FRIDOLIN_NODE_BRAIN=1")
	for _, kv := range p.Env {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "FRIDOLIN_BIN", "FRIDOLIN_API", "FRIDOLIN_BRAIN_TOKEN_FILE", "PATH", "HOME", "CLAUDE_CONFIG_DIR":
			continue // the node's own, never the core's
		}
		env = append(env, kv)
	}
	// The core's brain, in the owner's folder, as the owner: what full
	// access is for (docs/NODES.md, "The brain on its node").
	proc, err := claudecli.StartLive(context.Background(), claudecli.Spawn{Binary: claude, Args: args, Dir: p.Folder, Env: env})
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		_ = os.RemoveAll(dir)
		return nil, nodeproto.Errorf(nodeproto.CodeNotFound, "the brain's folder %s is not on this node: %v", p.Folder, err)
	}
	if err != nil {
		return fail("starting claude: %v", err)
	}
	s := &brainSession{id: id, brain: p.Brain, dir: dir, proc: proc}
	a.brains.mu.Lock()
	if a.brains.sess == nil {
		a.brains.sess = map[string]*brainSession{}
	}
	a.brains.sess[id] = s
	a.brains.mu.Unlock()
	a.logf("brain %s: its session %s started here (pid %d)", p.Brain, id, proc.PID())
	go func() {
		<-proc.Done()
		a.logf("brain %s: its session %s ended (%v)", p.Brain, id, proc.Err())
		// Ended by itself: its entry, token and inbox go, unless brainEnd
		// or a new start took it out already.
		a.brains.mu.Lock()
		mine := a.brains.sess[id] == s
		if mine {
			delete(a.brains.sess, id)
		}
		a.brains.mu.Unlock()
		if mine {
			if err := os.RemoveAll(dir); err != nil {
				a.logf("brain %s: removing session %s's files: %v", p.Brain, id, err)
			}
		}
	}()
	return s.view(), nil
}

// pruneBrains removes the session folders an earlier agent process left
// behind when it died uncleanly: a session never outlives its agent, and
// a folder holds only the agent's own per-session files (token, mcp.json,
// and the inbox of copies the core sent), as brainEnd removes them too.
func (a *Agent) pruneBrains() {
	if a.Dir == "" {
		return
	}
	if err := os.RemoveAll(a.brainsDir()); err != nil {
		a.logf("node: removing the brain sessions' leftover files: %v", err)
	}
}

// brainEnd ends s and removes its files.
func (a *Agent) brainEnd(s *brainSession) {
	s.proc.Kill()
	<-s.proc.Done()
	a.brains.mu.Lock()
	delete(a.brains.sess, s.id)
	a.brains.mu.Unlock()
	if err := os.RemoveAll(s.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.logf("brain %s: removing session %s's files: %v", s.brain, s.id, err)
	}
}

// brainEndAll ends the sessions that match.
func (a *Agent) brainEndAll(match func(*brainSession) bool) {
	a.brains.mu.Lock()
	var end []*brainSession
	for _, s := range a.brains.sess {
		if match(s) {
			end = append(end, s)
		}
	}
	a.brains.mu.Unlock()
	for _, s := range end {
		a.brainEnd(s)
	}
}

// brainFile writes part of a file into a session's inbox.
func (a *Agent) brainFile(p nodeproto.BrainFileParams) (any, *nodeproto.Error) {
	if err := p.CheckName(); err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeBadRequest, "%v", err)
	}
	s := a.brainSession(p.ID)
	if s == nil {
		return nil, nodeproto.Errorf(nodeproto.CodeNotFound, "no session %s on this node", p.ID)
	}
	// Within the inbox, whatever the name: os.Root refuses a way out,
	// a symlink's included.
	inbox := filepath.Join(s.dir, "inbox")
	root, err := os.OpenRoot(inbox)
	if err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "the session's inbox: %v", err)
	}
	defer root.Close()
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if p.Append {
		flags = os.O_WRONLY | os.O_APPEND
	}
	f, err := root.OpenFile(p.Name, flags, 0o600)
	if err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "%s: %v", p.Name, err)
	}
	_, werr := f.Write(p.Data)
	fi, serr := f.Stat()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "%s: %v", p.Name, err)
	}
	return nodeproto.BrainFile{Path: filepath.Join(inbox, p.Name), Size: fi.Size()}, nil
}

// brainPATH is the session's PATH: the node's, after the places a user's
// tools are in that a service's PATH lacks (Homebrew, ~/.local/bin).
func brainPATH() string {
	dirs := []string{"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin"}
	if home, err := homeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	for _, d := range filepath.SplitList(envValue("PATH")) {
		if d != "" && !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	return strings.Join(dirs, string(filepath.ListSeparator))
}

// tailOf is the last n bytes of s.
func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
