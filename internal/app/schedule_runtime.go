package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/examples"
	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/audit"
	brainruntime "github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/history"
	"github.com/Icewater1337/fridolin/internal/housekeeping"
	"github.com/Icewater1337/fridolin/internal/intent"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/sched"
	"github.com/Icewater1337/fridolin/internal/skill"
	"github.com/Icewater1337/fridolin/internal/store"
	"github.com/Icewater1337/fridolin/internal/textx"
)

// scheduleTemplates are the built-in tasks of scheduled agents
// (examples/schedules), read once at startup like the brain templates.
var scheduleTemplates = mustScheduleTemplates()

func mustScheduleTemplates() []sched.Template {
	list, err := sched.Templates(examples.FS, "schedules")
	if err != nil {
		panic("the built-in schedule templates: " + err.Error())
	}
	return list
}

func scheduleTemplate(name string) (sched.Template, bool) {
	i := slices.IndexFunc(scheduleTemplates, func(t sched.Template) bool { return t.Name == name })
	if i < 0 {
		return sched.Template{}, false
	}
	return scheduleTemplates[i], true
}

// agents runs the brains' scheduled agents (docs/BRAINS.md, "Scheduled
// agents"): the scheduler's tick starts the ones that fell due, the
// dashboard and the CLI start one now, and each run's result goes where
// its agent says. Their state, history and logs are in sched.Store.
type agents struct {
	b     *App
	store *sched.Store

	mu sync.Mutex
	// running are the runs in progress, by agent key (sched.Key), and
	// byID the same by run id, which a brain run's message carries.
	running map[string]*agentRun
	byID    map[string]*agentRun
	// recovered is set once the runs a stop cut short were ended, and
	// retries are those of them that may run once more, which the first
	// tick starts, once the brains run (retryInterrupted).
	recovered bool
	retries   []sched.Run
	// stopping is set as the bridge stops: a brain run the stop cuts
	// short, or finds waiting, is left running in the store, for the next
	// start to find interrupted (cut). ctx ends then too, which stops the
	// gates that run.
	stopping bool
	ctx      context.Context
	cancel   context.CancelFunc
	// frideWaiting is FrIDE's news for an agent, by agent key, that waits
	// for a run of it: one at a time, and what arrives meanwhile goes into
	// the next.
	frideWaiting map[string][]string
	// frideLast is when FrIDE's news last started a run of each agent,
	// and frideLater the timer of the next one, which waits.frideAgentGap
	// keeps apart (#306).
	frideLast  map[string]time.Time
	frideLater map[string]*time.Timer
	// doctorLast is when the self-heal doctor last ran (guarded by mu).
	doctorLast time.Time
}

// agentRun is one run in progress.
type agentRun struct {
	run   sched.Run
	agent manifest.Schedule
	// chat is where the result goes, "" for nowhere.
	chat string
	log  *sched.Log
	// What the policy gives a brain run (admitScheduled).
	risk    skill.Risk
	timeout time.Duration
	// fride is FrIDE's news a TriggerFride run handles.
	fride []string
	// gateData is what the agent's gate handed the run, as JSON.
	gateData string
	// silentSeen: the self-heal watcher saw the run go silent; silentStop:
	// it stopped it for that, so the run ends as failed. Guarded by agents.mu.
	silentSeen, silentStop bool
}

func newAgents(b *App, layout config.Layout) *agents {
	ctx, cancel := context.WithCancel(context.Background())
	return &agents{b: b, store: sched.NewStore(layout.Schedules()),
		running: map[string]*agentRun{}, byID: map[string]*agentRun{}, frideWaiting: map[string][]string{},
		frideLast: map[string]time.Time{}, frideLater: map[string]*time.Timer{}, ctx: ctx, cancel: cancel}
}

// recover ends, once, the runs the state says are running: the bridge
// stopped while they ran. Those that may run once more wait for the
// first tick (retryInterrupted).
func (a *agents) recover(now time.Time) {
	a.mu.Lock()
	done := a.recovered
	a.recovered = true
	a.mu.Unlock()
	if done {
		return
	}
	runs, err := a.store.Interrupted(now)
	if err != nil {
		log.Printf("scheduled agents: %v", err)
	}
	var retries []sched.Run
	for _, r := range runs {
		log.Printf("brain %s: scheduled agent %s: run %s was cut short when the bridge stopped", r.Brain, r.Agent, r.ID)
		if r.Retry {
			retries = append(retries, r.Run)
		}
	}
	a.mu.Lock()
	a.retries = retries
	a.mu.Unlock()
}

