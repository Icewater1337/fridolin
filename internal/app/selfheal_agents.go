package app

import (
	"fmt"
	"log"
	"time"

	brainruntime "github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/sched"
	"github.com/Icewater1337/fridolin/internal/selfheal"
)

// The self-heal watcher's hooks into the scheduled agents (docs/SELFHEAL.md):
// a repeatedly failing agent is paused, a run gone silent is stopped, and
// both are logged to the attempt log. Mode "off" does nothing, "log" only
// records what would happen.

// healLog adds r to the attempt log; a failure to write it is logged, never
// raised: the watcher must not break a run.
func (a *agents) healLog(r selfheal.Record) {
	if err := a.b.selfhealStore().Add(r); err != nil {
		log.Printf("self-heal: %v", err)
	}
}

func healOutcome(cfg config.SelfHealConfig) string {
	if cfg.Mode == "on" {
		return selfheal.OutcomeOK
	}
	return selfheal.OutcomeDryRun
}

// healAfter is called when run r ended and was recorded in the history:
// a successful manual run resumes an agent the watcher paused; a failed
// one is logged, and pauses the agent once it failed
// selfheal.pause_after_failures runs in a row. It returns how many failed
// runs in a row it paused the agent for, 0 when it did not pause it.
func (a *agents) healAfter(r sched.Run) int {
	cfg := a.b.cfgs.Get().SelfHeal
	key := "scheduled_run:" + sched.Key(r.Brain, r.Agent)
	if (r.Status == sched.StatusOK || r.Status == sched.StatusNothing) && r.Trigger == sched.TriggerManual {
		// Undoing the watcher's own pause is allowed in any mode.
		resumed := false
		if err := a.store.Update(r.Brain, r.Agent, func(st *sched.AgentState) bool {
			if !st.Paused || st.PausedBy != "selfheal" {
				return false
			}
			st.Paused, st.PausedAt, st.PausedBy, resumed = false, time.Time{}, "", true
			return true
		}); err != nil {
			log.Printf("self-heal: %v", err)
		}
		if resumed {
			// The repair worked: remember the failure that led to it and
			// what fixed it, so that the repair step tries it first next time.
			if hist, err := a.b.selfhealStore().History(key); err == nil {
				for i := len(hist) - 1; i >= 0; i-- {
					if hist[i].Action == "failure" {
						if _, err := a.b.selfhealRunbook().Learn(selfheal.SourceScheduledRun, hist[i].Detail, "manual_rerun", "a manual run of the agent succeeded after it was paused", time.Now()); err != nil {
							log.Printf("self-heal: %v", err)
						}
						break
					}
				}
			}
			a.healLog(selfheal.Record{Key: key, Source: selfheal.SourceScheduledRun, Action: "resume", Outcome: selfheal.OutcomeOK,
				Detail: "a manual run " + r.ID + " succeeded"})
		}
		return 0
	}
	if cfg.Mode == "off" || cfg.Mode == "" || r.Status != sched.StatusFailed {
		return 0
	}
	detail := r.Error
	if sig := r.ToolSignal(); sig != "" {
		detail += " (" + sig + ")"
	}
	a.healLog(selfheal.Record{Key: key, Source: selfheal.SourceScheduledRun, Action: "failure", Outcome: selfheal.OutcomeFailed, Detail: detail})
	// The runbook first: a fix that worked for this kind of failure before.
	if e, ok, err := a.b.selfhealRunbook().Lookup(selfheal.SourceScheduledRun, detail); err != nil {
		log.Printf("self-heal: %v", err)
	} else if ok {
		a.healLog(selfheal.Record{Key: key, Source: selfheal.SourceScheduledRun, Action: "runbook", Outcome: selfheal.OutcomeOK,
			Detail: fmt.Sprintf("known failure: %s (worked %d times); the repair step tries it first", e.Fix, e.Successes)})
	}
	runs, err := a.store.Runs(r.Brain, r.Agent, cfg.PauseAfterFailures+10)
	if err != nil {
		log.Printf("self-heal: %v", err)
		return 0
	}
	statuses := make([]string, len(runs))
	for i, run := range runs {
		statuses[i] = run.Status
	}
	n := selfheal.ConsecutiveFailed(statuses)
	if n < cfg.PauseAfterFailures {
		return 0
	}
	paused := false
	if err := a.store.Update(r.Brain, r.Agent, func(st *sched.AgentState) bool {
		if st.Paused {
			return false
		}
		paused = true
		if cfg.Mode != "on" {
			return false
		}
		st.Paused, st.PausedAt, st.PausedBy = true, time.Now(), "selfheal"
		return true
	}); err != nil {
		log.Printf("self-heal: %v", err)
		return 0
	}
	if !paused {
		return 0
	}
	a.healLog(selfheal.Record{Key: key, Source: selfheal.SourceScheduledRun, Action: "pause", Outcome: healOutcome(cfg),
		Detail: fmt.Sprintf("%d failed runs in a row; it resumes after a successful manual run", n)})
	if cfg.Mode != "on" {
		return 0
	}
	return n
}

// healSilent stops the brain runs that wrote no log line for
// selfheal.silent_run_minutes (mode "on"; "log" notes them once). The run
// ends as failed, which healAfter then counts.
func (a *agents) healSilent(now time.Time) {
	cfg := a.b.cfgs.Get().SelfHeal
	if cfg.Mode == "off" || cfg.Mode == "" {
		return
	}
	limit := time.Duration(cfg.SilentRunMinutes) * a.b.waits.runTimeoutUnit
	a.mu.Lock()
	var silent []*agentRun
	for _, ar := range a.running {
		if ar.run.Kind == sched.KindBrain && !ar.silentSeen && ar.log.Idle(now) > limit {
			ar.silentSeen = true
			silent = append(silent, ar)
		}
	}
	a.mu.Unlock()
	for _, ar := range silent {
		key := "scheduled_run:" + sched.Key(ar.run.Brain, ar.run.Agent)
		detail := fmt.Sprintf("no output or tool use for %d minutes", cfg.SilentRunMinutes)
		if cfg.Mode == "on" && a.stopSilent(ar, now, limit) {
			a.healLog(selfheal.Record{Key: key, Source: selfheal.SourceScheduledRun, Action: "stop_silent", Outcome: selfheal.OutcomeOK, Detail: detail})
		} else if cfg.Mode == "on" {
			// Not in its lane yet, or only just started there (#1005):
			// the next look tries again.
			a.mu.Lock()
			ar.silentSeen = false
			a.mu.Unlock()
		} else {
			a.healLog(selfheal.Record{Key: key, Source: selfheal.SourceScheduledRun, Action: "stop_silent", Outcome: selfheal.OutcomeDryRun, Detail: detail})
		}
	}
}

// stopSilent stops ar's run in its brain's background lane, if that lane
// runs it (not another agent's) and has for longer than limit, and marks
// it so that it ends as failed. Time spent queued is not silence.
func (a *agents) stopSilent(ar *agentRun, now time.Time, limit time.Duration) bool {
	br := a.b.brainMgr.Get(ar.run.Brain)
	if br == nil {
		return false
	}
	cur := br.Snapshot().Background
	if cur == nil || cur.Chat != chat.ScheduleChatPrefix+ar.run.Agent || cur.Source != chat.SourceScheduled || now.Sub(cur.Started) <= limit {
		return false
	}
	a.mu.Lock()
	ar.silentStop = true
	a.mu.Unlock()
	_, err := br.StopLaneRun(brainruntime.LaneBackground, cur.Started)
	return err == nil
}
