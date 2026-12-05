package selfheal

import (
	"errors"
	"testing"
	"time"
)

func TestDoctorChecks(t *testing.T) {
	h := time.Hour
	if f := NodesOffline([]NodeState{{Name: "a", Offline: 5 * h}, {Name: "b", Offline: h}, {Name: "c", Online: true}}, 3*h); len(f) != 1 || f[0].Subject != "a" {
		t.Errorf("nodes: %+v", f)
	}
	f := QueuesStale([]QueueItem{{"inbox", "1", h}, {"inbox", "2", 9 * h}, {"fix-bugs", "x", h}}, 6*h)
	if len(f) != 1 || f[0].Subject != "inbox" {
		t.Errorf("queues: %+v", f)
	}
	f = StuckPrompts([]Tab{{Name: "t1", AtPermission: true, For: time.Hour, Nudge: func() error { return nil }}, {Name: "t2", AtPermission: true, For: time.Minute}}, 30*time.Minute)
	if len(f) != 1 || f[0].Fix == nil || f[0].Fix.Action != "nudge" {
		t.Errorf("tabs: %+v", f)
	}
	f = PRsReady([]PR{{Repo: "o/r", Number: 1, CIGreen: true, MergeAsked: true}, {Repo: "o/r", Number: 2, CIGreen: true}, {Repo: "o/r", Number: 3, CIGreen: true, MergeAsked: true, DraftOrClosed: true}})
	if len(f) != 1 || f[0].Fix != nil {
		t.Errorf("prs (never a fix): %+v", f)
	}
}

func TestApply(t *testing.T) {
	now := time.Now()
	ran := 0
	fix := func(action string) []Finding {
		return []Finding{{Check: "stuck_prompt", Subject: "t1", Detail: "d", Fix: &Fix{Action: action, Run: func() error { ran++; return nil }}}}
	}
	for _, c := range []struct {
		mode, action string
		wantRan      int
		wantOutcome  string
	}{
		{"off", "nudge", 0, ""},
		{"log", "nudge", 0, OutcomeDryRun},
		{"on", "nudge", 1, OutcomeOK},
		{"on", "merge", 0, OutcomeFailed}, // never
	} {
		ran = 0
		st := NewStore(t.TempDir())
		if _, err := Apply(c.mode, fix(c.action), st, now); err != nil {
			t.Fatal(err)
		}
		recs, _ := st.All()
		if ran != c.wantRan {
			t.Errorf("%s/%s: fix ran %d times, want %d", c.mode, c.action, ran, c.wantRan)
		}
		if c.mode == "off" {
			if len(recs) != 0 {
				t.Errorf("off logged %v", recs)
			}
			continue
		}
		if len(recs) != 2 || recs[0].Action != "failure" || recs[1].Outcome != c.wantOutcome {
			t.Errorf("%s/%s: %+v", c.mode, c.action, recs)
		}
		// Within a day the same finding is not recorded or fixed again.
		if _, err := Apply(c.mode, fix(c.action), st, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if again, _ := st.All(); len(again) != 2 {
			t.Errorf("%s/%s: recorded again: %d", c.mode, c.action, len(again))
		}
	}
	st := NewStore(t.TempDir())
	_, _ = Apply("on", []Finding{{Check: "c", Subject: "s", Fix: &Fix{Action: "restart", Run: func() error { return errors.New("boom") }}}}, st, now)
	if recs, _ := st.All(); recs[1].Outcome != OutcomeFailed || recs[1].Detail != "boom" {
		t.Errorf("a failed fix is logged: %+v", recs)
	}
}
