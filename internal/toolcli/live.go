package toolcli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/mcp"
)

// liveMCPInstructions go to the model of a live session with initialize.
const liveMCPInstructions = "Fridolin's own tools for this session, and its messages. Each message from the bridge arrives as a <channel source=\"fridolin\"> block holding the new message and what you need to answer it, exactly as a one-off run would be told. Answer in your final reply, as you would there: the bridge sends it to the chat when your turn ends. Nothing else you write reaches the chat. Which tools you have depends on your brain and what it is granted, and the bridge decides that, not what this list shows: some tools are listed only by name until you load them with ToolSearch, so before you tell the person something cannot be done, check the tool list and ToolSearch, and name the tool or rule that blocks it."

// liveEvent is a message for the session, as GET /brain/live/next has it
// (claudecli.LiveEvent), and Claude Code's channel notification takes it:
// "content" is the text, each "meta" key an attribute of the <channel> tag.
type liveEvent struct {
	Content string            `json:"content"`
	Meta    map[string]string `json:"meta,omitempty"`
}

// liveWait is how long one request for the next event waits at the bridge.
const liveWait = 25 * time.Second

// pumpLive asks the bridge for the session's events and passes each to out
// as a channel notification, until ctx ends. A bridge that cannot be
// reached is asked again after a second.
func pumpLive(ctx context.Context, c *brainClient, out chan<- mcp.Notification, logf func(string, ...any)) {
	for ctx.Err() == nil {
		ev, ok, err := nextLive(ctx, c)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				logf("fridolin mcp: asking the bridge for the next message: %v", err)
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
				}
			}
		case ok:
			// Claude Code takes the text as "content" and each "meta" key as
			// an attribute of the <channel> tag.
			select {
			case out <- mcp.Notification{Method: "notifications/claude/channel", Params: ev}:
			case <-ctx.Done():
			}
		}
	}
}

// nextLive is one GET /brain/live/next; ok is false for 204, no event yet.
func nextLive(ctx context.Context, c *brainClient) (ev liveEvent, ok bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/brain/live/next?wait=%d", c.base, int(liveWait/time.Second)), nil)
	if err != nil {
		return ev, false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return ev, false, fmt.Errorf("the bridge is not reachable at %s: %w", c.base, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return ev, false, nil
	case http.StatusOK:
		return ev, true, json.NewDecoder(io.LimitReader(resp.Body, mcp.MaxLine)).Decode(&ev)
	}
	return ev, false, fmt.Errorf("the bridge answered %s", resp.Status)
}

// LiveTurnEnd is `fridolin live-turn-end`, the Stop and StopFailure hook of
// a live session: Claude Code runs it when the model has finished a turn,
// or when the turn ended on an API error (StopFailure), with the hook's
// JSON on stdin, and it tells the bridge the turn's last text, which is the
// answer, the API error for a StopFailure, and the last turn the model
// read, which says whose answer it is. A
// hook that fails must not hold the session up, so it only says why on
// stderr.
func LiveTurnEnd(ctx context.Context, stdin io.Reader, t IO) int {
	var hook struct {
		Event      string `json:"hook_event_name"`
		Text       string `json:"last_assistant_message"`
		Transcript string `json:"transcript_path"`
		Error      string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(stdin, 16<<20)).Decode(&hook); err != nil {
		fmt.Fprintf(t.Stderr, "fridolin live-turn-end: reading the hook's input: %v\n", err)
		return 1
	}
	c, err := BrainClientFor(t)
	if err != nil {
		fmt.Fprintf(t.Stderr, "fridolin live-turn-end: %v\n", err)
		return 1
	}
	// Without a turn the bridge takes the text for late output: it still
	// reaches the chat, and never answers a message the model did not read.
	turn, err := lastLiveTurn(hook.Transcript)
	if err != nil {
		fmt.Fprintf(t.Stderr, "fridolin live-turn-end: reading the transcript: %v\n", err)
	}
	body := map[string]any{"text": hook.Text, "turn": turn, "beats": true}
	if hook.Event == "StopFailure" {
		body["error"] = cmp.Or(hook.Error, "unknown")
	}
	var out struct{}
	if err := c.call(ctx, http.MethodPost, "/brain/live/turn-end", body, &out); err != nil {
		fmt.Fprintf(t.Stderr, "fridolin live-turn-end: %v\n", err)
		return 1
	}
	return 0
}

// LiveBeat is `fridolin live-beat`, the hook that tells the bridge what a
// live session is at: a prompt went in, a tool call starts, a batch of them
// is over. With that the bridge tells a turn that waits for Claude from one
// that runs a long command. Claude Code runs it in the background, so it
// takes its time to get through: a start the bridge misses would make a
// long command look like a call that hangs.
func LiveBeat(ctx context.Context, stdin io.Reader, t IO) int {
	var hook struct {
		Event string `json:"hook_event_name"`
		Tool  string `json:"tool_name"`
		ID    string `json:"tool_use_id"`
		Agent string `json:"agent_id"`
		Calls []struct {
			ID string `json:"tool_use_id"`
		} `json:"tool_calls"`
	}
	// A PostToolBatch holds what its tools returned.
	if err := json.NewDecoder(io.LimitReader(stdin, 64<<20)).Decode(&hook); err != nil {
		fmt.Fprintf(t.Stderr, "fridolin live-beat: reading the hook's input: %v\n", err)
		return 1
	}
	c, err := BrainClientFor(t)
	if err != nil {
		fmt.Fprintf(t.Stderr, "fridolin live-beat: %v\n", err)
		return 1
	}
	c.http.Timeout = 10 * time.Second
	var ids []string
	if hook.ID != "" {
		ids = append(ids, hook.ID)
	}
	for _, call := range hook.Calls {
		ids = append(ids, call.ID)
	}
	body := map[string]any{"event": hook.Event, "tool": hook.Tool, "ids": ids, "agent": hook.Agent}
	for try := range 3 {
		if try > 0 {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return 1
			}
		}
		var out struct{}
		if err = c.call(ctx, http.MethodPost, "/brain/live/beat", body, &out); err == nil {
			return 0
		}
	}
	fmt.Fprintf(t.Stderr, "fridolin live-beat: %v\n", err)
	return 1
}

