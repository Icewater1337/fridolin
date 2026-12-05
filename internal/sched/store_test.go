package sched

import "testing"

func TestRunToolCounts(t *testing.T) {
	var r Run
	if r.ToolSignal() != "" {
		t.Error("a run without tool failures has no signal")
	}
	r.SetTools(map[string]ToolStat{"Bash": {Calls: 3, Failures: 2}, "Read": {Calls: 1}}, "Bash")
	if r.ToolCalls != 4 || r.ToolErrors != 2 || r.ToolSignal() != "2 of 4 tool calls failed, last failed tool: Bash" {
		t.Errorf("%+v %q", r, r.ToolSignal())
	}
}
