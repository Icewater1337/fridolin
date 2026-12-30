package config

import (
	"errors"
	"fmt"
	"time"
)

// DiskConfig is the disk watch (docs/DISK.md): every EveryMinutes the
// core looks at the free space of the disks it and its nodes run on,
// cleans up a disk that runs out and tells the owner when that is not
// enough.
type DiskConfig struct {
	// Enabled runs the watch (default true).
	Enabled *bool `json:"enabled,omitempty"`
	// EveryMinutes is how often it looks (default 5).
	EveryMinutes int `json:"every_minutes,omitempty"`
	// DryRun true (the default) only says what a cleanup would delete.
	DryRun *bool `json:"dry_run,omitempty"`
	// MoveFiles lets the vault move files nobody used for two months from
	// a disk that runs out to the cloud, the brain folders' too
	// (docs/DISK.md, "Moving files to the cloud").
	MoveFiles bool `json:"move_files,omitempty"`
	// LowGB, TightGB and CriticalGB are the free space below which a disk
	// is at that level. 0 is the default: 40, 20 and 8, or on a small disk
	// 10, 5 and 2 percent of it.
	LowGB      int `json:"low_gb,omitempty"`
	TightGB    int `json:"tight_gb,omitempty"`
	CriticalGB int `json:"critical_gb,omitempty"`
}

// DiskSettings is the disk section resolved. A limit of 0 is the default
// for the disk's size (disk.LimitsFor).
type DiskSettings struct {
	Enabled                    bool
	Every                      time.Duration
	DryRun                     bool
	MoveFiles                  bool
	LowGB, TightGB, CriticalGB int
}

func diskSettingsOf(d DiskConfig) DiskSettings {
	return DiskSettings{Enabled: d.Enabled == nil || *d.Enabled, Every: time.Duration(d.EveryMinutes) * time.Minute, DryRun: d.DryRun == nil || *d.DryRun, MoveFiles: d.MoveFiles,
		LowGB: d.LowGB, TightGB: d.TightGB, CriticalGB: d.CriticalGB}
}

func diskConfigOf(d DiskSettings) DiskConfig {
	return DiskConfig{Enabled: new(d.Enabled), EveryMinutes: int(d.Every / time.Minute), DryRun: new(d.DryRun), MoveFiles: d.MoveFiles,
		LowGB: d.LowGB, TightGB: d.TightGB, CriticalGB: d.CriticalGB}
}

// DefaultDiskEveryMinutes is how often the disk watch looks.
const DefaultDiskEveryMinutes = 5

func fillDiskDefaults(d *DiskConfig) {
	if d.Enabled == nil {
		d.Enabled = new(true)
	}
	if d.DryRun == nil {
		d.DryRun = new(true)
	}
	if d.EveryMinutes == 0 {
		d.EveryMinutes = DefaultDiskEveryMinutes
	}
}

func (d DiskConfig) validate() error {
	for _, n := range []struct {
		name     string
		value    int
		min, max int
	}{
		{"disk.every_minutes", d.EveryMinutes, 1, 24 * 60},
		{"disk.low_gb", d.LowGB, 0, 1 << 20},
		{"disk.tight_gb", d.TightGB, 0, 1 << 20},
		{"disk.critical_gb", d.CriticalGB, 0, 1 << 20},
	} {
		if n.value < n.min || n.value > n.max {
			return fmt.Errorf("%s must be between %d and %d, or 0 for the default, not %d", n.name, n.min, n.max, n.value)
		}
	}
	over := func(a, b int) bool { return a > 0 && b > 0 && a > b }
	if over(d.TightGB, d.LowGB) || over(d.CriticalGB, d.TightGB) || over(d.CriticalGB, d.LowGB) {
		return errors.New("disk: critical_gb, tight_gb and low_gb must go up in that order")
	}
	return nil
}