// retryInterrupted starts, once, one more run of each agent whose run the
// last stop cut short and may run again (sched.Run.Retryable): if the
// agent's approved schedule is still the one that run started under, it
// runs on its schedule (not paused, not switched off, schedules.enabled
// on) and its retry_interrupted is not false. The retry's message tells
// it to check what the cut run did first (sched.Message). An agent whose
// next run started already gets none.
func (a *agents) retryInterrupted(cfg config.SchedulesSettings, states map[string]sched.AgentState) {
	a.mu.Lock()
	runs := a.retries
	a.retries = nil
	a.mu.Unlock()
	for _, r := range runs {
		br := a.b.brainMgr.Get(r.Brain)
		var s manifest.Schedule
		found := false
		if br != nil {
			s, found = br.Manifest().ScheduleNamed(r.Agent)
		}
		why := ""
		switch {
		case !found:
			why = "the agent no longer runs"
		case !s.RetriesInterrupted():
			why = "its retry_interrupted is false"
		case !cfg.Enabled:
			why = "schedules.enabled is off"
		case !s.IsEnabled() || states[sched.Key(r.Brain, r.Agent)].Paused:
			why = "it is paused or switched off"
		case r.Rev == "" || r.Rev != s.Revision():
			why = "its schedule changed since"
		}
		if why != "" {
			log.Printf("brain %s: scheduled agent %s: run %s is not retried: %s", r.Brain, r.Agent, r.ID, why)
			continue
		}
		if _, err := a.startWith(br, s, startOpts{trigger: sched.TriggerRestartRetry, retryOf: r.ID}); err != nil {
			if errors.Is(err, errAgentRunning) {
				err = errors.New("its next run started already")
			}
			log.Printf("brain %s: scheduled agent %s: run %s is not retried: %v", r.Brain, r.Agent, r.ID, err)
		}
	}
}

// stop tells the agents the bridge stops: from now on, a brain run that
// ends cut short is one the next start may retry (cut). The gates that
// run are stopped.
func (a *agents) stop() {
	a.mu.Lock()
	a.stopping = true
	a.mu.Unlock()
	a.cancel()
}

// isStopping reports whether the bridge stops.
func (a *agents) isStopping() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopping
}

// cutByStop reports whether the bridge is stopping, which cut short a run
// that ended with err (or found it waiting).
func (a *agents) cutByStop(err error) bool {
	return a.isStopping() && (errors.Is(err, claudecli.ErrInterrupted) || errors.Is(err, context.Canceled) ||
		errors.Is(err, brainruntime.ErrDropped) || errors.Is(err, brainruntime.ErrStopped))
}

// cut leaves ar, a brain run the bridge's stop cut short or found
// waiting, as running in the store: the next start finds it there, ends it
// as interrupted, and may run it once more (recover). Only its log ends
// now.
func (a *agents) cut(ar *agentRun) {
	ar.log.Line("■ cut short: the bridge stops; its next start records the run as interrupted")
	_ = ar.log.Close()
	log.Printf("brain %s: scheduled agent %s: run %s was cut short as the bridge stops", ar.run.Brain, ar.run.Agent, ar.run.ID)
}

// jitterOf is s's jitter, its own or schedules.jitter_minutes.
func jitterOf(s manifest.Schedule, cfg config.SchedulesSettings) time.Duration {
	if s.JitterMinutes != nil {
		return time.Duration(*s.JitterMinutes) * time.Minute
	}
	return cfg.Jitter
}

// tick starts the agents that fell due by now, of every brain that runs.
func (a *agents) tick(now time.Time) {
	now = now.In(a.b.zone())
	a.recover(now)
	cfg := a.b.cfgs.Get().Live.Schedules
	states, err := a.store.States()
	if err != nil {
		log.Printf("scheduled agents: %v", err)
		return
	}
	known := map[string]bool{}
	brains := map[string]bool{}
	for _, br := range a.b.brainMgr.Brains() {
		brains[br.ID()] = true
		for _, s := range br.Manifest().EffectiveSchedules() {
			key := sched.Key(br.ID(), s.Name)
			known[key] = true
			a.consider(br, s, states[key], cfg, now)
		}
	}
	a.retryInterrupted(cfg, states)
	a.healSilent(now)
	a.doctor(now)
	// An agent taken out of a brain that runs loses its state; its
	// history stays until it ages out. A brain that does not run now
	// keeps its agents' state for when it comes back.
	if err := a.store.Forget(func(key string) bool {
		brain, _, _ := strings.Cut(key, "/")
		return known[key] || !brains[brain]
	}); err != nil {
		log.Printf("scheduled agents: %v", err)
	}
}

