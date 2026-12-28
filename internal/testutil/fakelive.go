package testutil

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// fakeLive plays an interactive Claude Code given a channel server
// (--dangerously-load-development-channels), as the bridge's live
// sessions start it: it shows the development-channels dialog and waits
// for Enter, starts the "fridolin" MCP server of its --mcp-config, and
// answers each channel notification as the one-off fake answers a prompt,
// "echo:<dir>:<from> says: <text>" (a check, "READY"), by writing the
// message to a transcript as the real CLI does when the model reads it and
// running the Stop hook of its --settings with the answer as
// last_assistant_message and that transcript as transcript_path.
//
// FRIDOLIN_FAKE_LIVE_LOG gets one JSON line per start and per message
// (args, content, pid, and the gh login it sees: ghLogin, with the status
// FRIDOLIN_FAKE_GH_API, a fake GitHub, answers it: ghStatus);
// FRIDOLIN_FAKE_LIVE_DEAF=1 makes it ignore every
// notification, as a CLI with channels off would; FRIDOLIN_FAKE_LIVE_EXIT_ON
// makes it exit at a message holding that text, before it answers;
// FRIDOLIN_FAKE_LIVE_HANG_ON makes it sit a minute on a message holding
// that text; FRIDOLIN_FAKE_LIVE_LATE_ON makes it, after answering a message
// holding that text, end another turn of its own a moment later, as a
// background task that finishes after its turn does ("later: <message>");
// FRIDOLIN_FAKE_LIVE_FAIL_ON makes a message holding that text ("*": every
// message) end on an API error, running the StopFailure hook of its
// --settings instead of Stop, with FRIDOLIN_FAKE_LIVE_FAIL_ERROR as its
// error (default server_error); FRIDOLIN_FAKE_LIVE_SCREEN_FAIL_ON does the
// same but runs no hook, only showing "API Error: …" on its screen, as a
// CLI that does not run StopFailure for that error; FRIDOLIN_FAKE_LIVE_STALL_ON makes a call to Claude hang at a message
// holding that text, unless it is told that it starts over ("*": at every
// message, also then): no answer, no hook; FRIDOLIN_FAKE_LIVE_TOOL_ON
// makes a message holding that text run a tool for
// FRIDOLIN_FAKE_LIVE_TOOL_MS before it answers, with the hooks around it;
// FRIDOLIN_FAKE_LIVE_NO_DIALOG=1 never shows the dialog nor waits for the
// key; FRIDOLIN_FAKE_MCP steps play on a message holding #mcp, as in the
// one-off fake.
func fakeLive(args []string) {
	logLine := func(v map[string]any) {
		path := os.Getenv("FRIDOLIN_FAKE_LIVE_LOG")
		if path == "" {
			return
		}
		v["pid"] = os.Getpid()
		line, _ := json.Marshal(v)
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintf(f, "%s\n", line)
			f.Close()
		}
	}
	logLine(map[string]any{"event": "start", "args": args, "brain": os.Getenv("FRIDOLIN_BRAIN_ID"), "gh_config_dir": os.Getenv("GH_CONFIG_DIR")})
	if os.Getenv("FRIDOLIN_FAKE_LIVE_NO_DIALOG") != "1" {
		fmt.Print("WARNING: Loading development channels\r\n\r\n 1. I am using this for local development\r\n 2. Exit\r\n\r\nEnter to confirm\r\n")
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			os.Exit(1)
		}
	}
	server, err := fakeMCPServer(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cmd := exec.Command(server.Command, server.Args...)
	cmd.Env = append(os.Environ(), "FRIDOLIN_TEST_RUN_MAIN=1")
	for k, v := range server.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stderr = os.Stderr
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	send := func(v map[string]any) {
		v["jsonrpc"] = "2.0"
		data, _ := json.Marshal(v)
		_, _ = stdin.Write(append(data, '\n'))
	}
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "fake-claude", "version": "1"}}})
	hook, failHook := stopHook(args, "Stop"), stopHook(args, "StopFailure")
	holds := func(msg, env string) bool {
		on := os.Getenv(env)
		return on != "" && (on == "*" || strings.Contains(msg, on))
	}
	// In the session's config dir, as the real one, which the test cleans up.
	transcript := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), fmt.Sprintf("fake-live-%d.jsonl", os.Getpid()))
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var m struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Content string            `json:"content"`
				Meta    map[string]string `json:"meta"`
			} `json:"params"`
			Result struct {
				Capabilities struct {
					Experimental map[string]any `json:"experimental"`
				} `json:"capabilities"`
			} `json:"result"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.ID == 1 {
			if _, ok := m.Result.Capabilities.Experimental["claude/channel"]; !ok {
				fmt.Fprintln(os.Stderr, "the server did not declare claude/channel")
				os.Exit(1)
			}
			send(map[string]any{"method": "notifications/initialized"})
			send(map[string]any{"id": 2, "method": "tools/list", "params": map[string]any{}})
			continue
		}
		if m.Method != "notifications/claude/channel" || os.Getenv("FRIDOLIN_FAKE_LIVE_DEAF") == "1" {
			continue
		}
		content := m.Params.Content
		writeTranscript(transcript, m.Params.Meta["kind"], m.Params.Meta["turn"], content)
		gh := ghLogin()
		logLine(map[string]any{"event": "message", "kind": m.Params.Meta["kind"], "turn": m.Params.Meta["turn"], "content": content, "gh": gh, "gh_status": ghStatus(gh)})
		if log := os.Getenv("FRIDOLIN_FAKE_PROMPT_LOG"); log != "" {
			if f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				fmt.Fprintf(f, "%s\n%s\n", PromptMark, content)
				f.Close()
			}
		}
		answer := "READY"
		if m.Params.Meta["kind"] == "message" {
			msg := NewMessage(content)
			if on := os.Getenv("FRIDOLIN_FAKE_LIVE_EXIT_ON"); on != "" && strings.Contains(msg, on) {
				os.Exit(1)
			}
			if on := os.Getenv("FRIDOLIN_FAKE_LIVE_HANG_ON"); on != "" && strings.Contains(msg, on) {
				time.Sleep(time.Minute)
			}
			if holds(msg, "FRIDOLIN_FAKE_LIVE_STALL_ON") && (os.Getenv("FRIDOLIN_FAKE_LIVE_STALL_ON") == "*" || !strings.Contains(content, "<second_try>")) {
				time.Sleep(time.Minute)
			}
			if holds(msg, "FRIDOLIN_FAKE_LIVE_TOOL_ON") {
				runHook(stopHook(args, "PreToolUse"), map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_use_id": "toolu_1"})
				d, _ := time.ParseDuration(os.Getenv("FRIDOLIN_FAKE_LIVE_TOOL_MS") + "ms")
				time.Sleep(d)
				runHook(stopHook(args, "PostToolBatch"), map[string]any{"hook_event_name": "PostToolBatch", "tool_calls": []any{map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_1"}}})
			}
			if ms := os.Getenv("FRIDOLIN_FAKE_SLEEP_MS"); ms != "" {
				d, _ := time.ParseDuration(ms + "ms")
				time.Sleep(d)
			}
			wd, _ := os.Getwd()
			answer = fmt.Sprintf("live%s:%s:%s", m.Params.Meta["turn"], wd, msg)
			if steps := os.Getenv("FRIDOLIN_FAKE_MCP"); steps != "" && strings.Contains(msg, FakeMCPTrigger) {
				answer += fakeMCP(args, msg, steps)
			}
		}
		if m.Params.Meta["kind"] == "message" {
			msg := NewMessage(content)
			if holds(msg, "FRIDOLIN_FAKE_LIVE_SCREEN_FAIL_ON") {
				fmt.Print("\r\n  ⎿  API\x1b[1CError: The response stopped arriving. The response above may be incomplete.\r\n\r\n> ")
				continue
			}
			if holds(msg, "FRIDOLIN_FAKE_LIVE_FAIL_ON") {
				if failHook != "" {
					runHook(failHook, map[string]any{"hook_event_name": "StopFailure", "error": cmp.Or(os.Getenv("FRIDOLIN_FAKE_LIVE_FAIL_ERROR"), "server_error"), "last_assistant_message": "API Error: The response stopped arriving.", "transcript_path": transcript})
				}
				continue
			}
		}
		if hook == "" {
			continue
		}
		runStop(hook, transcript, answer)
		if on := os.Getenv("FRIDOLIN_FAKE_LIVE_LATE_ON"); on != "" && m.Params.Meta["kind"] == "message" {
			if msg := NewMessage(content); strings.Contains(msg, on) {
				go func() {
					time.Sleep(300 * time.Millisecond)
					runStop(hook, transcript, "later: "+msg)
				}()
			}
		}
	}
}

// ghLogin is the token gh would use: the oauth_token in
// $GH_CONFIG_DIR/hosts.yml, "" without one.
func ghLogin() string {
	dir := os.Getenv("GH_CONFIG_DIR")
	if dir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, "hosts.yml"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if tok, ok := strings.CutPrefix(strings.TrimSpace(line), "oauth_token: "); ok {
			return tok
		}
	}
	return ""
}

// ghStatus is the status FRIDOLIN_FAKE_GH_API answers a request made with
// tok, which tells whether the token is live; 0 without either.
func ghStatus(tok string) int {
	api := os.Getenv("FRIDOLIN_FAKE_GH_API")
	if api == "" || tok == "" {
		return 0
	}
	req, err := http.NewRequest("GET", api+"/installation/repositories", nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// writeTranscript adds the message the model reads to the transcript.
func writeTranscript(path, kind, turn, content string) {
	line, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": fmt.Sprintf("<channel source=%q kind=%q turn=%q>\n%s\n</channel>", "fridolin", kind, turn, content)}})
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintf(f, "%s\n", line)
		f.Close()
	}
}

// runStop runs the Stop hook with answer as the turn's last message.
func runStop(hook, transcript, answer string) {
	runHook(hook, map[string]any{"hook_event_name": "Stop", "last_assistant_message": answer, "transcript_path": transcript})
}

// runHook runs hook with input as its JSON on stdin.
func runHook(hook string, input map[string]any) {
	body, _ := json.Marshal(input)
	h := exec.Command("sh", "-c", hook)
	h.Env = append(os.Environ(), "FRIDOLIN_TEST_RUN_MAIN=1")
	h.Stdin = strings.NewReader(string(body))
	h.Stderr = os.Stderr
	if err := h.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "the", input["hook_event_name"], "hook failed:", err)
	}
}

// stopHook is the command of the first hook of event (Stop, PreToolUse, …)
// in the --settings argument.
func stopHook(args []string, event string) string {
	i := slices.Index(args, "--settings")
	if i < 0 || i+1 >= len(args) {
		return ""
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal([]byte(args[i+1]), &s) != nil || len(s.Hooks[event]) == 0 || len(s.Hooks[event][0].Hooks) == 0 {
		return ""
	}
	return s.Hooks[event][0].Hooks[0].Command
}