// LiveGuard is `fridolin live-guard`, the PreToolUse hook of a live session
// that runs on a node (docs/NODES.md, "The brain on its node"): Claude Code
// runs it before each call of a tool its matcher names, with the hook's
// JSON on stdin, and it asks the bridge whether the call may go ahead,
// which may wait for the owner's yes. It answers with the hook's JSON on
// stdout. With no sandbox around the session, a guard that cannot ask the
// bridge refuses: the call does not go ahead unchecked.
func LiveGuard(ctx context.Context, stdin io.Reader, t IO) int {
	deny := func(reason string) int {
		writeGuardDecision(t.Stdout, "deny", reason)
		return 0
	}
	var hook struct {
		Tool  string          `json:"tool_name"`
		Input json.RawMessage `json:"tool_input"`
	}
	if err := json.NewDecoder(io.LimitReader(stdin, 16<<20)).Decode(&hook); err != nil {
		return deny("Fridolin's guard could not read this call (" + err.Error() + "), so it does not go ahead.")
	}
	c, err := BrainClientFor(t)
	if err != nil {
		return deny("Fridolin's guard cannot reach the bridge (" + err.Error() + "), so this call does not go ahead. Say so in your reply.")
	}
	// The owner may take a while to answer a poll: the bridge waits for
	// them up to a little less than the hook's own time.
	c.http.Timeout = 190 * time.Second
	var out struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := c.call(ctx, http.MethodPost, "/brain/live/guard", map[string]any{"tool_name": hook.Tool, "tool_input": hook.Input}, &out); err != nil {
		return deny("Fridolin's guard could not check this call (" + err.Error() + "), so it does not go ahead. Say so in your reply.")
	}
	if out.Decision != "allow" {
		return deny(out.Reason)
	}
	// Nothing to say: the call goes on as it would without the hook, held
	// to the user's own permission rules. An "allow" would skip those.
	return 0
}

// writeGuardDecision writes a PreToolUse hook's answer.
func writeGuardDecision(w io.Writer, decision, reason string) {
	out := map[string]any{"hookEventName": "PreToolUse", "permissionDecision": decision}
	if reason != "" {
		out["permissionDecisionReason"] = reason
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"hookSpecificOutput": out})
}

// liveTag is the opening of the <channel> block Claude Code wraps a message
// of the bridge's in, as the start of what the model is given. A message's
// own text cannot pass for it, nor can a tool's result, which is no text.
var liveTag = regexp.MustCompile(`^\s*<channel source="fridolin"[^>]*\sturn="([^"]*)"`)

// lastLiveTurn is the "turn" of the last message in the session's transcript
// that the model was given, "" without one. A message that comes while the
// model works is at first only a "queue-operation" line, which does not
// count: it becomes a "user" line when a turn starts with it, or a
// "queued_command" attachment when the running turn takes it in.
func lastLiveTurn(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var turn string
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if bytes.Contains(line, []byte("channel source=")) {
			if t, ok := liveTurnOf(line); ok {
				turn = t
			}
		}
		if err == io.EOF {
			return turn, nil
		}
		if err != nil {
			return turn, err
		}
	}
}

// liveTurnOf is the turn of a line of the transcript that gave the model a
// message of the bridge's. A line that does not parse is one being written.
func liveTurnOf(line []byte) (string, bool) {
	var rec struct {
		Type    string `json:"type"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		Attachment struct {
			Type   string          `json:"type"`
			Prompt json.RawMessage `json:"prompt"`
		} `json:"attachment"`
	}
	if json.Unmarshal(line, &rec) != nil {
		return "", false
	}
	var given json.RawMessage
	switch {
	case rec.Type == "user":
		given = rec.Message.Content
	case rec.Type == "attachment" && rec.Attachment.Type == "queued_command":
		given = rec.Attachment.Prompt
	default:
		return "", false
	}
	var text string
	if json.Unmarshal(given, &text) != nil {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(given, &blocks) != nil {
			return "", false
		}
		var texts []string
		for _, b := range blocks {
			if b.Type == "text" {
				texts = append(texts, b.Text)
			}
		}
		text = strings.Join(texts, "\n")
	}
	m := liveTag.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return m[1], true
}