// consider starts agent s of br if it fell due, and moves its anchor on.
func (a *agents) consider(br *brainruntime.Brain, s manifest.Schedule, st sched.AgentState, cfg config.SchedulesSettings, now time.Time) {
	id := br.ID()
	sc, err := s.Parsed(now.Location())
	if err != nil {
		return // Validate refused it already
	}
	last := st.Anchor(s.When)
	if last.IsZero() && st.When == "" && s.Name == manifest.ConsolidationSchedule {
		// compat: the consolidation's last run, as the bridge kept it
		// before scheduled agents.
		last, _ = a.b.intents.JobLast(id, manifest.ConsolidationSchedule)
	}
	d := sched.Decide(sc, last, sched.Offset(id, s.Name, jitterOf(s, cfg)), s.MissedMode() == manifest.MissedSkip, now)
	if !d.Last.Equal(st.Last) || st.When != s.When {
		if err := a.store.Update(id, s.Name, func(as *sched.AgentState) bool { as.Last, as.When = d.Last, s.When; return true }); err != nil {
			log.Printf("brain %s: scheduled agent %s: %v", id, s.Name, err)
			return
		}
	}
	switch {
	case !d.Run && !d.Skipped:
		return
	case !cfg.Enabled || st.Paused || !s.IsEnabled():
		return
	case d.Skipped:
		log.Printf("brain %s: scheduled agent %s fell due at %s while the bridge was down; its missed setting skips it", id, s.Name, d.Last.Format(time.RFC3339))
		r := sched.Run{ID: sched.NewRunID(now), Brain: id, Agent: s.Name, Kind: runKind(s), Trigger: sched.TriggerMissed, Started: now, Ended: now, Status: sched.StatusSkipped,
			Result: "fell due at " + d.Last.Format("2006-01-02 15:04") + " while the bridge was down"}
		if err := a.store.Finish(r); err != nil {
			log.Printf("brain %s: scheduled agent %s: %v", id, s.Name, err)
		}
		return
	}
	trigger := sched.TriggerSchedule
	if d.Late {
		trigger = sched.TriggerMissed
	}
	if _, err := a.start(br, s, trigger, ""); err != nil {
		log.Printf("brain %s: scheduled agent %s did not start: %v", id, s.Name, err)
	}
}

// startOpts is what starts a run of an agent: its trigger, who asked for
// a manual one, FrIDE's news for a TriggerFride run, the run a
// TriggerRestartRetry run retries.
type startOpts struct {
	trigger, by string
	fride       []string
	retryOf     string
}

func runKind(s manifest.Schedule) string {
	if s.Command != nil {
		return sched.KindCommand
	}
	return sched.KindBrain
}

// errAgentRunning is a start of an agent whose run is not over.
var errAgentRunning = apperr.New(apperr.Conflict, "this agent's last run is still going: an agent never runs twice at once")

// start starts a run of agent s of br, for trigger, by whoever asked
// for a manual one, and returns it as it starts.
func (a *agents) start(br *brainruntime.Brain, s manifest.Schedule, trigger, by string) (sched.Run, error) {
	return a.startWith(br, s, startOpts{trigger: trigger, by: by})
}

// startWith is start as o says; when the agent runs already, FrIDE's
// news waits for its next run.
func (a *agents) startWith(br *brainruntime.Brain, s manifest.Schedule, o startOpts) (sched.Run, error) {
	key := sched.Key(br.ID(), s.Name)
	now := time.Now()
	trigger, by, fride := o.trigger, o.by, o.fride
	r := sched.Run{ID: sched.NewRunID(now), Brain: br.ID(), Agent: s.Name, Kind: runKind(s), Trigger: trigger, By: by, Started: now, Status: sched.StatusRunning,
		Rev: s.Revision(), RetryOf: o.retryOf}
	cfg := a.b.cfgs.Get()
	ar := &agentRun{run: r, agent: s, chat: a.resultChat(br, s, cfg), fride: fride}
	a.mu.Lock()
	if a.running[key] != nil {
		if len(fride) > 0 {
			a.frideWaiting[key] = append(fride, a.frideWaiting[key]...)
		}
		a.mu.Unlock()
		return sched.Run{}, errAgentRunning
	}
	a.running[key], a.byID[r.ID] = ar, ar
	a.mu.Unlock()

	lg, err := a.store.OpenLog(br.ID(), s.Name, r.ID, int64(cfg.Live.Schedules.MaxLogKB)<<10)
	if err != nil {
		log.Printf("brain %s: scheduled agent %s: its log: %v", br.ID(), s.Name, err)
	}
	ar.log = lg
	if err := a.store.Begin(r); err != nil {
		log.Printf("brain %s: scheduled agent %s: %v", br.ID(), s.Name, err)
	}
	what := "a brain run"
	if s.Command != nil {
		what = "a program on node " + s.Command.Node
	}
	lg.Line(fmt.Sprintf("Scheduled agent %s of brain %s (%s), %s; started by %s%s", s.Name, br.ID(), s.When, what, trigger, map[bool]string{true: ", " + by, false: ""}[by != ""]))
	if o.retryOf != "" {
		cause := "which a restart of the bridge cut short"
		if trigger == sched.TriggerSelfHeal {
			cause = "which failed"
		}
		lg.Line("It retries run " + o.retryOf + ", " + cause + ": its message says to check what that run did first")
	}
	log.Printf("brain %s: scheduled agent %s starts (%s, run %s)", br.ID(), s.Name, trigger, r.ID)
	if s.Command != nil {
		go a.runCommand(ar)
		return r, nil
	}
	if s.Gate != nil && trigger != sched.TriggerFride {
		// FrIDE's news needs the run whatever the gate would say.
		go a.gated(br, ar)
		return r, nil
	}
	if err := a.startBrainRun(br, ar); err != nil {
		a.finish(ar, sched.StatusFailed, "", err.Error(), claudecli.Usage{}, a.failureNotice(ar, err.Error()))
	}
	return r, nil
}

// resultChat is where s's results go: its chat, else the brain's reply
// chat; "" for a silent one.
func (a *agents) resultChat(br *brainruntime.Brain, s manifest.Schedule, cfg *config.Settings) string {
	if s.ReportMode() == manifest.ReportSilent {
		return ""
	}
	if s.Chat != "" {
		return s.Chat
	}
	return a.b.replyChatFor(br, cfg)
}

