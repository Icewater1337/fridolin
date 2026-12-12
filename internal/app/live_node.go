package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
	"github.com/Icewater1337/fridolin/internal/sandbox"
)

// The brain on its node (docs/NODES.md, "The brain on its node"): a brain
// that nodes.brain_hosts names, and that is trusted with full access, has
// its live session run on that node, natively, as the node's user, with
// the whole home folder and that user's own Claude Code setup, instead of
// in this container. The node starts the same interactive Claude Code
// (nodeproto.MethodBrainStart), which reaches the brain API over the
// tailnet with the session's token: the tailnet listener serves /brain/ to
// such a token alone (remoteBrainAPIHandler). What stands in for the
// sandbox is a PreToolUse hook, fridolin live-guard, which asks the owner
// before a step that looks destructive or touches secrets (liveHost.guard).
// While the node cannot take the session (offline, full access not
// approved, the core off the tailnet), it runs here as before, and its
// first turn says so.

// liveProcess is what a live session runs in: a CLI here
// (claudecli.LiveProc) or on a node (nodeLive).
type liveProcess interface {
	PID() int
	Done() <-chan struct{}
	Kill()
	Screen() string
}

// liveNodePoll is how often the core reads a session on a node, and
// liveNodeMisses how many reads in a row may fail before it counts the
// session gone.
const (
	liveNodePoll   = 5 * time.Second
	liveNodeMisses = 3
)

// nodeLive is a session on a node.
type nodeLive struct {
	b        *App
	node, id string // the node's id, the session's id there
	name     string // the node's name, for the log

	done chan struct{}
	once sync.Once

	mu     sync.Mutex
	screen string
}

func (p *nodeLive) PID() int              { return 0 } // not this machine's
func (p *nodeLive) Done() <-chan struct{} { return p.done }

func (p *nodeLive) Screen() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.screen
}

func (p *nodeLive) finish() { p.once.Do(func() { close(p.done) }) }

// Kill ends the session on the node in the background: it is called with
// liveHost.mu held.
func (p *nodeLive) Kill() {
	select {
	case <-p.done:
		return
	default:
	}
	p.finish()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := p.b.nodes.Call(ctx, p.node, nodeproto.MethodBrainStop, nodeproto.BrainRef{ID: p.id}, nil); err != nil {
			log.Printf("live session %s on %s: stopping it: %v", p.id, p.name, err)
		}
	}()
}

// watch reads the session until it is gone: ended on the node, or out of
// reach for liveNodeMisses reads in a row.
func (p *nodeLive) watch(ctx context.Context) {
	t := time.NewTicker(liveNodePoll)
	defer t.Stop()
	misses := 0
	for {
		select {
		case <-ctx.Done():
			p.Kill()
			return
		case <-p.done:
			return
		case <-t.C:
		}
		var st nodeproto.BrainSession
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := p.b.nodes.Call(rctx, p.node, nodeproto.MethodBrainStatus, nodeproto.BrainRef{ID: p.id}, &st)
		cancel()
		if err != nil {
			if misses++; misses >= liveNodeMisses {
				log.Printf("live session %s on %s: out of reach (%v): counting it gone", p.id, p.name, err)
				p.finish()
				return
			}
			continue
		}
		misses = 0
		p.mu.Lock()
		if st.Screen != "" {
			p.screen = st.Screen
		}
		p.mu.Unlock()
		if !st.Running {
			log.Printf("live session %s on %s ended: %s", p.id, p.name, st.Err)
			p.finish()
			return
		}
	}
}

// liveHostNode is the node the brain's live session is to run on, when
// nodes.brain_hosts names one and it can take the session now; otherwise
// why not, "" when none is named.
func (b *App) liveHostNode(brainID string) (nodes.View, string) {
	if b != nil && b.hooks.liveHostNode != nil {
		return b.hooks.liveHostNode(brainID)
	}
	if b == nil || b.nodes == nil || b.cfgs == nil {
		return nodes.View{}, ""
	}
	name := b.cfgs.Get().Live.Nodes.BrainHost(brainID)
	if name == "" {
		return nodes.View{}, ""
	}
	views, err := b.nodes.Views()
	if err != nil {
		return nodes.View{}, err.Error()
	}
	i := slices.IndexFunc(views, func(v nodes.View) bool { return v.Name == name || v.ID == name })
	switch {
	case i < 0:
		return nodes.View{}, "there is no node " + name
	case !views[i].Online:
		return nodes.View{}, name + " is offline"
	case views[i].Device != nodeproto.DeviceApproved || !views[i].Effective.Allows(nodeproto.MethodBrainStart):
		return nodes.View{}, name + " does not grant full access (fridolin node full-access on there, and the owner's approval), or runs a fridolin too old for it"
	case b.tailnetDashboardURL() == "":
		return nodes.View{}, "the core is not on the tailnet, where the node reaches its brain API"
	}
	return views[i], ""
}

