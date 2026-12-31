package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/manifest"
	prompttext "github.com/Icewater1337/fridolin/internal/prompt"
	"github.com/Icewater1337/fridolin/internal/textx"
)

// A brain whose brain.json says "live_session": "owner_dm" keeps one
// interactive Claude Code running and wakes it with the messages its owner
// writes in a direct chat (docs/BRAINS.md, "Live session"), where every
// other message runs `claude -p` as ever.
//
// The turn runs in the brain's queue like any run: commandRunner.Run asks
// the liveHost first, which hands the message to the session when it is up
// and ready, and otherwise says no, so that the run goes ahead as a
// one-off. A session starts in the background the first time a message
// could use it, and is ready once it answered a check of its own: that
// proves the CLI accepted the channel (Claude Code's channels are a
// research preview that an org or an account can have off) and the login.
// One that does not, or that dies, is left alone for a while
// (liveBackoff), and the one-off runs go on.
//
// The message reaches the session as a channel notification of the
// session's MCP server (fridolin mcp --live, which asks the bridge for it:
// claudecli.LiveHub), and the turn's end and its answer come back through
// the session's Stop hook (fridolin live-turn-end). A turn takes the
// policy's admission as a run does, its token speaks for it (runTokens.replace),
// and its answer is delivered as a run's.
//
// A session that dies while a turn waits ends that turn in an error, as a
// run that failed would: the turn may have done something already, so it
// is not run a second time. A turn whose call to Claude hangs does start
// over, in a fresh session that is told so (live_stall.go). A session is
// started anew after liveTurns turns, liveAge, or once it idled for
// liveIdle: Claude Code compacts its context itself meanwhile, and a new
// session is told the chat's history as a one-off run is.

// liveMaxFails is how often the backoff after a session that did not come
// up doubles. The limits are in waits (liveReady, liveIdle, liveBackoff,
// liveTurns, liveAge).
const liveMaxFails = 3

// liveProbe is what a session is asked once it is up, to see that
// channels work: it answers READY and the turn's text is thrown away.
const liveProbe = "Fridolin session check: no message has come in. Reply with the single word READY."

// liveSession is one brain's session.
type liveSession struct {
	brain  string
	hub    *claudecli.LiveHub
	access runAccess
	record string // the run record's file, to remove
	// chat is the direct chat the session serves: another of the owner's
	// chats runs one-off runs meanwhile, so that no session mixes two.
	chat string
	// fingerprint is liveFingerprint of what it was started with.
	fingerprint string
	// gh is the folder of the session's gh config (GH_CONFIG_DIR), which
	// holds a login only while a turn is under way; "" for a brain
	// without a GitHub grant.
	gh string

	// node is the node the session runs on and nodeSession its id there
	// (live_node.go), zero for one here; hostNote why one that was to run on
	// a node runs here.
	nodeID      string
	nodeName    string
	nodeSession string
	hostNote    string
	folder      string // the brain's folder, the guard's root
	// nodeOnly says it may not run here instead when its node cannot take
	// it: it starts over what a session on the node began.
	nodeOnly bool

	// For a session that runs here although nodes.brain_hosts names a
	// node (it fell back): next is a session on the node, ready, that
	// takes over at the next message; moving says a start there is under
	// way, and moveFails and moveAfter hold off the next try after one
	// failed. Under liveHost.mu.
	next      *liveSession
	moving    bool
	moveFails int
	moveAfter time.Time

	// Under liveHost.mu.
	proc    liveProcess
	ready   bool
	stopped bool
	// halted says stopLocked stopped it on purpose, rather than its
	// process dying: a start it cuts short is no failed start.
	halted bool
	busy   bool // a turn is under way
	// stale says a one-off run answered in its chat during a turn: ready
	// ends it before its next turn, which then gets the chat's history.
	stale bool
	// primed says a turn's message, with the LiveStart prompt, reached
	// it; until then each turn is given LiveStart. turns counts only the
	// turns whose message reached it.
	primed    bool
	turns     int
	started   time.Time
	idleSince time.Time
	// What its hooks say it is at (live_stall.go). beats says its fridolin
	// reports it at all, lastBeat when it last did, zero while no turn is
	// under way, tools the turn's tool calls that have not ended, by id:
	// true for one that runs, false for one that only waits for a
	// subagent, and ended when each call that ended did, for liveEndedKeep.
	beats    bool
	lastBeat time.Time
	tools    map[string]bool
	ended    map[string]time.Time
}

// liveFailure is how often a brain's session failed to come up, until
// when it is left alone, and why the last did not come up.
type liveFailure struct {
	n     int
	until time.Time
	err   string
}