// newsChat is the chat a run's FrIDE thread or workstation session sends
// its questions and news to (docs/BRAINS.md, "Scheduled agents"): the
// chat the run answers, or for a scheduled agent's run the chat its
// report goes to, else the owner's DM. "" when nobody would hear them:
// an observe-only run, a silent agent, a delegated task's chat.
func (b *App) newsChat(c mcpCaller) string {
	if c.run.Policy != nil && c.run.Policy.Silent {
		return ""
	}
	jid := c.run.Chat
	if !chat.IsScheduleChat(jid) {
		if jid == "" || chat.IsInternalChat(jid) {
			return ""
		}
		return jid
	}
	ar := b.agents.lookup(c.run.Message.ID)
	if ar == nil || ar.agent.ReportMode() == manifest.ReportSilent {
		return ""
	}
	if ar.chat != "" {
		return ar.chat
	}
	return ownerChat(b.cfgs.Get())
}

// task is the task of brain run agent s of br: its prompt, its prompt
// file or its template, with its vars filled in.
func (a *agents) task(br *brainruntime.Brain, s manifest.Schedule) (string, error) {
	switch {
	case s.Prompt != "":
		return sched.Render(sched.Template{}, s.Prompt, s.Vars)
	case s.Template != "":
		t, ok := scheduleTemplate(s.Template)
		if !ok {
			return "", fmt.Errorf("there is no built-in template %q", s.Template)
		}
		return sched.Render(t, t.Body, s.Vars)
	}
	file := s.TaskFile()
	// Through the folder, following no symlink, like brain.json: the
	// brain may write the file, but not point it elsewhere.
	data, err := fsx.ReadBrainFile(br.Dir(), file)
	if err != nil {
		return "", fmt.Errorf("its task file %s: %w", file, err)
	}
	t, err := sched.ParseTask(s.Name, string(data))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(t.Body) == "" {
		return "", fmt.Errorf("its task file %s is empty", file)
	}
	return sched.Render(t, t.Body, s.Vars)
}

// startBrainRun hands ar's task to its brain, as a message of its own
// chat, schedule:<agent>: the run goes through the brain's queue, sandbox
// and policy like any other, and its answer comes back to finished.
func (a *agents) startBrainRun(br *brainruntime.Brain, ar *agentRun) error {
	s := ar.agent
	text, err := a.task(br, s)
	if err != nil {
		return err
	}
	ar.risk = skill.Risk(s.Risk)
	if s.TimeoutMinutes > 0 {
		// In run_timeout_minutes' unit, which a test shortens.
		ar.timeout = time.Duration(s.TimeoutMinutes) * a.b.waits.runTimeoutUnit
	}
	report := s.ReportMode()
	if len(ar.fride) > 0 && report != manifest.ReportSilent && report != manifest.ReportDashboard {
		// FrIDE's news reaches the owner only when it matters.
		report = manifest.ReportWorth
	}
	msg := sched.Message(sched.Task{
		Agent: s.Name, When: s.When, Trigger: ar.run.Trigger, Report: report, Chat: a.reportLabel(br.ID(), ar.chat),
		Preapproved: s.Preapproved, Text: text, Fride: strings.Join(ar.fride, "\n\n"), GateData: ar.gateData,
	})
	id := ar.run.ID
	m := brainruntime.Inbound{Inbound: chat.Inbound{
		JID: chat.ScheduleChatPrefix + s.Name, Brain: br.ID(), Sender: intent.SenderSchedule, Text: msg,
		Source: chat.SourceScheduled, At: ar.run.Started, ID: id,
		// After finished has handled the run, this finds it ended; it
		// ends one that never ran: dropped, or its brain removed.
		Done: func(err error) {
			if err == nil {
				err = errors.New("the run ended without an answer")
			}
			a.ended(id, err)
		},
		Log: ar.log.Line,
		// brainRunEnv mints its GitHub token as the run starts
		// (withGitHubToken).
		GitHub: s.GitHub,
		// Its own timeout_minutes, which may also be longer than
		// run_timeout_minutes: the brain's worker sets the run's
		// deadline by it.
		RunTimeout: ar.timeout,
	}}
	if _, _, _, err := a.b.brainMgr.Submit(m); err != nil {
		return fmt.Errorf("the brain did not take the run: %w", err)
	}
	return nil
}

// reportLabel names where brain's agent reporting to jid is heard, in
// its run's message: the app's Updates when toUpdates takes it there.
func (a *agents) reportLabel(brain, jid string) string {
	if a.b.updatesFor(jid, brain) {
		return "the owner's Updates tab in the Fridolin app"
	}
	return chatLabel(jid)
}

// chatLabel names a chat in a run's message.
func chatLabel(jid string) string {
	if jid == "" {
		return "nobody"
	}
	if chat.IsGroupJID(jid) {
		return "the WhatsApp group " + jid
	}
	return "the owner's chat (" + jid + ")"
}

