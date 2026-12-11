package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/store"
	"github.com/Icewater1337/fridolin/internal/textx"
)

// The guard of a session on a node (live_node.go): Claude Code's
// PreToolUse hook, fridolin live-guard, asks POST /brain/live/guard before
// each of the session's steps that run a command or read or write a file.
// With no sandbox around the session, this is what holds it to full
// access's rules: a command that looks destructive or touches secrets, and
// a file under a protected path (riskyCommand, protectedPaths), wait for
// the owner's yes in an approval poll, as full access's node_exec does. It
// is a tripwire against a brain talked into harm, not a sandbox: a script
// that hides what it does can pass it; the audit log keeps each command.

// liveGuardTools are the tools the hook is asked for (its matcher), and
// liveGuardHookTimeout its time in seconds, past liveGuardWait, the
// longest the guard waits for the owner's answer before it says to wait.
const (
	liveGuardTools       = "Bash|Read|Edit|MultiEdit|Write|NotebookEdit|Grep|Glob"
	liveGuardHookTimeout = 200
	liveGuardWait        = 100 * time.Second
)

// guardStep is what a tool call does, as the guard reads it: the text to
// check (a command line, or a path) and whether it may change something.
func guardStep(tool string, input json.RawMessage) (text string, command, writes bool) {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	str := func(keys ...string) string {
		var parts []string
		for _, k := range keys {
			if v, ok := in[k].(string); ok && v != "" {
				parts = append(parts, v)
			}
		}
		return strings.Join(parts, " ")
	}
	switch tool {
	case "Bash":
		return str("command"), true, true
	case "Write", "Edit", "MultiEdit":
		return str("file_path"), false, true
	case "NotebookEdit":
		return str("notebook_path"), false, true
	case "Read":
		return str("file_path"), false, false
	case "Grep":
		return str("path", "glob"), false, false
	case "Glob":
		return str("path", "pattern"), false, false
	}
	return "", false, false
}

// riskyPath is why path is one full access asks before, "" when it is not.
func riskyPath(path string) string {
	for _, p := range protectedPaths {
		if p.re.MatchString(path) {
			return "it touches " + p.name
		}
	}
	return ""
}

// guard is POST /brain/live/guard: whether the session whose token it is
// may make the call.
func (h *liveHost) guard(ctx context.Context, token string, req httpapi.LiveGuardRequest) (httpapi.LiveGuardAnswer, error) {
	s := h.byToken(token)
	if s == nil || s.nodeID == "" {
		return httpapi.LiveGuardAnswer{}, apperr.New(apperr.NotFound, "this token is no live session's on a node")
	}
	allow := httpapi.LiveGuardAnswer{Decision: "allow"}
	text, command, writes := guardStep(req.Tool, req.Input)
	if text == "" {
		return allow, nil
	}
	c, err := h.b.mcpCallerFor(token, "")
	if err != nil {
		return httpapi.LiveGuardAnswer{}, err
	}
	node := s.nodeName
	record := func(id, by, outcome string) {
		e := runEntry(c.run, audit.NodeExec)
		e.ID, e.By = id, by
		e.Detail = node + " [brain session, " + req.Tool + "]: " + textx.Truncate(text, 500)
		e.Outcome = outcome
		h.b.audit.Append(e)
	}
	if writes && h.b.locked() {
		record("", "", "refused: lockdown")
		return httpapi.LiveGuardAnswer{Decision: "deny", Reason: "The bridge is in lockdown: only reading goes ahead. Do not try another way; say so in your reply."}, nil
	}
	var why string
	if h.b.cfgs.Get().Live.Nodes.AsksBeforeRisky() {
		if command {
			why = riskyCommand(text, []string{s.folder})
		} else {
			why = riskyPath(text)
		}
	}
	if why == "" {
		if command {
			record("", "", "allowed")
		}
		return allow, nil
	}
	action := fmt.Sprintf("%s on %s: %s", req.Tool, node, textx.Truncate(text, 200))
	details := fmt.Sprintf("The live session on %s (node %s) wants to use %s:\n%s\nFull access asks you first: %s.", node, s.nodeID, req.Tool, text, why)
	key := s.brain + "\x00" + details
	h.mu.Lock()
	pending := h.guarded[key]
	h.mu.Unlock()
	a, res, err := h.b.askFirst(ctx, c, action, details, pending, max(1, int(h.guardWait/time.Second)), askAgain{
		tool: req.Tool, same: "the same call",
		audit: func(a store.Approval, outcome string) { record(a.ID, a.DecidedBy, outcome) },
	})
	if err != nil {
		return httpapi.LiveGuardAnswer{}, err
	}
	if res == nil {
		h.mu.Lock()
		delete(h.guarded, key)
		h.mu.Unlock()
		record(a.ID, a.DecidedBy, "allowed: approved")
		return allow, nil
	}
	h.mu.Lock()
	// A poll not answered in time: the approval as asked, which carries no
	// status yet, or as read again, pending.
	if a.ID != "" && (a.Status == "" || a.Status == store.ApprovalPending) {
		h.guarded[key] = a.ID
		h.mu.Unlock()
		return httpapi.LiveGuardAnswer{Decision: "deny", Reason: fmt.Sprintf(
			"This waits for the owner's yes, as full access asks before it: %s. They were asked in approval %s. Wait for it with check_approval, then make exactly the same call again: it goes ahead once approved. Do not do it another way.", why, a.ID)}, nil
	}
	delete(h.guarded, key)
	h.mu.Unlock()
	reason := "The owner did not approve it."
	if len(res.Content) > 0 && res.Content[0].Text != "" {
		reason = res.Content[0].Text
	}
	return httpapi.LiveGuardAnswer{Decision: "deny", Reason: reason + " Do not do it another way; say so in your reply."}, nil
}
