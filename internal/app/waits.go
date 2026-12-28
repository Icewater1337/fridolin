package app

import (
	"context"
	"net/http"
	"time"

	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/connections"
	"github.com/Icewater1337/fridolin/internal/errand"
	"github.com/Icewater1337/fridolin/internal/google"
	"github.com/Icewater1337/fridolin/internal/nodes"
	"github.com/Icewater1337/fridolin/internal/whatsapp"
)

// waits are how long a bridge and its brain manager wait for what may not
// come, which tests shorten. Each has its own (Options.waits, which the
// binary leaves nil: defaultWaits), so that tests that shorten one can run
// beside the others.
type waits struct {
	// shutdownGrace is how long the run in flight gets to finish and be
	// delivered when the bridge stops (see shutdownGrace).
	shutdownGrace time.Duration
	// workingNotice is how long a run goes before the chat is told that it
	// is working on it (workingNotice).
	workingNotice time.Duration
	// postResultGrace is how long a run may go on after its result.
	postResultGrace time.Duration
	// runWaitDelay is how long Wait waits, once the CLI has exited, for the
	// copies of its input and output to end.
	runWaitDelay time.Duration
	// runTimeoutUnit is what one of run_timeout_minutes is.
	runTimeoutUnit time.Duration
	// frideRetry is how often waiting work is offered to the nodes again,
	// besides whenever a node's FrIDE comes up.
	frideRetry time.Duration
	// frideMergeCheck is how often the core asks GitHub whether open FrIDE
	// work merged, to close it (fride_merged.go).
	frideMergeCheck time.Duration
	// frideFailoverUnit is what one of fride.failover_minutes is.
	frideFailoverUnit time.Duration
	// frideFailoverGrace is how long a core that just started gives its
	// nodes to connect again before it moves work off those that have not
	// (at most the failover's own threshold).
	frideFailoverGrace time.Duration
	// frideGather is how long the relay gathers FrIDE's news before it
	// sends any, so that one text a node sends for several threads at
	// once goes out once; frideRepeat is how long after that the same
	// text from that node is still taken as sent.
	frideGather, frideRepeat time.Duration
	// frideStallRepeat is how long the relay drops a thread's stall notice
	// that only repeats the last one.
	frideStallRepeat time.Duration
	// frideIdleCheck is how often the core looks for FrIDE instances that
	// idled long enough to stop; frideIdleUnit is what one of their
	// idle_stop_minutes is.
	frideIdleCheck, frideIdleUnit time.Duration
	// frideAgentGap is the least time between two runs of a scheduled
	// agent that FrIDE's news starts; what comes meanwhile waits for the
	// next.
	frideAgentGap time.Duration
	// nodeSessionMinAge is the least age of a node session housekeeping
	// stops (see nodeSessionFindings).
	nodeSessionMinAge time.Duration
	// reapGrace is how long reapOrphanedRuns gives a group to end after
	// SIGTERM before it kills it.
	reapGrace time.Duration
	// vaultTick is how often the vault's loop looks at what is due.
	vaultTick time.Duration
	// secretFoldersChange is how long after a version of the secret
	// folders a change to them is backed up at the earliest.
	secretFoldersChange time.Duration
	// approvalTimeout is how long an approval waits for its answer; 0 is
	// policy.approval_timeout_minutes.
	approvalTimeout time.Duration
	// coreMovePoll and coreSecretsPoll are how long the !movecore poll
	// and the keep/forget poll after a move wait for a vote.
	coreMovePoll, coreSecretsPoll time.Duration
	// liveReady is how long a live session gets to start and answer its
	// check, liveIdle how long one may idle, and liveBackoff how long a
	// brain's sessions are left alone after the first that did not come up
	// (doubling to three times).
	liveReady, liveIdle, liveBackoff, liveSettle time.Duration
	// liveCheck, when set, also limits the wait for the answer to a
	// session's check, counted from when the check is sent; liveReady
	// still bounds the whole start. 0 (the bridge's own) leaves it to
	// liveReady alone. A test sets it to fail the check quickly while the
	// CLI still gets liveReady to connect.
	liveCheck time.Duration
	// liveTurnIdle is how long a live session's turn may show an API
	// error with nothing more written before it counts as failed; 0 waits
	// for its hook alone.
	liveTurnIdle time.Duration
	// liveStall is how long a live session's turn may wait for Claude, with
	// no tool running, before it counts as stalled and starts over in a
	// fresh session; 0 never does. Of 27,676 calls on a sound network none
	// took longer than 236 s to its next hook, and Claude Code tries a
	// silent call again itself after about 3 minutes.
	liveStall time.Duration
	// liveMoveRetry is how long a session that runs here although its node
	// is named waits before it tries the node again after a start there
	// failed, doubling up to liveBackoff.
	liveMoveRetry time.Duration
	// liveSettle is how long a session's channel server is left to register
	// with the CLI before the first message is passed to it.
	// liveTurns and liveAge are how many turns and how long a session
	// serves before a new one takes over.
	liveTurns int
	liveAge   time.Duration
	// coreMove are a move's timings (the defaults of nodes when zero).
	coreMove nodes.MoveOptions
	// errandGather is how long an errand waits after the person's
	// message for the next one before its run answers them all, and
	// errandSweep how often errands are looked at for their deadline.
	errandGather, errandSweep time.Duration
	// callRing is how long an errand's call rings before it counts as not
	// picked up (call_runtime.go).
	callRing time.Duration
	// errandCallIdle is how long a silence on an errand's call ends it
	// (call_runtime.go).
	errandCallIdle time.Duration
	// callNoAudio is how long a call may bring no sound from the other
	// side once its audio flows before Fridolin hangs up and writes
	// instead (call_runtime.go).
	callNoAudio time.Duration
	// healBackoff, when set, is the wait before every self-heal retry; 0
	// is selfheal.backoff_seconds and its doubling.
	healBackoff time.Duration
}