// lookup returns the run in progress whose id a run's message carries.
func (a *agents) lookup(id string) *agentRun {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byID[id]
}

// take ends run id in the books, once, and returns it; nil when it has
// ended already.
func (a *agents) take(id string) *agentRun {
	a.mu.Lock()
	defer a.mu.Unlock()
	ar := a.byID[id]
	if ar == nil {
		return nil
	}
	delete(a.byID, id)
	delete(a.running, sched.Key(ar.run.Brain, ar.run.Agent))
	return ar
}

// ended ends a brain run that finished did not: dropped before it ran,
// or its brain gone.
func (a *agents) ended(id string, err error) {
	ar := a.take(id)
	if ar == nil {
		return
	}
	if a.cutByStop(err) {
		a.cut(ar)
		return
	}
	status := sched.StatusFailed
	if errors.Is(err, brainruntime.ErrDropped) || errors.Is(err, brainruntime.ErrStopped) {
		status = sched.StatusDropped
	}
	a.complete(ar, status, "", err.Error(), claudecli.Usage{}, "")
}

// finished takes a scheduled agent's finished brain run, in place of
// delivery to a chat: the result goes where the agent's report setting
// says, and into its history and log.
func (a *agents) finished(br *brainruntime.Brain, m brainruntime.Inbound, res claudecli.Result) {
	ar := a.take(m.ID)
	if ar == nil {
		log.Printf("brain %s: a scheduled run %s finished that the bridge has no record of", br.ID(), m.ID)
		return
	}
	if res.Err == nil && res.Text != "" {
		// In the agent's own chat, so that its next run sees what it
		// answered before.
		br.AppendEntry(history.Entry{From: br.ID(), Chat: m.JID, Text: res.Text, Type: history.Out})
	}
	s := ar.agent
	ar.run.SetTools(res.Tools, res.LastFailedTool)
	switch {
	case res.Err != nil && a.cutByStop(res.Err):
		ar.log.Line("Error: " + res.Err.Error())
		a.cut(ar)
	case res.Err != nil:
		status, why := sched.StatusFailed, runFailure(res.Err)
		if refused, ok := errors.AsType[*brainruntime.RunRefused](res.Err); ok {
			status, why = sched.StatusRefused, "the policy did not start it: "+refused.Reason
		} else if errors.Is(res.Err, claudecli.ErrInterrupted) || errors.Is(res.Err, context.Canceled) {
			status, why = sched.StatusStopped, "it was stopped"
			a.mu.Lock()
			if ar.silentStop {
				status, why = sched.StatusFailed, "it went silent and was stopped (selfheal.silent_run_minutes)"
			}
			a.mu.Unlock()
		}
		notice := ""
		if status != sched.StatusStopped {
			notice = a.failureNotice(ar, why)
		}
		// The whole error, the CLI's stderr included, goes to the log
		// only, which the dashboard shows the owner.
		ar.log.Line("Error: " + res.Err.Error())
		if res.LastText != "" {
			// What it wrote before the error, its summary often: kept in
			// the log and the run's history, not sent.
			ar.log.Line("Its last text before the error:\n" + res.LastText)
			log.Printf("brain %s: scheduled agent %s: run %s ended in an error after it wrote %d characters, kept in its history", br.ID(), s.Name, ar.run.ID, len(res.LastText))
		}
		a.complete(ar, status, res.LastText, why, res.Usage, notice)
	case s.ReportMode() == manifest.ReportSilent:
		a.complete(ar, sched.StatusOK, res.Text, "", res.Usage, "")
	case s.ReportMode() == manifest.ReportDashboard && !sched.AsksDecision(res.Text):
		// Routine: kept in the history and log, sent to nobody.
		a.complete(ar, sched.StatusOK, res.Text, "", res.Usage, "")
	case (s.ReportMode() == manifest.ReportWorth || len(ar.fride) > 0) && !sched.Worth(res.Text):
		a.complete(ar, sched.StatusNothing, res.Text, "", res.Usage, "")
	case strings.TrimSpace(res.Text) == "":
		// Nothing to send: said in the log, so that a lost report shows.
		ar.log.Line("The run ended without an answer to send")
		log.Printf("brain %s: scheduled agent %s: run %s ended without an answer to send", br.ID(), s.Name, ar.run.ID)
		a.complete(ar, sched.StatusOK, "", "", res.Usage, "")
	default:
		a.deliver(ar, br.ID(), res.Text)
		a.complete(ar, sched.StatusOK, res.Text, "", res.Usage, "")
	}
}

// runFailure says why a run failed, without the CLI's stderr, which can
// hold anything: it goes to a chat.
func runFailure(err error) string {
	var ce *claudecli.Error
	switch {
	case errors.Is(err, claudecli.ErrTimedOut), errors.Is(err, context.DeadlineExceeded):
		return "the run took too long and was stopped"
	case errors.Is(err, brainruntime.ErrSandboxUnavailable):
		return "the sandbox could not be set up"
	case errors.Is(err, claudecli.ErrNoResult):
		return "the agent gave no answer"
	case errors.As(err, &ce):
		return claudecli.AgentName(ce.Provider) + " said: " + textx.Truncate(ce.Message, 200)
	}
	return "the run failed"
}

