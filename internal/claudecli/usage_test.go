package claudecli

import (
	"strings"
	"testing"
)

// TestResultUsage: what the result says a run cost reaches the Result,
// for Claude (dollars and tokens, cached ones counted as input) and
// Codex (tokens).
func TestResultUsage(t *testing.T) {
	var sink recordingSink
	res := Parse(strings.NewReader(`{"type":"result","result":"ok","total_cost_usd":0.0123,"usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":5,"output_tokens":42}}`+"\n"), &sink)
	if res.Usage != (Usage{CostUSD: 0.0123, InputTokens: 105, OutputTokens: 42}) {
		t.Errorf("claude usage %+v", res.Usage)
	}
	res = ParseProvider(strings.NewReader(`{"type":"item.completed","item":{"type":"agent_message","text":"done"}}`+"\n"+`{"type":"turn.completed","usage":{"input_tokens":300,"cached_input_tokens":200,"output_tokens":7}}`+"\n"), &sink, "codex")
	if res.Text != "done" || res.Usage != (Usage{InputTokens: 300, OutputTokens: 7}) {
		t.Errorf("codex %q usage %+v", res.Text, res.Usage)
	}
	res = Parse(strings.NewReader(`{"type":"result","is_error":true,"result":"quota","total_cost_usd":0.5}`+"\n"), &sink)
	if res.Err == nil || res.Usage.CostUSD != 0.5 {
		t.Errorf("an error result keeps its cost: %+v", res)
	}
}

// TestToolFailures: a failed tool_result is logged with its tool's name
// (secrets scrubbed) and counted, per tool; Codex items count by status
// and exit code.
func TestToolFailures(t *testing.T) {
	var sink recordingSink
	in := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a","name":"Bash"},{"type":"tool_use","id":"b","name":"Read"}]}}` + "\n" +
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":"gh: HTTP 403\nmore"},{"type":"tool_result","tool_use_id":"b","content":"fine"}]}}` + "\n" +
		`{"type":"result","result":"gave up"}` + "\n"
	res := Parse(strings.NewReader(in), &sink)
	if got := res.Tools["Bash"]; got != (ToolStat{Calls: 1, Failures: 1}) || res.Tools["Read"] != (ToolStat{Calls: 1}) || res.LastFailedTool != "Bash" {
		t.Errorf("tools %+v last %q", res.Tools, res.LastFailedTool)
	}
	if !strings.Contains(strings.Join(sink.logs, "\n"), "⚠️ Tool failed: Bash: gh: HTTP 403") {
		t.Errorf("log %q", sink.logs)
	}
	res = ParseProvider(strings.NewReader(`{"type":"item.completed","item":{"type":"command_execution","status":"completed","exit_code":2}}`+"\n"+`{"type":"item.completed","item":{"type":"agent_message","text":"x"}}`+"\n"+`{"type":"turn.completed"}`+"\n"), &sink, "codex")
	if res.Tools["command_execution"] != (ToolStat{Calls: 1, Failures: 1}) {
		t.Errorf("codex tools %+v", res.Tools)
	}
}