// liveHost keeps the live sessions of the brains.
type liveHost struct {
	b      *App
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu    sync.Mutex
	sess  map[string]*liveSession // by brain
	token map[string]*liveSession // by brain API token
	fails map[string]liveFailure
	// guarded are the approvals the guard asked for and still waits on,
	// by brain and what was asked (liveHost.guard), so that the same call
	// made again takes the answer instead of asking anew.
	guarded map[string]string
	// guardWait is how long the guard waits for the owner's answer before
	// it says to wait (liveGuardWait).
	guardWait time.Duration
}

func newLiveHost(b *App) *liveHost {
	ctx, cancel := context.WithCancel(context.Background())
	h := &liveHost{b: b, ctx: ctx, cancel: cancel, sess: map[string]*liveSession{}, token: map[string]*liveSession{}, fails: map[string]liveFailure{}, guarded: map[string]string{}, guardWait: liveGuardWait}
	h.wg.Go(h.reap)
	return h
}

// Stop ends every session and what starts them.
func (h *liveHost) Stop() {
	if h == nil {
		return
	}
	h.cancel()
	h.mu.Lock()
	for _, s := range h.sess {
		h.stopLocked(s)
	}
	h.mu.Unlock()
	h.wg.Wait()
}

// up reports whether the brain's live session runs and is ready for a
// turn, for the core brain's system_status.
func (h *liveHost) up(brainID string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sess[brainID]
	return s != nil && s.ready && !s.stopped
}

