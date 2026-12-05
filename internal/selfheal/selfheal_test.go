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
	for p, want := range map[string]bool{"/srv/x/.fridolin/x": true, "/data/bridge.db-wal": true, "/w/secrets/k": true, "/w/src/main.go": false} {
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
