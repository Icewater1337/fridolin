// Package selfheal decides what happens to a failure before the owner
// hears of it: repair it, wait to repair it again, or escalate. It keeps
// the log of every failure and repair attempt, which the dashboard lists.
// It does no repair itself: the detectors and repair actions call it.
package selfheal

import (
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
)

// Sources of failure events.
const (
	SourceScheduledRun = "scheduled_run"
	SourceThreadStall  = "thread_stall"
	SourceCI           = "ci_red"
	SourceNodeOffline  = "node_offline"
	SourceLoginExpired = "login_expired"
)

// Record is one line of the log: a failure seen (Action "failure") or a
// repair attempt and how it ended.
type Record struct {
	Time    time.Time `json:"time"`
	Key     string    `json:"key"`    // one failure: source + subject, e.g. "ci_red:owner/repo#12"
	Source  string    `json:"source"` // one of the Source constants
	Action  string    `json:"action"` // "failure", "retry", "rerun_ci", "restart", "move", "file_issue", "escalate", "pause", "resume", "stop_silent", "runbook", "suggest_allowlist"
	Outcome string    `json:"outcome"`
	Detail  string    `json:"detail,omitempty"`
}

// Outcomes of a record.
const (
	OutcomeOK     = "ok"
	OutcomeFailed = "failed"
	OutcomeDryRun = "dry_run" // log mode: what repair would have done
)

// Step is what Decide tells the caller to do.
type Step int

const (
	Off      Step = iota // watcher off: behave as before
	Repair               // try the next repair now
	Wait                 // backing off, try later (see Decision.Next)
	Escalate             // tell the owner
)

// Decision is Decide's answer.
type Decision struct {
	Step   Step
	Reason string
	Next   time.Time // when Wait ends
	// Attempts is the repairs of this failure that failed so far.
	Attempts int
}

// criticalWords maps a class to the words that mark a failure as that
// class. A match is deliberately broad: a false alarm asks the owner, a
// miss repairs something that should have been asked.
var criticalWords = map[string][]string{
	"data_loss": {"data loss", "corrupt", "disk full", "no space left", "bridge.db", "restore failed", "backup failed", "database is locked"},
	"security":  {"secret", "token leak", "unauthorized", "forbidden", "permission denied", "credential", "intrusion", "vulnerab"},
	"money":     {"payment", "invoice", "billing", "charge", "refund", "purchase", "quota exceeded", "budget"},
	"outbound":  {"sent to", "send to", "email to", "whatsapp to", "message to", "post to", "reply to", "send_email"},
}

// Classify returns the critical classes that text, the failure's
// description, falls in, in the order of config.SelfHealClasses.
func Classify(text string) []string {
	t := strings.ToLower(text)
	var out []string
	for _, class := range config.SelfHealClasses {
		for _, w := range criticalWords[class] {
			if strings.Contains(t, w) {
				out = append(out, class)
				break
			}
		}
	}
	return out
}

// Backoff is the wait after the nth failed attempt (n >= 1): base, then
// double each time, capped.
func Backoff(cfg config.SelfHealConfig, n int) time.Duration {
	d := time.Duration(cfg.BackoffSeconds) * time.Second
	limit := time.Duration(cfg.BackoffMaxMinutes) * time.Minute
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// Decide says what to do with a failure described by text, given the log
// records of that one failure (oldest first) and the time now.
func Decide(cfg config.SelfHealConfig, text string, history []Record, now time.Time) Decision {
	if cfg.Mode == "off" || cfg.Mode == "" {
		return Decision{Step: Off, Reason: "self-heal is off"}
	}
	for _, c := range Classify(text) {
		if slices.Contains(cfg.Critical, c) {
			return Decision{Step: Escalate, Reason: "critical: " + c}
		}
	}
	var first, last time.Time
	failed := 0
	for _, r := range history {
		switch r.Action {
		case "resolved": // it was fixed once: what came before no longer counts
			first, last, failed = time.Time{}, time.Time{}, 0
			continue
		case "failure", "escalate":
		default:
			if r.Outcome == OutcomeFailed {
				failed++
				last = r.Time
			}
		}
		if first.IsZero() {
			first = r.Time
		}
	}
	if !first.IsZero() && now.Sub(first) >= time.Duration(cfg.EscalateAfterHours)*time.Hour {
		return Decision{Step: Escalate, Reason: "still broken after the time limit", Attempts: failed}
	}
	if failed >= cfg.MaxAttempts {
		return Decision{Step: Escalate, Reason: "repair failed after the attempt limit", Attempts: failed}
	}
	if failed > 0 {
		// The first retry waited Backoff(1): after failed retries, the next waits twice as long.
		if next := last.Add(Backoff(cfg, failed+1)); now.Before(next) {
			return Decision{Step: Wait, Reason: "backing off", Next: next, Attempts: failed}
		}
	}
	return Decision{Step: Repair, Attempts: failed}
}

// protected names what no repair may touch, however it got the path.
// Any part whose name contains "secrets" is protected too.
var protected = []string{"bridge.db", ".fridolin", ".env", "vault"}

// Protected reports whether path is, or lies under, a protected path.
func Protected(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		for _, p := range protected {
			if strings.EqualFold(part, p) || strings.HasPrefix(strings.ToLower(part), "bridge.db") || strings.Contains(strings.ToLower(part), "secrets") {
				return true
			}
		}
	}
	return false
}

// ConsecutiveFailed counts the failed runs at the start of statuses, a
// scheduled agent's run statuses newest first, up to the first run that
// ended well. Runs that say nothing about the agent (stopped by the
// owner, refused, dropped, skipped, interrupted) are passed over.
func ConsecutiveFailed(statuses []string) int {
	n := 0
	for _, s := range statuses {
		switch s {
		case "failed":
			n++
		case "ok", "nothing", "gated":
			return n
		}
	}
	return n
}
