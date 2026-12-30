package disk

import "testing"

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
	for n, want := range map[uint64]string{300 << 20: "300 MB", 18*gb + 200<<20: "18.2 GB", 460 * gb: "460 GB"} {
		if got := Size(n); got != want {
			t.Errorf("Size(%d) = %q, want %q", n, got, want)
		}
	}
}
