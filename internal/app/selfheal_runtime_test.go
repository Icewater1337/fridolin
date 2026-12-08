package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/sched"
	"github.com/Icewater1337/fridolin/internal/selfheal"
)

// runAgentOnSchedule has the scheduler start the nth run of agent name
// (an "every 6h" one), as its schedule would, and waits for it to end.
func (h *harness) runAgentOnSchedule(brain, name string, n int) sched.Run {
	h.t.Helper()
	now := time.Now()
	if err := h.b.agents.store.Update(brain, name, func(st *sched.AgentState) bool {
		st.Last, st.When = now.Add(-6*time.Hour-3*time.Minute), "every 6h"
		return true
	}); err != nil {
		h.t.Fatal(err)
	}
	h.b.agents.tick(now)
	r := h.waitRunEnded(brain, name, n)
	if r.Trigger != sched.TriggerSchedule {
		h.t.Fatalf("not a run of the schedule: %+v", r)
	}
	return r
}

// TestSelfHealNothingToReportHeals (#928): a retry that ends with
// NOTHING_TO_REPORT worked, so the failure is resolved and the next one
// gets its retries again.
func TestSelfHealNothingToReportHeals(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"selfheal":{"backoff_seconds":1}}`)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
		{Name: "quiet", When: "every 6h", Prompt: "x", Report: manifest.ReportWorth, JitterMinutes: new(0)},
	}})
	setenv(t, "FRIDOLIN_FAKE_RESULT", "")
	setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
	h.runAgentOnSchedule("main", "quiet", 1)
	setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "0")
	setenv(t, "FRIDOLIN_FAKE_RESULT", `{"type":"result","result":"NOTHING_TO_REPORT"}`)
	if r := h.waitRunEnded("main", "quiet", 2); r.Trigger != sched.TriggerSelfHeal || r.Status != sched.StatusNothing {
		t.Fatalf("the retry: %+v", r)
	}
	h.WaitFor("the failure resolved", func() bool {
		got := h.healActions("scheduled_run:main/quiet")
		return len(got) > 0 && got[len(got)-1] == "resolved:ok"
	})
}

// TestSelfHealRetryWaitsForTheRunRecord (#976): the retry heal plans is
// armed only once complete has written the failed run, which the retry's
// goroutine reads; with no backoff the race detector caught it before.
func TestSelfHealRetryWaitsForTheRunRecord(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.healBackoff = time.Nanosecond
	h := newHarness(t, `{"selfheal":{"backoff_seconds":1}}`)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
		{Name: "quiet", When: "every 6h", Prompt: "x", Report: manifest.ReportWorth, JitterMinutes: new(0)},
	}})
	setenv(t, "FRIDOLIN_FAKE_RESULT", "")
	setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
	if err := h.b.agents.store.Update("main", "quiet", func(st *sched.AgentState) bool {
		st.Last, st.When = time.Now().Add(-6*time.Hour-3*time.Minute), "every 6h"
		return true
	}); err != nil {
		t.Fatal(err)
	}
	h.b.agents.tick(time.Now())
	h.waitRunEnded("main", "quiet", 2) // the scheduled run and its retry
}

// TestSelfHealLeavesManualRunsAlone (#930): a run the owner started is not
// retried, and its failure reaches the owner at once.
func TestSelfHealLeavesManualRunsAlone(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"selfheal":{"backoff_seconds":1}}`)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
		{Name: "flaky", When: "every 6h", Prompt: "x", JitterMinutes: new(0)},
	}})
	setenv(t, "FRIDOLIN_FAKE_RESULT", "")
	setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
	if r := h.runAgentNow("main", "flaky", 1); r.Status != sched.StatusFailed || !r.Sent {
		t.Fatalf("a failed manual run must tell the owner at once: %+v", r)
	}
	time.Sleep(1500 * time.Millisecond) // past the backoff
	if runs := h.agentRuns("main", "flaky"); len(runs) != 1 {
		t.Fatalf("a manual run was retried: %+v", runs)
	}
}

