package selfheal

import (
	"fmt"
	"time"
)

// SourceDoctor is the source of the records of the doctor, the hourly
// backstop for what the event-driven watcher cannot see.
const SourceDoctor = "doctor"

// Finding is one thing the doctor found, and optionally a fix.
type Finding struct {
	Check   string // "node_offline", "queue_stale", "stuck_prompt", "pr_ready"
	Subject string // what it is about, e.g. a node name
	Detail  string
	Fix     *Fix
}

// Fix is a repair the doctor may do for a finding, only an action in
// SafeActions, and only in mode "on".
type Fix struct {
	Action string
	Run    func() error
}

// SafeActions are the only actions a doctor fix may have. Merging, and
// anything that sends a message to another person or spends money, is not
// among them and never will be: a pull request is merged only when the
// owner asks.
var SafeActions = map[string]bool{"nudge": true, "restart": true, "rerun": true}

// resurface is how long a finding stays quiet in the log once recorded.
const resurface = 24 * time.Hour

// Apply records the findings in the attempt log and, in mode "on", runs
// their safe fixes. Mode "off" does nothing; "log" records what a fix would
// have done. A finding already recorded within 24 hours is not recorded
// again (its fix is not tried again either). It returns the findings it
// recorded.
func Apply(mode string, findings []Finding, store *Store, now time.Time) ([]Finding, error) {
	if mode == "" || mode == "off" {
		return nil, nil
	}
	var done []Finding
	for _, f := range findings {
		key := fmt.Sprintf("%s:%s:%s", SourceDoctor, f.Check, f.Subject)
		hist, err := store.History(key)
		if err != nil {
			return done, err
		}
		if n := len(hist); n > 0 && now.Sub(hist[n-1].Time) < resurface {
			continue
		}
		if err := store.Add(Record{Time: now, Key: key, Source: SourceDoctor, Action: "failure", Outcome: OutcomeFailed, Detail: f.Detail}); err != nil {
			return done, err
		}
		done = append(done, f)
		if f.Fix == nil {
			continue
		}
		rec := Record{Time: now, Key: key, Source: SourceDoctor, Action: f.Fix.Action}
		switch {
		case !SafeActions[f.Fix.Action]:
			rec.Outcome, rec.Detail = OutcomeFailed, "refused: not a safe action"
		case mode != "on" || f.Fix.Run == nil:
			rec.Outcome = OutcomeDryRun
		default:
			if err := f.Fix.Run(); err != nil {
				rec.Outcome, rec.Detail = OutcomeFailed, err.Error()
			} else {
				rec.Outcome = OutcomeOK
			}
		}
		if err := store.Add(rec); err != nil {
			return done, err
		}
	}
	return done, nil
}

// NodeState is a node as the doctor sees it.
type NodeState struct {
	Name    string
	Online  bool
	Offline time.Duration // since it was last heard from
}

// NodesOffline finds the nodes offline for at least after.
func NodesOffline(nodes []NodeState, after time.Duration) []Finding {
	var out []Finding
	for _, n := range nodes {
		if !n.Online && n.Offline >= after {
			out = append(out, Finding{Check: "node_offline", Subject: n.Name,
				Detail: fmt.Sprintf("node %s has been offline for %s", n.Name, n.Offline.Round(time.Minute))})
		}
	}
	return out
}

// QueueItem is something waiting in a queue (the FrIDE inbox, the
// fix-bugs queue).
type QueueItem struct {
	Queue, ID string
	Waiting   time.Duration
}

// QueuesStale finds the queues whose oldest item has waited at least
// after: one finding per queue, which is then not moving.
func QueuesStale(items []QueueItem, after time.Duration) []Finding {
	oldest := map[string]QueueItem{}
	var order []string
	for _, it := range items {
		cur, ok := oldest[it.Queue]
		if !ok {
			order = append(order, it.Queue)
		}
		if !ok || it.Waiting > cur.Waiting {
			oldest[it.Queue] = it
		}
	}
	var out []Finding
	for _, q := range order {
		if it := oldest[q]; it.Waiting >= after {
			out = append(out, Finding{Check: "queue_stale", Subject: q,
				Detail: fmt.Sprintf("the oldest item of the %s queue (%s) has waited %s", q, it.ID, it.Waiting.Round(time.Minute))})
		}
	}
	return out
}

// Tab is a FrIDE tab as the doctor sees it.
type Tab struct {
	Name         string
	AtPermission bool          // it waits at a permission prompt
	For          time.Duration // for how long
	Nudge        func() error  // answers the tab's prompt as the owner's rules allow; nil if it cannot
}

// StuckPrompts finds the tabs stuck at a permission prompt for at least
// after; the fix is a nudge, when the tab has one.
func StuckPrompts(tabs []Tab, after time.Duration) []Finding {
	var out []Finding
	for _, t := range tabs {
		if !t.AtPermission || t.For < after {
			continue
		}
		f := Finding{Check: "stuck_prompt", Subject: t.Name, Detail: fmt.Sprintf("FrIDE tab %s has waited %s at a permission prompt", t.Name, t.For.Round(time.Minute))}
		if t.Nudge != nil {
			f.Fix = &Fix{Action: "nudge", Run: t.Nudge}
		}
		out = append(out, f)
	}
	return out
}

// PR is a pull request as the doctor sees it.
type PR struct {
	Repo          string
	Number        int
	CIGreen       bool
	MergeAsked    bool // the owner asked for it to be merged
	Merged        bool
	DraftOrClosed bool
}

// PRsReady finds the pull requests with green CI that the owner asked to
// merge and that still sit open. There is no fix: the doctor never merges,
// it only says so on the dashboard.
func PRsReady(prs []PR) []Finding {
	var out []Finding
	for _, p := range prs {
		if p.CIGreen && p.MergeAsked && !p.Merged && !p.DraftOrClosed {
			out = append(out, Finding{Check: "pr_ready", Subject: fmt.Sprintf("%s#%d", p.Repo, p.Number),
				Detail: fmt.Sprintf("%s#%d has green CI and you asked to merge it, but it is still open", p.Repo, p.Number)})
		}
	}
	return out
}
