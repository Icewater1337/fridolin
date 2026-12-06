package app

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/sched"
	"github.com/Icewater1337/fridolin/internal/selfheal"
)

// selfhealStore is the failure and repair log, in the data dir.
func (b *App) selfhealStore() *selfheal.Store { return b.healStore }

// selfhealRunbook is the fixes that worked, which the repair step consults.
func (b *App) selfhealRunbook() *selfheal.Runbook { return b.healRunbook }

func (b *App) newSelfHealAPI() *httpapi.SelfHealAPI {
	return &httpapi.SelfHealAPI{
		Mode:   func() string { return b.cfgs.Get().SelfHeal.Mode },
		Recent: b.selfhealStore().Recent,
	}
}

// selfhealEngine is the repair step's log and rules, as configured now.
func (b *App) selfhealEngine() *selfheal.Engine {
	return &selfheal.Engine{Store: b.selfhealStore(), Cfg: func() config.SelfHealConfig { return b.cfgs.Get().SelfHeal }}
}

func healKey(r sched.Run) string {
	return selfheal.SourceScheduledRun + ":" + sched.Key(r.Brain, r.Agent)
}

// heal is a scheduled agent's failed run going to the repair step first:
// true when it will retry the run after a backoff, so that the owner is
// not told yet. False (the owner is told as before) when self-heal is not
// on, the failure is critical, the limits are spent, or the schedule did
// not start the run (manual, missed, restart-retry, FrIDE). A run that sent
// anything is never retried: a retry could send it twice.
func (a *agents) heal(ar *agentRun, why string) bool {
	r := ar.run
	eng := a.b.selfhealEngine()
	key := healKey(r)
	if r.Trigger == sched.TriggerSelfHeal {
		eng.Attempt(key, selfheal.SourceScheduledRun, "retry", selfheal.OutcomeFailed, why)
	}
	d := eng.Failure(key, selfheal.SourceScheduledRun, ar.agent.Name+" "+why)
	if d.Step != selfheal.Repair && d.Step != selfheal.Wait {
		return false
	}
	// Only the schedule's own runs: the owner who pressed Run hears at
	// once, and a restart-retry promised it is not retried again.
	if r.Sent || r.Kind != sched.KindBrain || (r.Trigger != sched.TriggerSchedule && r.Trigger != sched.TriggerSelfHeal) {
		eng.Attempt(key, selfheal.SourceScheduledRun, "escalate", selfheal.OutcomeOK, "not retried: it sent something, or is not a brain run the schedule started")
		return false
	}
	delay := time.Until(d.Next)
	if d.Step == selfheal.Repair {
		delay = selfheal.Backoff(a.b.cfgs.Get().SelfHeal, d.Attempts+1)
	}
	time.AfterFunc(max(delay, 0), func() { a.healRetry(ar, key, why) })
	return true
}

// healRetry starts the retry heal planned. A retry that cannot start tells
// the owner what failed, as it would have at once. shortcut: a retry
// waiting while the bridge restarts is lost, and so is the notice; the
// agent's next scheduled run goes on as usual.
func (a *agents) healRetry(ar *agentRun, key, why string) {
	r := ar.run
	eng := a.b.selfhealEngine()
	if a.isStopping() {
		return
	}
	fail := func(reason string) {
		eng.Attempt(key, selfheal.SourceScheduledRun, "retry", selfheal.OutcomeFailed, reason)
		eng.Attempt(key, selfheal.SourceScheduledRun, "escalate", selfheal.OutcomeOK, reason)
		if notice := a.failureNotice(ar, why); notice != "" {
			if err := a.b.pipeline.Notice(context.Background(), ar.chat, notice); err != nil {
				log.Printf("brain %s: scheduled agent %s: telling the chat it failed: %v", r.Brain, r.Agent, err)
			}
		}
	}
	br := a.b.brainMgr.Get(r.Brain)
	if br == nil {
		fail("the brain is gone")
		return
	}
	s, found := br.Manifest().ScheduleNamed(r.Agent)
	if !found || !s.IsEnabled() || s.Revision() != r.Rev {
		fail("the agent was removed, paused or changed")
		return
	}
	if _, err := a.startWith(br, s, startOpts{trigger: sched.TriggerSelfHeal, retryOf: r.ID}); err != nil {
		if errors.Is(err, errAgentRunning) {
			eng.Attempt(key, selfheal.SourceScheduledRun, "retry", selfheal.OutcomeOK, "skipped: its next run started already")
			return
		}
		fail(err.Error())
		return
	}
	eng.Attempt(key, selfheal.SourceScheduledRun, "retry", "started", "")
}

// healed tells the repair step that a run of ar's agent worked.
func (a *agents) healed(ar *agentRun) {
	eng := a.b.selfhealEngine()
	if ar.run.Trigger == sched.TriggerSelfHeal {
		eng.Attempt(healKey(ar.run), selfheal.SourceScheduledRun, "retry", selfheal.OutcomeOK, "")
	}
	eng.Resolved(healKey(ar.run), selfheal.SourceScheduledRun)
}