// failureNotice is what the chat is told of ar's failure, "" when it is
// told nothing.
func (a *agents) failureNotice(ar *agentRun, why string) string {
	if ar.chat == "" {
		return ""
	}
	return outboundmsg.ScheduleFailedNotice(ar.agent.Name, ar.run.Brain, why)
}

// deliver sends text, ar's result, to its chat, in the brain's name: its
// history records it there once it is sent.
func (a *agents) deliver(ar *agentRun, brain, text string) {
	if ar.chat == "" {
		ar.log.Line("Not sent: the agent reports to no chat")
		return
	}
	a.sending(ar)
	if a.b.toUpdates(context.Background(), ar.chat, store.Update{Brain: brain, Kind: updateAgent, Source: ar.agent.Name, Text: text, Link: updateRunsLink}) {
		ar.run.Sent, ar.run.SentTo = true, sentToUpdates
		a.toldInUpdates(brain, ar.chat, text)
		ar.log.Line("Sent to " + sentToUpdates)
		return
	}
	if err := a.b.pipeline.Reply(context.Background(), brain, ar.chat, text, a.b.cfgs.Get().MaxChunkSize); err != nil {
		log.Printf("brain %s: scheduled agent %s: sending its result: %v", brain, ar.agent.Name, err)
		ar.log.Line("The result could not be sent: " + err.Error())
		return
	}
	ar.run.Sent, ar.run.SentTo = true, ar.chat
	a.b.live.endIfAnswersInChat(brain, ar.chat)
	ar.log.Line("Sent to " + ar.chat)
}

// toldInUpdates records text, which went to the app's Updates for chat,
// in brain's history, as the outbox does for what reaches the chat: its
// next run, and a live session in that chat, know what the owner was told.
func (a *agents) toldInUpdates(brain, chat, text string) {
	if br := a.b.brainMgr.Get(brain); br != nil {
		br.AppendEntry(history.Entry{From: brain, Chat: chat, Text: text, Type: history.Out, Update: true})
	}
	a.b.live.endIfAnswersInChat(brain, chat)
}

// sending records, before ar's result or failure goes to its chat, that
// it is sent: a stop that cuts the run short from here on leaves it to
// its next time, rather than have a retry send it again.
func (a *agents) sending(ar *agentRun) {
	if err := a.store.Sending(ar.run.Brain, ar.run.Agent, ar.run.ID, ar.chat); err != nil {
		log.Printf("brain %s: scheduled agent %s: %v", ar.run.Brain, ar.run.Agent, err)
	}
}

// finish is complete for a run that take has not ended yet.
func (a *agents) finish(ar *agentRun, status, result, why string, usage claudecli.Usage, notice string) {
	if a.take(ar.run.ID) == nil {
		return
	}
	a.complete(ar, status, result, why, usage, notice)
}

// maxRunResult is the most of a run's report its history keeps: the
// dashboard shows it, so a long report is not cut short at a paragraph.
const maxRunResult = 20000

// complete records how ar ended, tells its chat notice when there is one,
// and keeps the history within its limits.
func (a *agents) complete(ar *agentRun, status, result, why string, usage claudecli.Usage, notice string) {
	var retry func()
	healing := false
	if status == sched.StatusFailed {
		if retry, healing = a.heal(ar, why); healing {
			notice = "" // repair has it: the owner hears only if it fails
		}
	} else if status == sched.StatusOK || status == sched.StatusNothing {
		a.healed(ar)
	}
	r := &ar.run
	r.Ended = time.Now()
	r.DurationMS = r.Ended.Sub(r.Started).Milliseconds()
	r.Status, r.Result, r.Error = status, textx.Truncate(strings.TrimSpace(result), maxRunResult), why
	r.CostUSD, r.InputTokens, r.OutputTokens = usage.CostUSD, usage.InputTokens, usage.OutputTokens
	if notice != "" {
		a.sending(ar)
		if a.b.toUpdates(context.Background(), ar.chat, store.Update{Brain: r.Brain, Kind: updateAgent, Source: r.Agent, Text: notice, Link: updateRunsLink, Alert: true}) {
			r.Sent, r.SentTo = true, sentToUpdates
			a.toldInUpdates(r.Brain, ar.chat, notice)
		} else if err := a.b.pipeline.Notice(context.Background(), ar.chat, notice); err != nil {
			log.Printf("brain %s: scheduled agent %s: telling the chat it failed: %v", r.Brain, r.Agent, err)
		} else {
			r.Sent, r.SentTo = true, ar.chat
			a.b.live.endIfAnswersInChat(r.Brain, ar.chat)
		}
	}
	line := fmt.Sprintf("■ %s after %s", status, (time.Duration(r.DurationMS) * time.Millisecond).Round(time.Second))
	if why != "" {
		line += ": " + why
	}
	ar.log.Line(line)
	_ = ar.log.Close()
	if err := a.store.Finish(*r); err != nil {
		log.Printf("brain %s: scheduled agent %s: %v", r.Brain, r.Agent, err)
	}
	log.Printf("brain %s: scheduled agent %s: run %s %s", r.Brain, r.Agent, r.ID, status)
	if n := a.healAfter(*r); n > 0 && healing {
		a.healPaused(ar, why, n)
	} else if healing {
		retry() // only now: the retry reads ar.run, written above
	}
	if _, err := a.prune(time.Now()); err != nil {
		log.Printf("scheduled agents: keeping the history within its limits: %v", err)
	}
	a.mu.Lock()
	waiting := len(a.frideWaiting[sched.Key(r.Brain, r.Agent)]) > 0
	a.mu.Unlock()
	if waiting {
		go a.frideRun(r.Brain, r.Agent)
	}
}

