// Package disk holds the rules of the disk watch (docs/DISK.md): when a
// disk counts as low, tight or critical, and which of the places the core
// can look at lie on the same disk. It is pure: the measuring and what
// follows from a level are internal/app's (disk_runtime.go).
package disk

import (
	"fmt"
	"strings"
	"time"
)

// Level says how full a disk is.
type Level string

// The levels, from good to bad.
const (
	OK       Level = "ok"
	Low      Level = "low"      // old leftovers go
	Tight    Level = "tight"    // everything that can be made again goes
	Critical Level = "critical" // programs start to fail
)

// rank orders the levels; an unknown one, as of a newer version's file,
// counts as OK.
func (l Level) rank() int {
	switch l {
	case Low:
		return 1
	case Tight:
		return 2
	case Critical:
		return 3
	case OK:
	}
	return 0
}

// AtLeast reports whether l is as bad as m, or worse.
func (l Level) AtLeast(m Level) bool { return l.rank() >= m.rank() }

// Limits are the free bytes below which a disk is low, tight or critical.
type Limits struct {
	Low      uint64 `json:"low"`
	Tight    uint64 `json:"tight"`
	Critical uint64 `json:"critical"`
}

// The limits of a large disk, and the parts of a small one (in thousandths)
// that count instead when they are less: 40 GB is most of a small server.
const (
	// A gigabyte as the dashboard and macOS count it.
	gb = 1e9

	defaultLow, lowPermille           = 40 * gb, 100
	defaultTight, tightPermille       = 20 * gb, 50
	defaultCritical, criticalPermille = 8 * gb, 20
)

// LimitsFor are the limits of a disk of total bytes: those of set, with
// the defaults where set has none.
func LimitsFor(total uint64, set Limits) Limits {
	pick := func(set, whole, permille uint64) uint64 {
		if set > 0 {
			return set
		}
		return min(whole, total/1000*permille)
	}
	l := Limits{
		Low:      pick(set.Low, defaultLow, lowPermille),
		Tight:    pick(set.Tight, defaultTight, tightPermille),
		Critical: pick(set.Critical, defaultCritical, criticalPermille),
	}
	// One of them set and the others not must not turn the order around.
	l.Tight = min(l.Tight, l.Low)
	l.Critical = min(l.Critical, l.Tight)
	return l
}

// Level is the level of free bytes.
func (l Limits) Level(free uint64) Level {
	switch {
	case free < l.Critical:
		return Critical
	case free < l.Tight:
		return Tight
	case free < l.Low:
		return Low
	}
	return OK
}

// Next is the level of free bytes for a disk that was at prev: it gets
// worse at once, and better only with a quarter more free than the limit,
// so that a disk around a limit does not go back and forth.
func (l Limits) Next(prev Level, free uint64) Level {
	now := l.Level(free)
	if now.AtLeast(prev) {
		return now
	}
	// The best level that holds with the margin, at most prev.
	if eased := l.Level(free - free/5); prev.AtLeast(eased) {
		return eased
	}
	return prev
}

// Goal is the free space a cleanup aims for: enough for Next to say OK.
func (l Limits) Goal() uint64 { return l.Low + l.Low/4 + 1 }

// Space is one measurement of a disk.
type Space struct {
	Total uint64 `json:"total"`
	Free  uint64 `json:"free"`
}

// SameDisk reports whether two measurements, taken up to a minute or two
// apart and perhaps from inside and outside a container, are of one disk:
// the same size and nearly the same free space. Two disks that alike are
// so rare, and mistaking them costs so little (one line instead of two),
// that nothing better is needed.
func SameDisk(a, b Space) bool {
	return SameSize(a, b) && near(a.Free, b.Free, max(3*gb, a.Total/100))
}

// SameSize reports whether two measurements may be of one disk by its
// size alone.
func SameSize(a, b Space) bool { return a.Total > 0 && near(a.Total, b.Total, a.Total/200) }

func near(x, y, by uint64) bool { return max(x, y)-min(x, y) <= by }

// Was reports whether v, seen now, is the disk old was: by its ID, or as
// a disk of the core of the same size, which has the node's ID while the
// node on that machine is heard from and the core's own otherwise.
func (v Volume) Was(old Volume) bool {
	return v.ID == old.ID || v.Core && old.Core && SameSize(v.Space, old.Space)
}

