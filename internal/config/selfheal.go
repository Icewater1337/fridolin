package config

import (
	"fmt"
	"regexp"
	"slices"
)

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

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
	// The doctor (selfheal.Apply) checks every DoctorIntervalMinutes
	// (default 60) for a node offline DoctorOfflineHours (3) or more, and a
	// queue whose oldest item waited DoctorQueueHours (6) or more. It acts
	// only in mode "on" and never merges anything.
	DoctorIntervalMinutes int `json:"doctor_interval_minutes,omitempty"`
	DoctorOfflineHours    int `json:"doctor_offline_hours,omitempty"`
	DoctorQueueHours      int `json:"doctor_queue_hours,omitempty"`
	// Repos are the repositories, as names of the GitHub app owner's, in
	// which repair may rerun a failed CI run and file an issue (default
	// fridolin and fride). Nothing is done anywhere else.
	Repos []string `json:"repos,omitempty"`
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
	DefaultSelfHealDoctorInterval     = 60
	DefaultSelfHealDoctorOfflineHours = 3
	DefaultSelfHealDoctorQueueHours   = 6
	DefaultSelfHealSilentRunMinutes   = 15
)

func fillSelfHealDefaults(s *SelfHealConfig) {
	if s.Mode == "" {
		s.Mode = "on"
	}
	if s.Critical == nil {
		s.Critical = slices.Clone(SelfHealClasses)
	}
	if s.Repos == nil {
		s.Repos = []string{"fridolin", "fride"}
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
		{&s.DoctorIntervalMinutes, DefaultSelfHealDoctorInterval},
		{&s.DoctorOfflineHours, DefaultSelfHealDoctorOfflineHours},
		{&s.DoctorQueueHours, DefaultSelfHealDoctorQueueHours},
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
	for _, r := range s.Repos {
		if !repoNameRE.MatchString(r) {
			return fmt.Errorf("selfheal.repos: %q is not a repository name", r)
		}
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
		{"selfheal.doctor_interval_minutes", s.DoctorIntervalMinutes, 5, 24 * 60},
		{"selfheal.doctor_offline_hours", s.DoctorOfflineHours, 1, 24 * 30},
		{"selfheal.doctor_queue_hours", s.DoctorQueueHours, 1, 24 * 30},
		{"selfheal.silent_run_minutes", s.SilentRunMinutes, 1, 24 * 60},
	} {
		if n.value < n.min || n.value > n.max {
			return fmt.Errorf("%s must be between %d and %d, or 0 for the default, not %d", n.name, n.min, n.max, n.value)
		}
	}
	return nil
}