// frideNews hands FrIDE's news about work agent of brain handed it to a
// run of that agent: at once, or after the run in progress or once
// waits.frideAgentGap has passed since the last such run, together with
// whatever else arrives until then.
func (a *agents) frideNews(brain, agent, news string) {
	key := sched.Key(brain, agent)
	a.mu.Lock()
	a.frideWaiting[key] = append(a.frideWaiting[key], news)
	running := a.running[key] != nil
	a.mu.Unlock()
	if !running {
		a.frideRun(brain, agent)
	}
}

// startedFride reports whether thread t looks like work agent s of br
// handed FrIDE: it began during a run of s, or its message's first line
// is in s's task.
func (a *agents) startedFride(br *brainruntime.Brain, s manifest.Schedule, t store.FrideThread) bool {
	runs, err := a.store.Runs(br.ID(), s.Name, 0)
	if err != nil {
		log.Printf("brain %s: scheduled agent %s: its runs: %v", br.ID(), s.Name, err)
	}
	for _, r := range runs {
		if !t.CreatedAt.Before(r.Started) && !r.Ended.IsZero() && !t.CreatedAt.After(r.Ended) {
			return true
		}
	}
	first, _, _ := strings.Cut(strings.TrimSpace(t.Message), "\n")
	if first = strings.TrimSpace(first); len([]rune(first)) < 20 {
		return false
	}
	task, err := a.task(br, s)
	return err == nil && strings.Contains(task, first)
}

// frideRun starts a run of agent of brain for the FrIDE news waiting for
// it, or sets it for when waits.frideAgentGap allows one. An agent that is
// gone, paused, turned off or runs a program drops it: the news stays on
// the dashboard's FrIDE page.
func (a *agents) frideRun(brain, agent string) {
	key := sched.Key(brain, agent)
	a.mu.Lock()
	news := a.frideWaiting[key]
	if len(news) == 0 || a.running[key] != nil || a.frideLater[key] != nil {
		a.mu.Unlock()
		return
	}
	if wait := time.Until(a.frideLast[key].Add(a.b.waits.frideAgentGap)); wait > 0 {
		a.frideLater[key] = time.AfterFunc(wait, func() {
			a.mu.Lock()
			delete(a.frideLater, key)
			a.mu.Unlock()
			a.frideRun(brain, agent)
		})
		a.mu.Unlock()
		return
	}
	delete(a.frideWaiting, key)
	a.frideLast[key] = time.Now()
	a.mu.Unlock()
	br := a.b.brainMgr.Get(brain)
	var s *manifest.Schedule
	if br != nil {
		for _, sc := range br.Manifest().EffectiveSchedules() {
			if sc.Name == agent {
				s = &sc
				break
			}
		}
	}
	states, _ := a.store.States()
	switch {
	case s == nil:
		log.Printf("brain %s: FrIDE's news for scheduled agent %s, which it no longer has: dropped", brain, agent)
		return
	case s.Command != nil || !s.IsEnabled() || states[key].Paused:
		log.Printf("brain %s: FrIDE's news for scheduled agent %s, which is paused, off or runs a program: dropped", brain, agent)
		return
	}
	if _, err := a.startWith(br, *s, startOpts{trigger: sched.TriggerFride, fride: news}); err != nil && !errors.Is(err, errAgentRunning) {
		log.Printf("brain %s: scheduled agent %s did not start for FrIDE's news: %v", brain, agent, err)
	}
}

// prune keeps the history and logs within schedules.keep_days, keep_runs
// and max_total_mb (the housekeeping rule), and returns how many runs it
// dropped. The runs in progress are never among them.
func (a *agents) prune(now time.Time) (int, error) {
	cfg := a.b.cfgs.Get().Live.Schedules
	listing, err := a.store.Listing()
	if err != nil {
		return 0, err
	}
	a.mu.Lock()
	runs := map[string][]housekeeping.ScheduleRun{}
	for key, files := range listing {
		for _, f := range files {
			if a.byID[f.ID] == nil {
				runs[key] = append(runs[key], housekeeping.ScheduleRun{Agent: key, ID: f.ID, Started: f.Started, Bytes: f.Bytes})
			}
		}
	}
	a.mu.Unlock()
	drop := housekeeping.ScheduleRunsToDrop(runs, housekeeping.ScheduleRetention{
		KeepDays: cfg.KeepDays, KeepRuns: cfg.KeepRuns, MaxTotalBytes: int64(cfg.MaxTotalMB) << 20,
	}, now)
	if len(drop) == 0 {
		return 0, nil
	}
	files := make([]sched.RunFile, 0, len(drop))
	for _, d := range drop {
		brain, agent, _ := strings.Cut(d.Agent, "/")
		files = append(files, sched.RunFile{Brain: brain, Agent: agent, ID: d.ID})
	}
	return len(drop), a.store.Drop(files)
}