// Volume is one disk the core watches.
type Volume struct {
	// ID is "node:<device id>", or "core:<brain>" and "core:data" for what
	// the core measures itself: the disk its brains' folders are on, and
	// the one its data dir is on where that is another (Docker's virtual
	// disk).
	ID string `json:"id"`
	// Name says whose it is, for people: the node's name.
	Name string `json:"name"`
	// Node is the node that reports it, "" for none.
	Node string `json:"node,omitempty"`
	// Core is set when files of the core lie on it.
	Core bool `json:"core,omitempty"`
	// Data is set when the core's data dir does.
	Data bool `json:"data,omitempty"`
	Space
	Limits Limits    `json:"limits"`
	Level  Level     `json:"level"`
	Since  time.Time `json:"since,omitzero"` // when it came to Level
	Seen   time.Time `json:"seen,omitzero"`  // when it was measured
	// Told is the level the owner was last told of, "" when they were told
	// of none since it was fine, and ToldAt when.
	Told   Level     `json:"told,omitempty"`
	ToldAt time.Time `json:"told_at,omitzero"`
	// Cleaned is the last cleanup, nil for none.
	Cleaned *Cleanup `json:"cleaned,omitempty"`
}

// Cleanup is what a cleanup of a disk deleted.
type Cleanup struct {
	At time.Time `json:"at"`
	// All is the second stage: every cache that can be made again.
	All bool `json:"all,omitempty"`
	// DryRun deleted nothing; Items are what would go.
	DryRun bool   `json:"dry_run,omitempty"`
	Items  []Item `json:"items"`
	// Free are the bytes free afterwards, 0 when nobody measured.
	Free uint64 `json:"free,omitempty"`
	// Error says why it could not run, "" when it did.
	Error string `json:"error,omitempty"`
}

// Item is one thing a cleanup deleted; Bytes is 0 when unknown.
type Item struct {
	What  string `json:"what"`
	Bytes uint64 `json:"bytes,omitempty"`
	// Cloud says that a dry run would move it to the cloud, not delete it.
	Cloud bool   `json:"cloud,omitempty"`
	Error string `json:"error,omitempty"`
}

// Bytes is what the cleanup deleted in all, as far as is known.
func (c *Cleanup) Bytes() uint64 {
	var n uint64
	if c != nil {
		for _, it := range c.Items {
			if !it.Cloud {
				n += it.Bytes
			}
		}
	}
	return n
}

// CleanDue reports whether v wants a cleanup now: below OK, and not
// cleaned lately. The fuller it is, the sooner the next one; becoming
// tight asks for the second stage at once.
func (v Volume) CleanDue(now time.Time) bool {
	if !v.Level.AtLeast(Low) {
		return false
	}
	c := v.Cleaned
	if c == nil || v.Level.AtLeast(Tight) && !c.All {
		return true
	}
	wait := 6 * time.Hour
	switch v.Level {
	case Tight:
		wait = time.Hour
	case Critical:
		wait = 30 * time.Minute
	case OK, Low:
	}
	return now.Sub(c.At) >= wait
}

// Text is the volumes for the terminal, a line each and one per thing
// their last cleanup deleted.
func Text(vols []Volume, now time.Time) string {
	if len(vols) == 0 {
		return "no disk measured yet: the first look comes a minute after the bridge starts\n"
	}
	var b strings.Builder
	for _, v := range vols {
		fmt.Fprintf(&b, "%-9s %s: %s free of %s", v.Level, v.Name, Size(v.Free), Size(v.Total))
		if ago := now.Sub(v.Seen); !v.Seen.IsZero() && ago > 10*time.Minute {
			fmt.Fprintf(&b, " (seen %s ago)", ago.Round(time.Minute))
		}
		b.WriteString("\n")
		c := v.Cleaned
		if c == nil {
			continue
		}
		did := "deleted"
		if c.DryRun {
			did = "would delete"
		}
		fmt.Fprintf(&b, "          cleanup %s ago ", now.Sub(c.At).Round(time.Minute))
		switch {
		case c.Error != "":
			fmt.Fprintf(&b, "failed: %s\n", c.Error)
		case len(c.Items) == 0:
			b.WriteString("found nothing to delete\n")
		default:
			fmt.Fprintf(&b, "%s %s:\n", did, Size(c.Bytes()))
		}
		for _, it := range c.Items {
			fmt.Fprintf(&b, "            %s", it.What)
			if it.Bytes > 0 {
				fmt.Fprintf(&b, ", %s", Size(it.Bytes))
			}
			if it.Error != "" {
				fmt.Fprintf(&b, ": %s", it.Error)
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

// Size writes n bytes for people: "18.2 GB", from 100 GB on without the
// decimal.
func Size(n uint64) string {
	switch v := float64(n) / gb; {
	case v >= 100:
		return fmt.Sprintf("%.0f GB", v)
	case v >= 1:
		return fmt.Sprintf("%.1f GB", v)
	}
	return fmt.Sprintf("%.0f MB", float64(n)/1e6)
}
