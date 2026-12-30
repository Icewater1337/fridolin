package disk

import (
	"strings"
	"testing"
	"time"
)

func TestLimitsFor(t *testing.T) {
	tests := []struct {
		name  string
		total uint64
		set   Limits
		want  Limits
	}{
		{"large disk", 460 * gb, Limits{}, Limits{40 * gb, 20 * gb, 8 * gb}},
		{"set", 460 * gb, Limits{Low: 100 * gb, Tight: 50 * gb, Critical: 10 * gb}, Limits{100 * gb, 50 * gb, 10 * gb}},
		{"only low set, below the default tight", 460 * gb, Limits{Low: 10 * gb}, Limits{10 * gb, 10 * gb, 8 * gb}},
	}
	for _, tc := range tests {
		if got := LimitsFor(tc.total, tc.set); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	// A small server's disk is not low all the time.
	if l := LimitsFor(32*gb, Limits{}); l.Level(12*gb) != OK || l.Level(3*gb) != Low || l.Level(gb) != Tight || l.Level(gb/2) != Critical {
		t.Errorf("32 GB: %+v", l)
	}
}

func TestNextKeepsALevelUntilThereIsRoom(t *testing.T) {
	l := LimitsFor(460*gb, Limits{})
	level := OK
	for _, step := range []struct {
		free uint64
		want Level
	}{
		{80 * gb, OK}, {39 * gb, Low}, {41 * gb, Low}, {49 * gb, Low}, {51 * gb, OK},
		{41 * gb, OK}, {3 * gb, Critical}, {9 * gb, Critical}, {11 * gb, Tight}, {24 * gb, Tight}, {26 * gb, Low},
		{l.Goal(), OK},
	} {
		if level = l.Next(level, step.free); level != step.want {
			t.Fatalf("%s free: %s, want %s", Size(step.free), level, step.want)
		}
	}
}

func TestSameDisk(t *testing.T) {
	mac := Space{Total: 460 * gb, Free: 79 * gb}
	if !SameDisk(mac, Space{Total: 461 * gb, Free: 77 * gb}) {
		t.Error("the Mac's disk, seen from inside and outside the container, is one")
	}
	if SameDisk(mac, Space{Total: 453 * gb, Free: 377 * gb}) {
		t.Error("Docker's virtual disk is not the Mac's")
	}
	if SameDisk(Space{}, Space{}) {
		t.Error("two unknown disks are not the same")
	}
}

func TestSize(t *testing.T) {
	for n, want := range map[uint64]string{300e6: "300 MB", 18*gb + 200e6: "18.2 GB", 460 * gb: "460 GB"} {
		if got := Size(n); got != want {
			t.Errorf("Size(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestCleanDue(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration, all bool) *Cleanup { return &Cleanup{At: now.Add(-d), All: all} }
	for _, tc := range []struct {
		name string
		v    Volume
		want bool
	}{
		{"room", Volume{Level: OK}, false},
		{"low, never cleaned", Volume{Level: Low}, true},
		{"low, cleaned an hour ago", Volume{Level: Low, Cleaned: ago(time.Hour, false)}, false},
		{"low, cleaned yesterday", Volume{Level: Low, Cleaned: ago(24*time.Hour, false)}, true},
		{"tight since, only the first stage", Volume{Level: Tight, Cleaned: ago(time.Minute, false)}, true},
		{"tight, second stage just now", Volume{Level: Tight, Cleaned: ago(time.Minute, true)}, false},
		{"tight, second stage two hours ago", Volume{Level: Tight, Cleaned: ago(2*time.Hour, true)}, true},
		{"critical, second stage 40 minutes ago", Volume{Level: Critical, Cleaned: ago(40*time.Minute, true)}, true},
	} {
		if got := tc.v.CleanDue(now); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

func TestText(t *testing.T) {
	now := time.Now()
	got := Text([]Volume{
		{Name: "vps", Level: OK, Space: Space{Total: 32 * gb, Free: 12 * gb}, Seen: now.Add(-3 * time.Hour)},
		{Name: "mac-mini", Level: Tight, Space: Space{Total: 460 * gb, Free: 15 * gb}, Seen: now, Cleaned: &Cleanup{At: now.Add(-5 * time.Minute), DryRun: true,
			Items: []Item{{What: "npm's cache", Bytes: 2 * gb}, {What: "Docker's build cache", Error: "no answer"}}}},
	}, now)
	want := `ok        vps: 12.0 GB free of 32.0 GB (seen 3h0m0s ago)
tight     mac-mini: 15.0 GB free of 460 GB
          cleanup 5m0s ago would delete 2.0 GB:
            npm's cache, 2.0 GB
            Docker's build cache: no answer
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(Text(nil, now), "no disk measured yet") {
		t.Error("no disks")
	}
}