// runCommand runs ar's program on its node, through the node's exec: the
// node's allowlist and the core's approval of its commands apply, and a
// lockdown refuses it, as it refuses every exec.
func (a *agents) runCommand(ar *agentRun) {
	c := ar.agent.Command
	if a.b.locked() {
		a.commandEnded(ar, "", sched.StatusRefused, "the bridge is in lockdown, which refuses a node's exec", nil, "")
		return
	}
	node, err := a.nodeID(c.Node)
	if err != nil {
		a.commandEnded(ar, c.Node, sched.StatusFailed, err.Error(), nil, "")
		return
	}
	a.mu.Lock() // list copies the run under it
	ar.run.Node = node
	a.mu.Unlock()
	params := nodeproto.ExecParams{Argv: c.Argv, Dir: c.Dir}
	if t := ar.agent.TimeoutMinutes; t > 0 {
		params.TimeoutSeconds = t * 60
	}
	ar.log.Line(fmt.Sprintf("$ %s (on node %s)", strings.Join(c.Argv, " "), node))
	ctx := context.Background()
	res, err := a.b.nodes.Exec(ctx, node, params)
	if err != nil {
		a.commandEnded(ar, node, sched.StatusFailed, err.Error(), nil, "")
		return
	}
	for _, out := range []struct{ name, text string }{{"stdout", res.Stdout}, {"stderr", res.Stderr}} {
		if out.text != "" {
			ar.log.Line(out.name + ":\n" + out.text)
		}
	}
	if res.Truncated {
		ar.log.Line("(the node cut the output at its max_output_bytes)")
	}
	output := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
	exit := res.ExitCode
	switch {
	case res.TimedOut:
		a.commandEnded(ar, node, sched.StatusFailed, "it took too long and the node stopped it", &exit, output)
	case exit != 0:
		a.commandEnded(ar, node, sched.StatusFailed, fmt.Sprintf("it exited with %d", exit), &exit, output)
	default:
		a.commandEnded(ar, node, sched.StatusOK, "", &exit, output)
	}
}

// nodeID is the id of the node ref names, by id or by name, as the owner
// names a node everywhere (nodes.Registry.Resolve, #251). A name more
// than one node has runs on none of them.
func (a *agents) nodeID(ref string) (string, error) {
	n, err := a.b.nodes.FindNode(ref)
	switch {
	case errors.Is(err, nodes.ErrUnknownNode):
		return "", fmt.Errorf("there is no node %q (fridolin nodes lists them)", ref)
	case err != nil:
		return "", err
	}
	return n.ID, nil
}

// commandEnded records how ar's program ended, in the audit log too, and
// tells its chat as its report setting says.
func (a *agents) commandEnded(ar *agentRun, node, status, why string, exit *int, output string) {
	if a.take(ar.run.ID) == nil {
		return
	}
	ar.run.ExitCode = exit
	outcome := status
	if why != "" {
		outcome += ": " + why
	}
	a.b.audit.Append(audit.Entry{Kind: audit.ScheduledCommand, Brain: ar.run.Brain, ID: ar.run.ID,
		Detail: fmt.Sprintf("%s on node %s: %s", ar.agent.Name, cmpOr(node, ar.agent.Command.Node), ar.agent.Command.Argv[0]), Outcome: outcome,
		DurationMS: time.Since(ar.run.Started).Milliseconds()})
	notice := ""
	switch {
	case status != sched.StatusOK:
		notice = a.failureNotice(ar, why)
	case ar.agent.ReportMode() == manifest.ReportAlways && ar.chat != "":
		code := 0
		if exit != nil {
			code = *exit
		}
		notice = outboundmsg.ScheduleCommandResult(ar.agent.Name, cmpOr(node, ar.agent.Command.Node), code, output)
	}
	a.complete(ar, status, textx.Tail(output, 2000), why, claudecli.Usage{}, notice)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// admitScheduled is admitRun for a scheduled agent's run: its risk
// budget is the agent's risk, else what its task's skill triggers say,
// and it runs with its own timeout, effort, tools and secrets. In a lockdown, an agent that declares more than reading is
// refused, as a skill that writes is.
func (a *agents) admitScheduled(p *runPolicy, msg chat.Inbound) {
	ar := a.lookup(msg.ID)
	if ar == nil {
		return
	}
	p.Scheduled = ar.agent.Name
	if ar.risk != "" {
		p.Risk = ar.risk
	}
	p.Timeout = ar.timeout
	p.Effort = ar.agent.Effort
	p.DisallowedTools = ar.agent.DisallowedTools
}

// declaresRisk reports whether the scheduled run id's agent sets its
// risk, which a lockdown then holds it to.
func (a *agents) declaresRisk(id string) bool {
	ar := a.lookup(id)
	return ar != nil && ar.agent.Risk != ""
}