// view is the state of the live session of brain brainID, whose brain.json
// says mode, for the dashboard (brain.LiveView): nil for a brain that asks
// for none. blocked is liveBlocker of the bridge's settings.
func (h *liveHost) view(brainID, mode, blocked string) *brain.LiveView {
	if mode != manifest.LiveSessionOwnerDM {
		return nil
	}
	if blocked != "" {
		return &brain.LiveView{State: brain.LiveUnavailable, Reason: blocked}
	}
	v := &brain.LiveView{State: brain.LiveDown}
	if h == nil {
		return v
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.sess[brainID]; s != nil && !s.stopped {
		started := s.started.UTC()
		v.Started, v.Turns = &started, s.turns
		switch {
		case !s.ready:
			v.State = brain.LiveStarting
		case s.busy:
			v.State = brain.LiveBusy
		default:
			v.State = brain.LiveReady
		}
		return v
	}
	if f := h.fails[brainID]; time.Now().Before(f.until) {
		retry := f.until.UTC()
		v.State, v.Error, v.RetryAt = brain.LiveFailed, f.err, &retry
	}
	return v
}

// liveBlocker is why the bridge's settings rule a live session out, ""
// when they do not: a session runs Claude Code (not Codex or Antigravity),
// without asking for permissions, which a session has nobody to answer,
// and in the brain's own Claude state, not the user's.
func liveBlocker(provider manifest.Provider, dangerously, inheritUser bool) string {
	switch {
	case provider == manifest.ProviderCodex:
		return "the bridge runs Codex (Settings → AI mode); a live session needs Claude Code"
	case provider == manifest.ProviderAntigravity:
		return "the brain runs on Antigravity (Gemini); a live session needs Claude Code"
	case !dangerously:
		return "it needs dangerously_skip_permissions: a session has nobody to answer a permission prompt"
	case inheritUser:
		return "it does not run with inherit_claude_user_config: a session needs the brain's own Claude config"
	}
	return ""
}

// eligible reports whether spec's message is one a live session takes:
// the brain has one, and it is its owner's direct message to it, from
// WhatsApp, in a brain that runs the CLI as the session needs it
// (liveBlocker). A brain's own GitHub grant goes with the session as with
// a one-off run: each turn gets a token of its own (loginGitHub).
func (h *liveHost) eligible(spec brain.RunSpec) bool {
	s, m := spec.Settings, spec.Message
	switch {
	case s.Manifest.LiveSession != manifest.LiveSessionOwnerDM, liveBlocker(s.Provider, s.Dangerously, s.InheritUser) != "":
		return false
	case m.Silent, m.IsGroup(), m.HandedIn(), m.GitHub != nil, chat.IsInternalChat(m.JID):
		return false
	case m.Source != chat.SourceWhatsApp && m.Source != chat.SourceApp && m.Source != chat.SourceDev && m.Source != "":
		return false
	}
	return h.b.isOwner(m.Sender)
}

// run takes spec's message into the brain's session when there is one
// ready. It reports false, with nothing done, when the message is not for
// a session or there is none ready.
func (h *liveHost) run(r *commandRunner, ctx context.Context, spec brain.RunSpec, cb claudecli.Callbacks, pol *runPolicy) (claudecli.Result, bool) {
	if h == nil {
		return claudecli.Result{}, false
	}
	if !h.eligible(spec) {
		h.endIfAnswersInChat(spec.ID, spec.Message.JID)
		return claudecli.Result{}, false
	}
	s := h.ready(r, spec)
	if s == nil {
		return claudecli.Result{}, false
	}
	res := h.turn(ctx, r, s, spec, cb, pol)
	if errors.Is(res.Err, claudecli.ErrStalled) {
		res = h.again(ctx, r, s, spec, cb, pol)
	}
	return res, true
}

// endIfAnswersInChat ends the brain's session when a one-off run is about
// to answer in the chat it serves: its later turns only get the new message,
// so they would never see this exchange. The next message starts a session
// that is given the chat's history.
func (h *liveHost) endIfAnswersInChat(brainID, jid string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// One still starting, or not yet given its first turn, is left alone:
	// its LiveStart prompt carries the chat's history, this exchange too.
	s := h.sess[brainID]
	if s == nil || !s.ready || !s.primed || s.stopped || s.chat != jid {
		return
	}
	if s.busy {
		// Its turn runs on (#1105): ready ends it before the next one.
		s.stale = true
		return
	}
	log.Printf("brain %s: ending the live session, as a one-off run answers in its chat", brainID)
	h.stopLocked(s)
}

// ready is the brain's session if it is ready for a turn of spec's
// message. Without one under way, or in place of one that ended, had its
// turns or its time, idled too long or was started with other settings,
// it starts one in the background, unless the last failed lately.
func (h *liveHost) ready(r *commandRunner, spec brain.RunSpec) *liveSession {
	hostKey := h.b.liveHostKey(spec.ID)
	fingerprint := liveFingerprint(r, spec) + hostKey
	h.mu.Lock()
	defer h.mu.Unlock()
	id, chat := spec.ID, spec.Message.JID
	if s := h.sess[id]; s != nil {
		var why string
		switch {
		case s.stopped:
			// On its way out (stopped, timed out, interrupted, reaped); its
			// watcher has not cleared it yet.
		case !s.ready, s.busy:
			return nil // still starting
		case s.chat != chat:
			return nil // another of the owner's chats'
		case s.stale:
			why = "a one-off run answered in its chat"
		case s.next != nil && !s.next.stopped && s.next.fingerprint == fingerprint:
			// Its node took it: the session there serves from now on.
			next := s.next
			log.Printf("brain %s: the live session moves to %s, which can take it now", id, next.nodeName)
			s.next = nil
			h.stopLocked(s)
			h.sess[id] = next
			return next
		case s.fingerprint != fingerprint:
			why = "the brain's settings changed"
		case s.turns >= h.b.waits.liveTurns:
			why = fmt.Sprintf("it had its %d turns", s.turns)
		case time.Since(s.started) >= h.b.waits.liveAge:
			why = "it had its time"
		case time.Since(s.idleSince) >= h.b.waits.liveIdle:
			why = "it idled too long"
		default:
			// It fell back here, and its node is named and looks ready: try
			// the node in the background, while this one keeps serving
			// (moveToNode).
			if strings.HasPrefix(hostKey, "node ") && s.nodeID == "" && !s.moving && (s.next == nil || s.next.stopped) && !time.Now().Before(s.moveAfter) {
				s.moving = true
				h.wg.Go(func() { h.moveToNode(r, spec, s) })
			}
			return s
		}
		if why != "" {
			log.Printf("brain %s: ending the live session, as %s: starting a new one", id, why)
			h.stopLocked(s)
		}
	}
	if f := h.fails[id]; time.Now().Before(f.until) {
		return nil
	}
	s := &liveSession{brain: id, chat: chat, fingerprint: fingerprint, hub: claudecli.NewLiveHub(), started: time.Now()}
	h.sess[id] = s
	h.wg.Go(func() { h.start(r, spec, s) })
	return nil
}

// stopLocked ends s: its process dies, and the watcher cleans up.
func (h *liveHost) stopLocked(s *liveSession) {
	s.stopped, s.halted = true, true
	if s.next != nil {
		h.stopLocked(s.next)
		s.next = nil
	}
	if s.proc != nil {
		s.proc.Kill()
	}
}

// start brings s up: the process, then the check.
func (h *liveHost) start(r *commandRunner, spec brain.RunSpec, s *liveSession) {
	err := h.launch(r, spec, s)
	if err == nil {
		err = h.check(s)
	}
	if err == nil {
		h.mu.Lock()
		s.ready, s.idleSince = true, time.Now()
		delete(h.fails, s.brain)
		h.mu.Unlock()
		log.Printf("brain %s: the live session is ready", s.brain)
		return
	}
	h.mu.Lock()
	screen := ""
	if s.proc != nil {
		screen = textx.Tail(s.proc.Screen(), 600)
	} else if h.sess[s.brain] == s {
		delete(h.sess, s.brain) // no process, so no watcher to do it
	}
	halted := s.halted
	h.stopLocked(s)
	if halted {
		// Stopped on purpose while it started: no failure, no backoff.
		h.mu.Unlock()
		log.Printf("brain %s: the live session was stopped while it started (%v)", s.brain, err)
		return
	}
	f := h.fails[s.brain]
	f.n = min(f.n+1, liveMaxFails)
	backoff := h.b.waits.liveBackoff << (f.n - 1)
	f.until, f.err = time.Now().Add(backoff), err.Error()
	h.fails[s.brain] = f
	h.mu.Unlock()
	log.Printf("brain %s: the live session did not come up (%v); messages run as one-off runs for %s. What it showed: %q", s.brain, err, backoff.Round(time.Second), screen)
}

// launch starts the process of s for spec's brain.
func (h *liveHost) launch(r *commandRunner, spec brain.RunSpec, s *liveSession) error {
	v, why := h.b.liveHostNode(spec.ID)
	if v.Node != nil {
		err := h.startOnNode(r, spec, s, v)
		if err == nil || errors.Is(err, errLiveStopped) {
			return err
		}
		why = err.Error()
	}
	if why != "" && s.nodeOnly {
		return errors.New(why)
	}
	if why != "" {
		log.Printf("brain %s: the live session runs here, not on its node: %s", spec.ID, why)
		h.mu.Lock()
		s.hostNote = why
		h.mu.Unlock()
	}
	return h.launchHere(r, spec, s)
}

// launchHere starts the process of s here, in this machine or container.
func (h *liveHost) launchHere(r *commandRunner, spec brain.RunSpec, s *liveSession) error {
	st := spec.Settings
	if r.hooks == nil || r.hooks.RunEnv == nil {
		return errors.New("the brain API is off")
	}
	sandboxed := r.sandbox != nil && r.sandbox.Enabled()
	run := runInfoFor(spec.ID, spec.Message)
	run.Live = true
	access := r.hooks.RunEnv(run)
	if access.Token == "" || access.MCPConfig == "" {
		access.Done()
		return errors.New("the brain API has no token or tools for the session (the HTTP server is off, or the bridge has no binary)")
	}
	if st.Manifest.GitHub != nil && h.b.github != nil {
		// gh reads its login anew each time it runs: loginGitHub puts one
		// there for each turn, which outlives no turn.
		gh, err := newGitHubConfigDir(access.TokenDir)
		if err != nil {
			access.Done()
			return fmt.Errorf("the session's gh folder: %w", err)
		}
		access.Env = append(access.Env, "GH_CONFIG_DIR="+gh, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
		prev := access.Done
		access.Done = func() {
			if err := os.RemoveAll(gh); err != nil {
				log.Printf("brain %s: removing the live session's gh folder: %v", spec.ID, err)
			}
			prev()
		}
		s.gh = gh
	}
	s.access = access
	fail := func(err error) error {
		access.Done()
		return err
	}
	args := claudecli.LiveArgs(cliOptionsOf(st), mcpConfigOf(spec.ID, spec.Dir), liveSettings(spec.Dir, r.home))
	args = append(args, runMCPArgs("claude", access)...)
	// Last: the flag takes every argument after it that is no flag.
	args = append(args, "--dangerously-load-development-channels", "server:"+mcpServerName)
	binary, finalArgs, env, err := r.command(spec, st, args, nil, append(slices.Clone(access.Env), "TERM=xterm-256color"), access.TokenDir)
	if err != nil {
		return fail(err)
	}
	if sandboxed {
		if err := seedLiveState(brainStateOf(st.DataDir, spec.ID).claude, spec.Dir); err != nil {
			log.Printf("brain %s: %v", spec.ID, err)
			return fail(brain.ErrSandboxUnavailable)
		}
	}
	spec.BeforeStart()
	proc, err := claudecli.StartLive(h.ctx, claudecli.Spawn{Binary: binary, Args: finalArgs, Dir: spec.Dir, Env: env})
	if err != nil {
		return fail(fmt.Errorf("starting claude: %w", err))
	}
	log.Printf("brain %s: the live session's CLI started (pid %d)", spec.ID, proc.PID())
	s.record = recordRun(st.DataDir, spec.ID, proc.PID())
	h.mu.Lock()
	s.proc = proc
	h.token[access.Token] = s
	stopped := s.stopped
	h.mu.Unlock()
	h.wg.Go(func() { h.watch(s) })
	if stopped {
		proc.Kill()
		return errors.New("stopped while it started")
	}
	return nil
}

// moveToNode starts a session on the node of old, a session that fell
// back here, and has it take over at the next message once it is ready
// (liveHost.ready). Until then, and when the start fails, old serves on
// untouched, so it keeps its context; a failed start holds off the next
// try for liveMoveRetry, doubling up to liveBackoff.
func (h *liveHost) moveToNode(r *commandRunner, spec brain.RunSpec, old *liveSession) {
	s := &liveSession{brain: old.brain, chat: old.chat, fingerprint: old.fingerprint, hub: claudecli.NewLiveHub(), started: time.Now()}
	v, why := h.b.liveHostNode(spec.ID)
	var err error
	if v.Node == nil {
		err = errors.New(why)
	} else if err = h.startOnNode(r, spec, s, v); err == nil {
		err = h.check(s)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	old.moving = false
	if err != nil {
		h.stopLocked(s)
		old.moveFails = min(old.moveFails+1, 8)
		wait := min(h.b.waits.liveMoveRetry<<(old.moveFails-1), max(h.b.waits.liveBackoff, h.b.waits.liveMoveRetry))
		old.moveAfter = time.Now().Add(wait)
		log.Printf("brain %s: the live session stays here, its node cannot take it yet (%v); trying again in %s", old.brain, err, wait.Round(time.Second))
		return
	}
	if old.stopped || h.sess[old.brain] != old {
		h.stopLocked(s) // old ended meanwhile: the next message starts anew
		return
	}
	s.ready, s.idleSince = true, time.Now()
	old.next = s
	log.Printf("brain %s: the live session's node took a session; it takes over at the next message", old.brain)
}

// watch cleans up after s once its process is gone.
func (h *liveHost) watch(s *liveSession) {
	<-s.proc.Done()
	h.mu.Lock()
	if h.sess[s.brain] == s {
		delete(h.sess, s.brain)
	}
	delete(h.token, s.access.Token)
	s.ready, s.stopped = false, true
	if s.next != nil {
		h.stopLocked(s.next) // the session on its node that was to take over
		s.next = nil
	}
	turns := s.turns
	h.mu.Unlock()
	s.access.Done()
	if s.record != "" {
		_ = os.Remove(s.record)
	}
	log.Printf("brain %s: the live session ended after %d turn(s)", s.brain, turns)
}

// check asks s to answer a message of its own, which shows that channels
// work for it. The wait is liveReady, and liveCheck for the answer when set.
func (h *liveHost) check(s *liveSession) error {
	limit := time.NewTimer(h.b.waits.liveReady)
	defer limit.Stop()
	select {
	case <-s.hub.Connected():
		// Claude Code takes channel messages only once it has registered the
		// server's channel, a moment after it connected: one sent before is lost.
		select {
		case <-time.After(h.b.waits.liveSettle):
		case <-s.proc.Done():
			return errors.New("claude exited at the start")
		case <-h.ctx.Done():
			return h.ctx.Err()
		}
	case <-s.proc.Done():
		return errors.New("claude exited at the start")
	case <-limit.C:
		return errors.New("claude did not start the session's MCP server")
	case <-h.ctx.Done():
		return h.ctx.Err()
	}
	answer, err := s.hub.Begin()
	if err != nil {
		return err
	}
	defer s.hub.Abort()
	if err := s.hub.Deliver(claudecli.LiveEvent{Content: liveProbe, Meta: map[string]string{"kind": "check", "turn": "0"}}); err != nil {
		return err
	}
	var checkLimit <-chan time.Time // nil, which never fires, unless liveCheck is set
	if w := h.b.waits.liveCheck; w > 0 {
		t := time.NewTimer(w)
		defer t.Stop()
		checkLimit = t.C
	}
	unanswered := errors.New("claude did not answer the check: channels may be off for this account or organisation, or the login was not accepted")
	select {
	case a := <-answer:
		if a.Failed != "" {
			return fmt.Errorf("claude's API failed the check (%s)", a.Failed)
		}
		return nil
	case <-s.proc.Done():
		return errors.New("claude exited before it answered the check")
	case <-limit.C:
		return unanswered
	case <-checkLimit:
		return unanswered
	case <-h.ctx.Done():
		return h.ctx.Err()
	}
}

// turn gives s spec's message and waits for the answer.
func (h *liveHost) turn(ctx context.Context, r *commandRunner, s *liveSession, spec brain.RunSpec, cb claudecli.Callbacks, pol *runPolicy) claudecli.Result {
	m := spec.Message
	run := runInfoFor(spec.ID, m)
	run.Policy = pol
	run.Slot = spec.Slot
	if pol != nil {
		run.ID = pol.ID
	}
	h.b.runTokens.replace(s.access.Token, run)

	h.mu.Lock()
	// Picked by primed, which only a delivered message sets: a turn that
	// returns early leaves LiveStart for the next one (#1050).
	kind := prompttext.LiveFollow
	if !s.primed {
		kind = prompttext.LiveStart
	}
	n := s.turns + 1
	proc := s.proc
	s.busy = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		s.busy, s.idleSince = false, time.Now()
		h.mu.Unlock()
	}()

	// Before the turn waits for its answer: a Stop that comes while the
	// token is minted then finds no turn waiting, rather than ending this
	// one before its message went in.
	if s.gh != "" {
		defer h.loginGitHub(ctx, s, spec)()
	}
	// Stopped while the token was minted: nothing is begun, so no message
	// reaches the session and no Stop hook has a turn to land in.
	if ctx.Err() != nil {
		return claudecli.Result{Err: runStopped(ctx, spec)}
	}
	answer, err := s.hub.Begin()
	if err != nil {
		return claudecli.Result{Err: err}
	}
	defer s.hub.Abort()

	pid := proc.PID()
	if cleanup := cb.Started(pid); cleanup != nil {
		defer cleanup()
	}
	defer cb.Reaped()
	sink, closeStream := cb.OpenStream(pid, func(claudecli.Result) {})
	defer closeStream()
	sink.Log("live session, turn " + strconv.Itoa(n))
	notice := time.AfterFunc(r.waits.workingNotice, cb.Notice)
	defer notice.Stop()

	prompt := spec.LivePrompt(kind)
	if s.nodeID != "" {
		prompt = h.nodeTurnPrompt(ctx, s, spec, prompt)
	}
	if kind == prompttext.LiveStart {
		prompt = liveNodeNote(s) + prompt
	}
	if err := s.hub.Deliver(claudecli.LiveEvent{Content: prompt, Meta: map[string]string{"kind": "message", "turn": strconv.Itoa(n)}}); err != nil {
		return claudecli.Result{Err: err}
	}
	h.mu.Lock()
	s.turns, s.primed = n, true
	h.mu.Unlock()
	a, err := h.await(ctx, s, proc, spec, answer)
	retried := false
	if err == nil && a.Failed != "" && !liveNoRetry[a.Failed] {
		// Most such errors are a stream that stalled for a while: the same
		// session, which knows what the turn did already, tries once more.
		log.Printf("brain %s: the live session's turn %d ended on an API error (%s): asking it once more", spec.ID, n, a.Failed)
		sink.Log("live session, turn " + strconv.Itoa(n) + " ended on an API error (" + a.Failed + "): trying once more")
		a, err = h.retry(ctx, s, proc, spec, n+1)
		retried = true
	}
	var res claudecli.Result
	switch {
	case err != nil:
		res.Err = err
	case a.Failed != "" && retried:
		res.Err = fmt.Errorf("%w (%s), also when asked once more", claudecli.ErrAPI, a.Failed)
	case a.Failed != "":
		res.Err = fmt.Errorf("%w (%s)", claudecli.ErrAPI, a.Failed)
	default:
		res.Text = strings.TrimSpace(a.Text)
	}
	sink.Result(res)
	return res
}

// liveNoRetry are the StopFailure errors a turn is not asked once more
// for: signing in, billing and a request the API refuses do not change in
// seconds.
var liveNoRetry = map[string]bool{"authentication_failed": true, "billing_error": true, "invalid_request": true}

// liveRetry is the message that asks a session once more for the reply to
// a message whose turn ended on an API error.
const liveRetry = "Fridolin: your reply to the last message ended on an API error before it was complete, and the person has not seen it. Carry on from where you stopped and give your reply; do not redo what you already did."

// retry asks s once more for the answer to the turn before n, which ended
// on an API error, as turn n.
func (h *liveHost) retry(ctx context.Context, s *liveSession, proc liveProcess, spec brain.RunSpec, n int) (claudecli.LiveAnswer, error) {
	s.hub.Abort() // the failed turn, when the screen showed its error
	answer, err := s.hub.Begin()
	if err != nil {
		return claudecli.LiveAnswer{}, err
	}
	if err := s.hub.Deliver(claudecli.LiveEvent{Content: liveRetry, Meta: map[string]string{"kind": "message", "turn": strconv.Itoa(n)}}); err != nil {
		return claudecli.LiveAnswer{}, err
	}
	h.mu.Lock()
	s.turns = n
	h.mu.Unlock()
	return h.await(ctx, s, proc, spec, answer)
}

// await waits for the end of the turn of s that answer belongs to. A turn
// whose CLI showed an API error and then wrote nothing for liveTurnIdle
// ends as failed, as its StopFailure hook would have it: not every
// version, nor every error, runs that hook. While the turn works, on a
// tool call or on a retry of the API, the CLI's spinner keeps redrawing,
// so only a CLI back at its prompt looks idle. Only an error the CLI drew
// during this turn counts: the screen keeps the error of the turn before
// (the one a retry follows), which is not this turn's (#1194). A turn that
// waits for Claude for liveStall ends as stalled, and its session with it.
func (h *liveHost) await(ctx context.Context, s *liveSession, proc liveProcess, spec brain.RunSpec, answer <-chan claudecli.LiveAnswer) (claudecli.LiveAnswer, error) {
	idle, stall, every := h.b.waits.liveTurnIdle, h.b.waits.liveStall, 10*time.Second
	for _, limit := range []time.Duration{idle, stall} {
		if limit > 0 {
			every = min(every, limit/6)
		}
	}
	tick := time.NewTicker(max(every, 10*time.Millisecond))
	defer tick.Stop()
	h.mu.Lock()
	s.lastBeat = time.Now() // the message was just delivered
	h.mu.Unlock()
	screen, since, drew := proc.Screen(), time.Now(), false
	for {
		select {
		case a := <-answer:
			return a, nil
		case <-proc.Done():
			return claudecli.LiveAnswer{}, errors.New("the live session ended before it answered; the next message starts a new one")
		case <-tick.C:
			if h.stalled(s) {
				log.Printf("brain %s: the live session has waited %s for Claude with no tool running: its turn stalled, stopping it", spec.ID, stall)
				h.mu.Lock()
				h.stopLocked(s)
				h.mu.Unlock()
				return claudecli.LiveAnswer{}, claudecli.ErrStalled
			}
			now := proc.Screen()
			if now != screen {
				screen, since, drew = now, time.Now(), true
			} else if drew && idle > 0 && time.Since(since) >= idle && liveShowsAPIError(now) {
				log.Printf("brain %s: the live session shows an API error and has been idle for %s: its turn failed", spec.ID, idle)
				return claudecli.LiveAnswer{Failed: "shown on the screen"}, nil
			}
		case <-ctx.Done():
			// Its turn is half done and a Stop hook could still come for it:
			// the session goes, and the next message starts a new one.
			h.mu.Lock()
			h.stopLocked(s)
			h.mu.Unlock()
			return claudecli.LiveAnswer{}, runStopped(ctx, spec)
		}
	}
}

// liveShowsAPIError says whether the end of a session's screen shows
// Claude Code's "API Error: …". The terminal's cursor moves may stand
// for the spaces, so they are left out of the match.
func liveShowsAPIError(screen string) bool {
	return strings.Contains(strings.Join(strings.Fields(textx.Tail(screen, 1500)), ""), "APIError")
}

// loginGitHub logs the gh of s in for the turn of spec's message, with a
// token of the brain's grant minted for it, as a one-off run's gh is
// (withGitHubToken); what it returns logs gh out and revokes the token,
// once the turn is over. A token that cannot be minted leaves the turn
// without one, and the log says why; a session on its way out gets none.
func (h *liveHost) loginGitHub(ctx context.Context, s *liveSession, spec brain.RunSpec) func() {
	run := runInfoFor(spec.ID, spec.Message)
	run.OwnerGitHub = spec.Settings.Manifest.GitHub
	g := githubGrantOf(run, h.b.cfgs.Get())
	h.mu.Lock()
	stopped := s.stopped
	h.mu.Unlock()
	if g == nil || stopped {
		return func() {}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tok, done, err := h.b.github.Mint(ctx, *g)
	if err != nil {
		log.Printf("brain %s: github: no token for this turn of the live session (repos %s): %v", spec.ID, strings.Join(g.Repos, ","), err)
		return func() {}
	}
	if err := writeGitHubHosts(s.gh, tok); err != nil {
		done()
		log.Printf("brain %s: github: no token for this turn of the live session: %v", spec.ID, err)
		return func() {}
	}
	return func() {
		if err := os.Remove(filepath.Join(s.gh, "hosts.yml")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("brain %s: logging the live session's gh out: %v", spec.ID, err)
		}
		done()
	}
}

// reap ends the sessions that idled for liveIdle.
func (h *liveHost) reap() {
	every := min(h.b.waits.liveIdle/2, time.Minute)
	t := time.NewTicker(max(every, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-t.C:
			h.mu.Lock()
			for _, s := range h.sess {
				if s.ready && !s.stopped && !s.busy && time.Since(s.idleSince) >= h.b.waits.liveIdle {
					log.Printf("brain %s: the live session idled for %s: ending it", s.brain, h.b.waits.liveIdle)
					h.stopLocked(s)
				}
			}
			h.mu.Unlock()
		}
	}
}

// next is GET /brain/live/next: the next message for the session whose
// token it is.
func (h *liveHost) next(ctx context.Context, token string, wait time.Duration) (claudecli.LiveEvent, bool, error) {
	s := h.byToken(token)
	if s == nil {
		return claudecli.LiveEvent{}, false, apperr.New(apperr.NotFound, "this token is no live session's")
	}
	ev, ok := s.hub.Next(ctx, wait)
	return ev, ok, nil
}

// end is POST /brain/live/turn-end: the Stop hook of the session whose
// token it is, with the last message its model read and, from its
// StopFailure hook, the API error its turn ended on. A Stop with no turn
// waiting, or one before the model read the waiting turn's message, is the
// session going on after its answer, as when a background task it started
// ends: what it says then goes to its chat, as a later message of the run
// would. One of a session on its way out, or of its check, goes nowhere.
func (h *liveHost) end(ctx context.Context, token string, e httpapi.LiveTurnEnd) error {
	s := h.byToken(token)
	if s == nil {
		return apperr.New(apperr.NotFound, "this token is no live session's")
	}
	h.turnOver(s, e.Beats)
	s.hub.Ack(e.Turn)
	if s.hub.End(claudecli.LiveAnswer{Text: e.Text, Failed: e.Error}) {
		return nil
	}
	if e.Error != "" {
		log.Printf("brain %s: the live session ended a turn on an API error (%s) with no turn waiting", s.brain, e.Error)
		return nil
	}
	text := e.Text
	h.mu.Lock()
	gone := s.stopped || !s.ready
	h.mu.Unlock()
	text = strings.TrimSpace(text)
	if gone || text == "" || h.b.pipeline == nil {
		log.Printf("brain %s: the live session stopped with no turn waiting (%d characters not sent)", s.brain, len(text))
		return nil
	}
	log.Printf("brain %s: the live session went on after its turn: sending what it said (%d chars) to %s", s.brain, len(text), s.chat)
	if err := h.b.pipeline.Reply(context.WithoutCancel(ctx), s.brain, s.chat, text, h.b.pipeline.Settings().MaxChunkSize); err != nil {
		log.Printf("brain %s: %v", s.brain, err)
	}
	return nil
}

// liveFingerprint sums up what a session of spec's brain is started with
// that can change while it runs: the brain's folder, its settings and its
// sandbox profile (deny_paths, allow_paths and the like). The session of
// another is replaced, so that a tool taken away, a path denied or another
// model holds from the next message on, as it does for a run.
func liveFingerprint(r *commandRunner, spec brain.RunSpec) string {
	sum := sha256.New()
	if st := spec.Settings; st != nil {
		s := *st
		// What only the first turn's prompt tells, and a zone has no JSON.
		s.Zone, s.FrideInstances = nil, nil
		_ = json.NewEncoder(sum).Encode(s)
	}
	_, _ = io.WriteString(sum, spec.Dir+"\x00")
	if r.sandbox != nil && r.sandbox.Enabled() {
		profile, err := r.sandbox.Profile(spec.ID)
		if err != nil {
			profile = "error: " + err.Error()
		}
		_, _ = io.WriteString(sum, profile)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func (h *liveHost) byToken(token string) *liveSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.token[token]
}

// liveTurnEndHook is the session's Stop and StopFailure hook, which brings
// each turn's answer, or the API error it ended on, to the bridge.
var liveTurnEndHook = []any{map[string]any{"hooks": []any{
	map[string]any{"type": "command", "command": `"$FRIDOLIN_BIN" live-turn-end`, "timeout": 30},
}}}

// liveBeatHook tells the bridge what the session is at (liveHost.beat). It
// runs in the background, where it holds nothing up and cannot refuse a
// call, and fails without a word: Claude Code would pass what it says on to
// the model, at each tool call on a node whose older fridolin does not know
// the command.
var liveBeatHook = map[string]any{"hooks": []any{
	map[string]any{"type": "command", "command": `"$FRIDOLIN_BIN" live-beat 2>/dev/null || true`, "async": true, "timeout": 60},
}}

// liveHooks are the hooks every session has.
func liveHooks() map[string][]any {
	beat := []any{liveBeatHook}
	return map[string][]any{
		"Stop": liveTurnEndHook, "StopFailure": liveTurnEndHook,
		"UserPromptSubmit": beat, "PreToolUse": beat, "PostToolBatch": beat, "PreCompact": beat,
	}
}

// liveSettings are the session's --settings: what a run's are (the
// instructions above the folder it does not read), the hooks that bring
// each turn's end and progress to the bridge, and no warning about the
// permissions it runs without, which the bridge's setting already chose.
func liveSettings(dir, home string) string {
	data, err := json.Marshal(map[string]any{
		"claudeMdExcludes":                  instructionsAbove(dir, home),
		"skipDangerousModePermissionPrompt": true,
		"hooks":                             liveHooks(),
	})
	if err != nil {
		return ""
	}
	return string(data)
}

// seedLiveState has the brain's own Claude Code config in configDir say
// that onboarding is done and the brain's folder is trusted, as a
// one-off run (-p) never asks, so that the interactive session meets no
// dialog of that kind. What else the file holds stays.
func seedLiveState(configDir, folder string) error {
	path := filepath.Join(configDir, ".claude.json")
	doc := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &doc); err != nil {
			doc = map[string]any{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading the session's Claude Code state: %w", err)
	}
	doc["hasCompletedOnboarding"] = true
	if _, ok := doc["theme"]; !ok {
		doc["theme"] = "dark"
	}
	projects, _ := doc["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
	}
	for _, dir := range []string{AbsPath(folder), fsx.Resolve(AbsPath(folder))} {
		p, _ := projects[dir].(map[string]any)
		if p == nil {
			p = map[string]any{}
		}
		p["hasTrustDialogAccepted"] = true
		projects[dir] = p
	}
	doc["projects"] = projects
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.WriteFileAtomic(path, append(data, '\n'), 0o600, false); err != nil {
		return fmt.Errorf("writing the session's Claude Code state: %w", err)
	}
	return nil
}