// defaultWaits are the waits of the binary's bridge.
func defaultWaits() waits {
	return waits{
		shutdownGrace:       shutdownGrace,
		workingNotice:       10 * time.Second,
		postResultGrace:     5 * time.Second,
		runWaitDelay:        5 * time.Second,
		runTimeoutUnit:      time.Minute,
		frideRetry:          30 * time.Second,
		frideMergeCheck:     3 * time.Minute,
		frideFailoverUnit:   time.Minute,
		frideFailoverGrace:  5 * time.Minute,
		frideGather:         3 * time.Second,
		frideRepeat:         time.Minute,
		frideStallRepeat:    6 * time.Hour,
		frideIdleCheck:      time.Minute,
		frideIdleUnit:       time.Minute,
		frideAgentGap:       time.Hour,
		nodeSessionMinAge:   time.Minute,
		reapGrace:           3 * time.Second,
		vaultTick:           time.Minute,
		secretFoldersChange: 10 * time.Minute,
		coreMovePoll:        30 * time.Minute,
		coreSecretsPoll:     24 * time.Hour,
		liveReady:           90 * time.Second,
		liveIdle:            30 * time.Minute,
		liveBackoff:         5 * time.Minute,
		liveMoveRetry:       time.Minute,
		liveSettle:          3 * time.Second,
		liveTurnIdle:        3 * time.Minute,
		liveStall:           4 * time.Minute,
		liveTurns:           50,
		liveAge:             12 * time.Hour,
		errandGather:        20 * time.Second,
		errandSweep:         time.Minute,
		callRing:            45 * time.Second,
		errandCallIdle:      45 * time.Second,
		callNoAudio:         5 * time.Second,
	}
}

// waitsOr is *w, or defaultWaits when w is nil.
func waitsOr(w *waits) waits {
	if w == nil {
		return defaultWaits()
	}
	return *w
}

// testHooks are what tests watch or replace in a bridge (Options.hooks);
// the binary leaves them nil.
type testHooks struct {
	// approvalWaitEnded runs as a call's wait for approval id ends
	// unanswered, once the call stopped waiting: tests decide the approval
	// at that moment.
	approvalWaitEnded func(id string)
	// approvalDecided runs in decide once bridge.db has the answer to
	// approval id and before decide hands it on: tests start a call at
	// that moment.
	approvalDecided func(id string)
	// vaultBackends builds the vault's backends in place of
	// defaultVaultBackends: tests hand in local ones.
	vaultBackends func(ctx context.Context, s *vaultService, cfg *config.Settings) (vaultBackends, error)
	// connections points the calls of the connections at fake OpenAI and
	// ElevenLabs servers in place of the real ones.
	connections *connections.Endpoints
	// gitlab is the client the GitLab check goes out with: tests hand in
	// one that trusts their fake GitLab's certificate.
	gitlab *http.Client
	// appPush is the client the app's pushes go out with: tests hand in
	// one that reaches no push service.
	appPush *http.Client
	// errandRun answers an errand's run in place of the model: tests
	// hand in what it says.
	errandRun func(errand.Errand) (string, error)
	// placeCall places an errand's calls in place of WhatsApp's call
	// stack: tests hand in a fake call.
	placeCall func(ctx context.Context, number string) (whatsapp.Call, error)
	// google changes the Google sign-in's options before the bridge makes
	// it: tests point it at a fake Google.
	google func(google.Options) google.Options
	// ffmpeg finds the ffmpeg voice notes are made with in place of the
	// helper folders: tests hand in theirs, or none ("").
	ffmpeg func() string
	// liveHostNode and liveStartOnNode stand in for the node a brain's
	// live session is to run on and the start there: tests fake a node.
	liveHostNode    func(brainID string) (nodes.View, string)
	liveStartOnNode func(h *liveHost, r *commandRunner, spec brain.RunSpec, s *liveSession, v nodes.View) error
}
