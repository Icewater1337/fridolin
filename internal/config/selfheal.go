package config

import (
	"fmt"
	"slices"
)

// SelfHealConfig is the self-heal watcher (internal/selfheal): a failure
// goes to a repair step before it reaches the owner. On by default.
type SelfHealConfig struct {
	// Mode is "off" (nothing is recorded or done), "log" (every
	// failure and what repair would do is recorded, nothing is done, the
	// owner is told as before) or "on" (the default: repair acts, and the owner is told
	// only what Escalate says).
	Mode string `json:"mode,omitempty"`
	// MaxAttempts bounds the repairs tried for one failure (default 3).
	MaxAttempts int `json:"max_attempts,omitempty"`
	// BackoffSeconds is the wait before the second attempt; each next one
	// waits twice as long, up to BackoffMaxMinutes (defaults 60 and 240).
	BackoffSeconds    int `json:"backoff_seconds,omitempty"`
	BackoffMaxMinutes int `json:"backoff_max_minutes,omitempty"`
	// EscalateAfterHours tells the owner of a failure still unrepaired
	// after this long (default 24).
	EscalateAfterHours int `json:"escalate_after_hours,omitempty"`
	// Critical lists the classes of failure that always go to the owner,
	// never repaired alone (default: data_loss, security, money, outbound).
	Critical []string `json:"critical,omitempty"`
	// PauseAfterFailures pauses a scheduled agent after this many failed
	// runs in a row (default 3), and SilentRunMinutes stops a brain run
	// that wrote no log line (output or tool use) for this long (default
	// 15). Both act only in mode "on"; "log" records what they would do.
	PauseAfterFailures int `json:"pause_after_failures,omitempty"`
	SilentRunMinutes   int `json:"silent_run_minutes,omitempty"`
	// KeepDays is how long the attempt log is kept (default 30).
	KeepDays int `json:"keep_days,omitempty"`
}

// Failure classes a SelfHealConfig.Critical may name.
var SelfHealClasses = []string{"data_loss", "security", "money", "outbound"}

// Defaults of the self-heal watcher.
const (
	DefaultSelfHealMaxAttempts        = 3
	DefaultSelfHealBackoffSeconds     = 60
	DefaultSelfHealBackoffMaxMinutes  = 240
	DefaultSelfHealEscalateAfterHours = 24
	DefaultSelfHealKeepDays           = 30
	DefaultSelfHealPauseAfterFailures = 3
	DefaultSelfHealSilentRunMinutes   = 15
)

func fillSelfHealDefaults(s *SelfHealConfig) {
	if s.Mode == "" {
		s.Mode = "on"
	}
	if s.Critical == nil {
		s.Critical = slices.Clone(SelfHealClasses)
	}
	for _, d := range []struct {
		p *int
		v int
	}{
		{&s.MaxAttempts, DefaultSelfHealMaxAttempts},
		{&s.BackoffSeconds, DefaultSelfHealBackoffSeconds},
		{&s.BackoffMaxMinutes, DefaultSelfHealBackoffMaxMinutes},
		{&s.EscalateAfterHours, DefaultSelfHealEscalateAfterHours},
		{&s.KeepDays, DefaultSelfHealKeepDays},
		{&s.PauseAfterFailures, DefaultSelfHealPauseAfterFailures},
		{&s.SilentRunMinutes, DefaultSelfHealSilentRunMinutes},
	} {
		if *d.p == 0 {
			*d.p = d.v
		}
	}
}

func (s SelfHealConfig) validate() error {
	if !slices.Contains([]string{"off", "log", "on"}, s.Mode) {
		return fmt.Errorf(`selfheal.mode must be "off", "log" or "on", not %q`, s.Mode)
	}
	for _, c := range s.Critical {
		if !slices.Contains(SelfHealClasses, c) {
			return fmt.Errorf("selfheal.critical: %q is not one of %v", c, SelfHealClasses)
		}
	}
	for _, n := range []struct {
		name     string
		value    int
		min, max int
	}{
		{"selfheal.max_attempts", s.MaxAttempts, 1, 20},
		{"selfheal.backoff_seconds", s.BackoffSeconds, 1, 86400},
		{"selfheal.backoff_max_minutes", s.BackoffMaxMinutes, 1, 7 * 24 * 60},
		{"selfheal.escalate_after_hours", s.EscalateAfterHours, 1, 24 * 30},
		{"selfheal.keep_days", s.KeepDays, 1, 3650},
		{"selfheal.pause_after_failures", s.PauseAfterFailures, 1, 100},
		{"selfheal.silent_run_minutes", s.SilentRunMinutes, 1, 24 * 60},
	} {
		if n.value < n.min || n.value > n.max {
			return fmt.Errorf("%s must be between %d and %d, or 0 for the default, not %d", n.name, n.min, n.max, n.value)
		}
	}
	return nil
}
