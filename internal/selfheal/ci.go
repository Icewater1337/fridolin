package selfheal

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/ghapp"
)

// CI steps, what CIStep says to do with a red run.
type CIStep int

const (
	CISkip      CIStep = iota // nothing: green, running, stale, superseded or already handled
	CIRerun                   // rerun its failed jobs
	CIFileIssue               // reruns did not help: file one issue
	CIEscalate                // critical: no repair, the owner decides
)

// CIKey is the failure key of a run.
func CIKey(repo string, id int64) string { return fmt.Sprintf("%s:%s#%d", SourceCI, repo, id) }

// ownRun is whether run's branch is in repo itself. A fork's pull request
// is a stranger's: no Actions minutes are spent on it (a run with no head
// repository is treated the same).
func ownRun(repo string, r ghapp.WorkflowRun) bool {
	return strings.EqualFold(r.HeadRepository.FullName, repo)
}

// CINewest keeps, of runs (newest first), the newest of each workflow and
// branch: an older red run that a newer run replaced is not a failure.
func CINewest(repo string, runs []ghapp.WorkflowRun) []ghapp.WorkflowRun {
	type k struct{ name, branch string }
	seen := map[k]bool{}
	var out []ghapp.WorkflowRun
	for _, r := range runs {
		if !ownRun(repo, r) {
			continue
		}
		if key := (k{r.Name, r.Branch}); !seen[key] {
			seen[key] = true
			out = append(out, r)
		}
	}
	return out
}

// CIDecide says what to do with run, the newest of its workflow and
// branch, given the log records of its failure key. A rerun is bounded by
// max_attempts (GitHub counts them in run_attempt); a run that stays red
// gets one issue, so that the fix-bugs agent can take it; a run older than
// escalate_after_hours is left alone.
func CIDecide(cfg config.SelfHealConfig, repo string, run ghapp.WorkflowRun, history []Record, now time.Time) (CIStep, string) {
	switch {
	case !ownRun(repo, run):
		return CISkip, "run of a fork"
	case run.Status != "completed" || run.Conclusion != "failure":
		return CISkip, "not a failed run"
	case now.Sub(run.Updated) > time.Duration(cfg.EscalateAfterHours)*time.Hour:
		return CISkip, "older than the time limit"
	case slices.ContainsFunc(history, func(r Record) bool {
		// a failed attempt is not handled: the next tick tries again
		done := r.Outcome == OutcomeOK || (cfg.Mode == "log" && r.Outcome == OutcomeDryRun)
		return done && (r.Action == "file_issue" || r.Action == "escalate")
	}):
		return CISkip, "already handled"
	}
	for _, c := range Classify(run.Name) {
		if slices.Contains(cfg.Critical, c) {
			return CIEscalate, "critical: " + c
		}
	}
	if run.Attempt-1 < cfg.MaxAttempts {
		return CIRerun, fmt.Sprintf("rerun %d of %d", run.Attempt, cfg.MaxAttempts)
	}
	return CIFileIssue, "still red after the reruns"
}
