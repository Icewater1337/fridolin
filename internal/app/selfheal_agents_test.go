package app

import (
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/sched"
	"github.com/Icewater1337/fridolin/internal/selfheal"
	"github.com/Icewater1337/fridolin/internal/store"
)

func (h *harness) healActions(key string) []string {
	h.t.Helper()
	recs, err := h.b.selfhealStore().History(key)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, r := range recs {
		out = append(out, r.Action+":"+r.Outcome)
	}
	return out
}

// TestSelfHealPausesAFailingAgent: pause_after_failures failed runs in a
// row pause the agent (mode on) and log it; a successful manual run
// resumes it. In mode log the pause is only recorded.
func TestSelfHealPausesAFailingAgent(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"on", "log"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
			h := newHarness(t, `{"selfheal":{"mode":"`+mode+`","pause_after_failures":2}}`)
			h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
				{Name: "flaky", When: "daily 03:00", Prompt: "x", Report: manifest.ReportSilent},
			}})
			h.runAgentNow("main", "flaky", 1)
			if h.agent("main", "flaky").Paused {
				t.Fatal("paused after one failure")
			}
			h.runAgentNow("main", "flaky", 2)
			key := "scheduled_run:main/flaky"
			h.WaitFor("the pause logged", func() bool { return strings.Contains(strings.Join(h.healActions(key), " "), "pause:") })
			want := selfheal.OutcomeOK
			if mode == "log" {
				want = selfheal.OutcomeDryRun
			}
			if got := h.healActions(key); got[len(got)-1] != "pause:"+want {
				t.Errorf("log %v, want it to end in pause:%s", got, want)
			}
			if paused := h.agent("main", "flaky").Paused; paused != (mode == "on") {
				t.Fatalf("paused = %v in mode %s", paused, mode)
			}
			if mode == "log" {
				return
			}
			setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "0")
			h.runAgentNow("main", "flaky", 3)
			h.WaitFor("the resume", func() bool { return !h.agent("main", "flaky").Paused })
			// The resume is logged just after the pause is lifted.
			h.WaitFor("the resume logged", func() bool {
				got := h.healActions(key)
				return got[len(got)-1] == "resume:ok"
			})
			// The fix that worked is in the runbook: the next failure of that
			// kind says so first.
			setenv(t, "FRIDOLIN_FAKE_STDERR_BYTES", "10")
			h.runAgentNow("main", "flaky", 4)
			h.WaitFor("the runbook consulted", func() bool { return strings.Contains(strings.Join(h.healActions(key), " "), "runbook:ok") })
		})
	}
}

// TestSelfHealStopsASilentRun: a brain run with no log line for
// silent_run_minutes is stopped and ends as failed, with a log record. A
// look before the brain's lane runs it does not keep it from the next look
// (#1005), and the run timeout is out of reach, so only the silent heal can
// stop it.
func TestSelfHealStopsASilentRun(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.runTimeoutUnit = 100 * time.Millisecond
	h := newHarness(t, `{"run_timeout_minutes":1440,"selfheal":{"mode":"on","silent_run_minutes":1}}`)
	setenv(t, "FRIDOLIN_FAKE_SLEEP_MS", "20000")
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}, Schedules: []manifest.Schedule{
		{Name: "quiet", When: "daily 03:00", Prompt: "x", Report: manifest.ReportSilent},
	}})
	if w := h.Do("POST", "/api/schedules/main/quiet/run", nil); w.Code != 200 {
		t.Fatalf("run: %d", w.Code)
	}
	// Most likely before the lane has started it.
	h.b.agents.healSilent(time.Now().Add(time.Hour))
	h.WaitFor("the silent run stopped", func() bool {
		h.b.agents.healSilent(time.Now().Add(time.Hour))
		runs := h.agentRuns("main", "quiet")
		return len(runs) > 0 && runs[0].Status != sched.StatusRunning
	})
	r := h.agentRuns("main", "quiet")[0]
	if r.Status != sched.StatusFailed || !strings.Contains(r.Error, "went silent") {
		t.Errorf("run %+v", r)
	}
	if got := h.healActions("scheduled_run:main/quiet"); !strings.Contains(strings.Join(got, " "), "stop_silent:ok") {
		t.Errorf("log %v", got)
	}
}

// TestSelfHealDoctorFindsAStalledInbox: a FrIDE thread still queued after
// doctor_queue_hours is recorded once, in log mode, and nothing at all when
// the watcher is off.
func TestSelfHealDoctorFindsAStalledInbox(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"off", "log"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, `{"selfheal":{"mode":"`+mode+`","doctor_queue_hours":6}}`)
			if _, err := h.b.store.AddFrideThread(t.Context(), store.FrideThread{Chat: harnessDM, Brain: "main", Message: "fix it"}); err != nil {
				t.Fatal(err)
			}
			later := time.Now().Add(10 * time.Hour)
			h.b.agents.doctor(later)
			h.b.agents.doctor(later.Add(time.Minute)) // within the interval: no second look
			got := h.healActions("doctor:queue_stale:fride-inbox")
			if mode == "off" && len(got) != 0 || mode == "log" && len(got) != 1 || mode == "log" && got[0] != "failure:failed" {
				t.Errorf("mode %s: log %v", mode, got)
			}
		})
	}
}

// TestSelfHealOneStorePerDataDir (#929): the bridge keeps one log and one
// runbook, so their locks hold between callers, and the doctor prunes the
// records older than keep_days.
func TestSelfHealOneStorePerDataDir(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"selfheal":{"mode":"log","keep_days":2}}`)
	st1, rb1 := h.b.selfhealStore(), h.b.selfhealRunbook()
	if st2, rb2 := h.b.selfhealStore(), h.b.selfhealRunbook(); st1 != st2 || rb1 != rb2 {
		t.Fatal("a new store or runbook per call: their locks protect nothing")
	}
	now := time.Now()
	st := h.b.selfhealStore()
	for _, r := range []selfheal.Record{{Time: now.Add(-72 * time.Hour), Key: "old", Action: "failure"}, {Time: now, Key: "new", Action: "failure"}} {
		if err := st.Add(r); err != nil {
			t.Fatal(err)
		}
	}
	h.b.agents.doctor(now)
	if got := h.healActions("old"); len(got) != 0 {
		t.Errorf("a record older than keep_days stayed: %v", got)
	}
	if got := h.healActions("new"); len(got) != 1 {
		t.Errorf("a recent record: %v", got)
	}
}