// TestSelfHealRetriesAFailedScheduledRun: with self-heal on, a failed run
// is retried after a backoff and the owner is told nothing until the
// repair has failed too.
func TestSelfHealRetriesAFailedScheduledRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"selfheal":{"max_attempts":1,"backoff_seconds":1}}`)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	if w := h.Do("PUT", "/api/schedules/main/scout", map[string]any{"when": "every 6h", "prompt": "Scout the repos.", "report": "dashboard"}); w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	h.WaitFor("the agent", func() bool { return len(h.schedules().Agents) == 1 })
	setenv(t, "FRIDOLIN_FAKE_RESULT", "")
	setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
	n := len(h.SentTo(harnessDM))
	if r := h.runAgentOnSchedule("main", "scout", 1); r.Status != "failed" || r.Sent {
		t.Fatalf("the failed run must not tell the owner yet: %+v", r)
	}
	// The retry fails too, and the attempt limit is 1: now the owner hears.
	h.WaitFor("the failure told after the repair failed", func() bool { return len(h.SentTo(harnessDM)) > n })
	var out struct {
		Mode    string
		Records []selfheal.Record
	}
	w := h.Do("GET", "/api/selfheal", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range out.Records {
		got = append(got, r.Action+":"+r.Outcome)
	}
	for _, want := range []string{"failure:failed", "retry:started", "retry:failed", "escalate:ok"} {
		if !strings.Contains(strings.Join(got, " "), want) {
			t.Errorf("the log lacks %q: %v", want, got)
		}
	}
}

// TestSelfHealRetryRespectsAPause (#927): a retry never starts on a paused
// agent. When self-heal itself pauses an agent whose failure notices it
// kept back, the planned retry is dropped and the owner hears once that it
// was paused; the owner's own pause during the backoff stops the retry
// and the failure is told as it would have been.
func TestSelfHealRetryRespectsAPause(t *testing.T) {
	t.Parallel()
	t.Run("self-heal pauses", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, `{"selfheal":{"max_attempts":3,"pause_after_failures":2,"backoff_seconds":1}}`)
		h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
			{Name: "flaky", When: "every 6h", Prompt: "x", JitterMinutes: new(0)},
		}})
		setenv(t, "FRIDOLIN_FAKE_RESULT", "")
		setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
		n := len(h.SentTo(harnessDM))
		h.runAgentOnSchedule("main", "flaky", 1)
		if r := h.waitRunEnded("main", "flaky", 2); r.Trigger != sched.TriggerSelfHeal {
			t.Fatalf("the first retry: %+v", r)
		}
		h.WaitFor("the pause told", func() bool { return len(h.SentTo(harnessDM)) > n })
		if !h.agent("main", "flaky").Paused {
			t.Fatal("not paused")
		}
		time.Sleep(2500 * time.Millisecond) // past the next backoff
		if runs := h.agentRuns("main", "flaky"); len(runs) != 2 {
			t.Errorf("a retry ran on the paused agent: %d runs", len(runs))
		}
		if sent := h.SentTo(harnessDM)[n:]; len(sent) != 1 || !strings.Contains(sent[0], "paused") {
			t.Errorf("want one notice that it was paused, got %q", sent)
		}
	})
	t.Run("owner pauses", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, `{"selfheal":{"backoff_seconds":1}}`)
		h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
			{Name: "flaky", When: "every 6h", Prompt: "x", JitterMinutes: new(0)},
		}})
		setenv(t, "FRIDOLIN_FAKE_RESULT", "")
		setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
		n := len(h.SentTo(harnessDM))
		h.runAgentOnSchedule("main", "flaky", 1)
		if err := h.b.agents.store.Update("main", "flaky", func(st *sched.AgentState) bool { st.Paused = true; return true }); err != nil {
			t.Fatal(err)
		}
		h.WaitFor("the failure told", func() bool { return len(h.SentTo(harnessDM)) > n })
		if runs := h.agentRuns("main", "flaky"); len(runs) != 1 {
			t.Errorf("a retry ran on the paused agent: %d runs", len(runs))
		}
	})
}