// liveHostKey is what of the brain's host goes into a session's
// fingerprint: the node it would run on now, so that a session moves
// there once the node can take it, and back when the name changes.
func (b *App) liveHostKey(brainID string) string {
	v, why := b.liveHostNode(brainID)
	if v.Node != nil {
		return "node " + v.ID
	}
	if why != "" {
		return "here"
	}
	return ""
}

// startOnNode starts the session of s on node v (launchOnNode).
func (h *liveHost) startOnNode(r *commandRunner, spec brain.RunSpec, s *liveSession, v nodes.View) error {
	if f := h.b.hooks.liveStartOnNode; f != nil {
		return f(h, r, spec, s, v)
	}
	return h.launchOnNode(r, spec, s, v)
}

// launchOnNode starts the session of s on node v.
func (h *liveHost) launchOnNode(r *commandRunner, spec brain.RunSpec, s *liveSession, v nodes.View) error {
	st := spec.Settings
	if r.hooks == nil || r.hooks.RunEnv == nil {
		return errors.New("the brain API is off")
	}
	run := runInfoFor(spec.ID, spec.Message)
	run.Live, run.Node = true, v.Name
	access := r.hooks.RunEnv(run)
	if access.Token == "" || len(access.MCPCommand) < 2 {
		access.Done()
		return errors.New("the brain API has no token or tools for the session (the HTTP server is off, or the bridge has no binary)")
	}
	// The user's own Claude Code setup on the node: no --setting-sources
	// or --strict-mcp-config, and no MCP config of the brain's folder,
	// which the CLI finds there itself.
	opts := cliOptionsOf(st)
	opts.InheritUser = true
	args := claudecli.LiveArgs(opts, "", "")
	args = append(args, "--settings", liveNodeSettings(spec.Dir))
	args = append(args, "--dangerously-load-development-channels", "server:"+mcpServerName)
	var env []string
	if st.Zone != nil {
		env = zoneEnv(st.Zone.String())
	}
	params := nodeproto.BrainStartParams{Brain: spec.ID, Folder: spec.Dir, Args: args, MCPArgs: access.MCPCommand[1:], Env: env,
		Token: access.Token, API: strings.TrimSuffix(h.b.tailnetDashboardURL(), "/")}
	ctx, cancel := context.WithTimeout(h.ctx, 2*time.Minute)
	defer cancel()
	spec.BeforeStart()
	var out nodeproto.BrainSession
	if err := h.b.nodes.Call(ctx, v.ID, nodeproto.MethodBrainStart, params, &out); err != nil {
		access.Done()
		return fmt.Errorf("starting it on %s: %w", v.Name, err)
	}
	log.Printf("brain %s: the live session's CLI started on %s (session %s, pid %d there)", spec.ID, v.Name, out.ID, out.PID)
	proc := &nodeLive{b: h.b, node: v.ID, id: out.ID, name: v.Name, done: make(chan struct{}), screen: out.Screen}
	h.mu.Lock()
	s.access, s.proc, s.nodeID, s.nodeName, s.nodeSession, s.folder = access, proc, v.ID, v.Name, out.ID, spec.Dir
	h.token[access.Token] = s
	stopped := s.stopped
	h.mu.Unlock()
	h.wg.Go(func() { proc.watch(h.ctx) })
	h.wg.Go(func() { h.watch(s) })
	if stopped {
		proc.Kill()
		return errLiveStopped
	}
	return nil
}

// errLiveStopped is a session stopped while it started on its node, which
// does not start here instead.
var errLiveStopped = errors.New("stopped while it started")

