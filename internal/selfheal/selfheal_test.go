package selfheal

import (
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
)

func cfg() config.SelfHealConfig {
	c := config.SelfHealConfig{Mode: "on"}
	c.MaxAttempts, c.BackoffSeconds, c.BackoffMaxMinutes, c.EscalateAfterHours = 3, 60, 240, 24
	c.Critical = config.SelfHealClasses
	return c
}

func TestClassify(t *testing.T) {
	got := Classify("agent failed: invoice email to a customer, permission denied")
	want := []string{"security", "money", "outbound"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	if len(Classify("the run took too long")) != 0 {
		t.Fatal("plain timeout is not critical")
	}
}

func TestBackoff(t *testing.T) {
	c := cfg()
	for n, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 20: 240 * time.Minute} {
		if got := Backoff(c, n); got != want {
			t.Errorf("Backoff(%d) = %v, want %v", n, got, want)
		}
	}
}

func TestDecide(t *testing.T) {
	now := time.Now()
	fail := func(ago time.Duration) Record {
		return Record{Time: now.Add(-ago), Action: "retry", Outcome: OutcomeFailed}
	}
	seen := Record{Time: now.Add(-time.Hour), Action: "failure"}
	off := cfg()
	off.Mode = "off"
	for _, tc := range []struct {
		name string
		c    config.SelfHealConfig
		text string
		h    []Record
		want Step
	}{
		{"off", off, "x", nil, Off},
		{"fresh", cfg(), "timed out", nil, Repair},
		{"critical", cfg(), "backup failed", nil, Escalate},
		{"backing off", cfg(), "timed out", []Record{seen, fail(10 * time.Second)}, Wait},
		{"the wait after a failed retry doubles (#930)", cfg(), "timed out", []Record{seen, fail(90 * time.Second)}, Wait},
		{"backoff over", cfg(), "timed out", []Record{seen, fail(2 * time.Minute)}, Repair},
		{"attempts spent", cfg(), "timed out", []Record{seen, fail(3 * time.Hour), fail(2 * time.Hour), fail(time.Hour)}, Escalate},
		{"too old", cfg(), "timed out", []Record{{Time: now.Add(-25 * time.Hour), Action: "failure"}}, Escalate},
	} {
		if got := Decide(tc.c, tc.text, tc.h, now); got.Step != tc.want {
			t.Errorf("%s: got %v (%s), want %v", tc.name, got.Step, got.Reason, tc.want)
		}
	}
}

func TestProtected(t *testing.T) {
	for p, want := range map[string]bool{"/srv/x/.fridolin/x": true, "/data/bridge.db-wal": true, "/w/secrets/k": true, "/w/.app-secrets": true, "/w/.app-secrets/k.json": true, "/w/App-Secrets/k": true, "/w/src/main.go": false} {
		if Protected(p) != want {
			t.Errorf("Protected(%q) != %v", p, want)
		}
	}
}

func TestStore(t *testing.T) {
	s := NewStore(t.TempDir())
	now := time.Now()
	for i, k := range []string{"a", "b", "a"} {
		if err := s.Add(Record{Time: now.Add(time.Duration(i) * time.Second), Key: k, Action: "failure"}); err != nil {
			t.Fatal(err)
		}
	}
	if h, _ := s.History("a"); len(h) != 2 {
		t.Fatalf("history %v", h)
	}
	if r, _ := s.Recent(2); len(r) != 2 || r[0].Key != "a" || r[1].Key != "b" {
		t.Fatalf("recent %v", r)
	}
	if err := s.Prune(time.Hour, now.Add(90*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.All(); len(all) != 0 {
		t.Fatalf("prune left %v", all)
	}
}

func TestDecideResolvedResets(t *testing.T) {
	now := time.Now()
	h := []Record{
		{Time: now.Add(-48 * time.Hour), Action: "failure"},
		{Time: now.Add(-47 * time.Hour), Action: "retry", Outcome: OutcomeFailed},
		{Time: now.Add(-46 * time.Hour), Action: "resolved", Outcome: OutcomeOK},
		{Time: now.Add(-time.Minute), Action: "failure"},
	}
	if d := Decide(cfg(), "timed out", h, now); d.Step != Repair || d.Attempts != 0 {
		t.Fatalf("got %+v", d)
	}
}

func TestEngine(t *testing.T) {
	c := cfg()
	now := time.Now()
	e := &Engine{Store: NewStore(t.TempDir()), Cfg: func() config.SelfHealConfig { return c }, Now: func() time.Time { return now }}
	if d := e.Failure("k", SourceScheduledRun, "timed out"); d.Step != Repair {
		t.Fatalf("first: %+v", d)
	}
	e.Attempt("k", SourceScheduledRun, "retry", OutcomeFailed, "")
	if d := e.Failure("k", SourceScheduledRun, "timed out"); d.Step != Wait || d.Attempts != 1 {
		t.Fatalf("second: %+v", d)
	}
	if d := e.Failure("k2", SourceScheduledRun, "backup failed"); d.Step != Escalate {
		t.Fatalf("critical: %+v", d)
	}
	if h, _ := e.Store.History("k2"); h[len(h)-1].Action != "escalate" {
		t.Fatalf("escalation not logged: %v", h)
	}
	e.Resolved("k", SourceScheduledRun)
	if d := e.Failure("k", SourceScheduledRun, "timed out"); d.Step != Repair || d.Attempts != 0 {
		t.Fatalf("after resolved: %+v", d)
	}
	c.Mode = "log"
	if d := e.Failure("k3", SourceScheduledRun, "timed out"); d.Step != Off {
		t.Fatalf("log mode must not act: %+v", d)
	}
	if h, _ := e.Store.History("k3"); h[len(h)-1].Outcome != OutcomeDryRun {
		t.Fatalf("log mode records a dry run: %v", h)
	}
	c.Mode = "off"
	e.Failure("k4", SourceScheduledRun, "x")
	if h, _ := e.Store.History("k4"); len(h) != 0 {
		t.Fatalf("off logs nothing: %v", h)
	}
}

func TestConsecutiveFailed(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want int
	}{
		{nil, 0},
		{[]string{"failed", "failed", "ok", "failed"}, 2},
		{[]string{"failed", "stopped", "failed", "nothing", "failed"}, 2},
		{[]string{"ok", "failed"}, 0},
	} {
		if got := ConsecutiveFailed(c.in); got != c.want {
			t.Errorf("%v: %d, want %d", c.in, got, c.want)
		}
	}
}