// liveNodeSettings are the --settings of a session on a node: the Stop hook
// that brings each turn's answer, the PreToolUse hook that asks the owner
// before a risky step (fridolin live-guard), no warning about the
// permissions it runs without, and the instructions of the folders above
// the brain's skipped as here. The user's own memory (~/.claude/CLAUDE.md)
// stays: the session runs with the user's setup.
func liveNodeSettings(dir string) string {
	var excludes []string
	for d := filepath.Dir(filepath.Clean(AbsPath(dir))); ; d = filepath.Dir(d) {
		for _, name := range sandbox.InstructionFiles() {
			excludes = append(excludes, filepath.Join(globEscape(d), name))
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	data, err := json.Marshal(map[string]any{
		"claudeMdExcludes":                  excludes,
		"skipDangerousModePermissionPrompt": true,
		"hooks": map[string]any{
			"Stop": []any{map[string]any{"hooks": []any{
				map[string]any{"type": "command", "command": `"$FRIDOLIN_BIN" live-turn-end`, "timeout": 30},
			}}},
			"PreToolUse": []any{map[string]any{"matcher": liveGuardTools, "hooks": []any{
				map[string]any{"type": "command", "command": `"$FRIDOLIN_BIN" live-guard`, "timeout": liveGuardHookTimeout},
			}}},
		},
	})
	if err != nil {
		return ""
	}
	return string(data)
}

// liveNodeNote opens the first turn of a session: where it runs.
func liveNodeNote(s *liveSession) string {
	if s.nodeID != "" {
		return "<host_rule>\nThis session runs on " + s.nodeName + ", natively, as the owner's user: there is no sandbox. You see the whole home folder and run with the owner's own Claude Code setup (their skills, plugins and MCP servers). Fridolin's tools (mcp__fridolin__*, \"$FRIDOLIN_BIN\") reach the core over the tailnet as before. Files that come with a message are copied into this session's inbox on " + s.nodeName + " first: the paths in \"files\" are those. A step that looks destructive or touches secrets (sudo, rm -r, ~/.ssh, credentials, Fridolin's own data) waits for the owner's yes through a hook that asks them: when the hook says it waits, wait with check_approval for the approval it names, then make exactly the same call again. Never try to get around it another way.\n</host_rule>\n\n"
	}
	if s.hostNote != "" {
		return "<host_rule>\nThis session runs sandboxed in the core's container, not on the owner's machine: " + s.hostNote + ". Your own shell sees only your folder and what the sandbox allows; reach the rest of the machine with node_exec and node terminals, where you have full access.\n</host_rule>\n\n"
	}
	return ""
}

// nodeTurnPrompt is the prompt of a turn of a session on a node: the files
// that came with the message copied into its inbox there, and their paths
// in the prompt swapped for those.
func (h *liveHost) nodeTurnPrompt(ctx context.Context, s *liveSession, spec brain.RunSpec, prompt string) string {
	for _, path := range spec.Message.Media {
		there, err := h.copyToNode(ctx, s, path)
		if err != nil {
			log.Printf("brain %s: copying %s to %s: %v", spec.ID, filepath.Base(path), s.nodeName, err)
			prompt += fmt.Sprintf("\n\n(The file %s could not be copied to %s: %v. Say so in your reply.)", filepath.Base(path), s.nodeName, err)
			continue
		}
		prompt = strings.ReplaceAll(prompt, path, there)
	}
	return prompt
}

// copyToNode puts the file at path into the inbox of s on its node, in
// parts of nodeproto.MaxBrainFileChunk, and returns where it is there.
func (h *liveHost) copyToNode(ctx context.Context, s *liveSession, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return sendInParts(f, func(data []byte, appendPart bool) (string, error) {
		var out nodeproto.BrainFile
		p := nodeproto.BrainFileParams{ID: s.nodeSession, Name: filepath.Base(path), Data: data, Append: appendPart}
		err := h.b.nodes.Call(ctx, s.nodeID, nodeproto.MethodBrainFile, p, &out)
		return out.Path, err
	})
}

// sendInParts hands what r holds to send in parts of
// nodeproto.MaxBrainFileChunk, at least one, and returns where the last
// part went. A read that fails fails the copy, so that nobody is handed a
// file cut short; the part on the node stays in the session's inbox, which
// goes with the session.
func sendInParts(r io.Reader, send func(data []byte, appendPart bool) (string, error)) (string, error) {
	buf := make([]byte, nodeproto.MaxBrainFileChunk)
	var there string
	for part := 0; ; part++ {
		n, rerr := io.ReadFull(r, buf)
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return "", rerr
		}
		if n == 0 && part > 0 {
			break
		}
		var err error
		if there, err = send(buf[:n], part > 0); err != nil {
			return "", err
		}
		if rerr != nil {
			break
		}
	}
	return there, nil
}
