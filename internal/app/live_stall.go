package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	prompttext "github.com/Icewater1337/fridolin/internal/prompt"
)

// A call to Claude can hang: the request went out and nothing ever comes
// back, as on a network that drops connections that stay quiet for a few
// seconds. Claude Code then waits, and tries again, for many minutes
// without a word, and its spinner keeps turning, so its screen does not
// show it. Its hooks do. fridolin live-beat reports each prompt that goes
// in, each tool call that starts and each batch of them that is over
// (liveHost.beat): a turn that runs no tool waits for Claude, and one that
// has done so for liveStall is stalled (liveHost.stalled). A long command,
// or a question that waits for the owner, is a tool call, and never counts.
//
// A stalled turn starts over (liveHost.again): its session is stopped, the
// owner is told, and a fresh session gets the message once more. It starts
// where the stalled one ran: for a brain on its node that is the node, and
// never this container, where the brain could not reach what it works on.

// liveSubagentTools are the tools that only wait for a subagent, whose own
// calls to Claude can hang as well.
var liveSubagentTools = map[string]bool{"Agent": true, "Task": true}

// beat is POST /brain/live/beat: what the session whose token it is just
// began or ended. The hooks run in the background, so that a call's end can
// come before its start.
func (h *liveHost) beat(token string, b httpapi.LiveBeat) error {
	s := h.byToken(token)
	if s == nil {
		return apperr.New(apperr.NotFound, "this token is no live session's")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// A subagent that goes on after the turn says nothing about the
	// session itself, which is in no call then.
	if b.Agent == "" || !s.lastBeat.IsZero() {
		s.lastBeat = time.Now()
	}
	if s.tools == nil {
		s.tools, s.ended = map[string]bool{}, map[string]time.Time{}
	}
	for _, id := range b.IDs {
		if b.Event != "PreToolUse" {
			delete(s.tools, id)
			s.ended[id] = time.Now()
		} else if _, over := s.ended[id]; !over {
			s.tools[id] = !liveSubagentTools[b.Tool]
		}
	}
	return nil
}

// liveEndedKeep is how long a session remembers a tool call that ended,
// so that its start, coming in late, even after the turn, is ignored.
const liveEndedKeep = 10 * time.Minute

// turnOver notes that a turn of s ended, as its Stop hook says: the
// session is in no call to Claude until the next beat. beats says its
// fridolin has live-beat.
func (h *liveHost) turnOver(s *liveSession, beats bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s.beats = s.beats || beats
	s.lastBeat = time.Time{}
	clear(s.tools)
	maps.DeleteFunc(s.ended, func(_ string, at time.Time) bool { return time.Since(at) > liveEndedKeep })
}

// stalled says whether the turn of s has waited for Claude, with no tool
// running, for liveStall. A session whose fridolin is too old for live-beat
// never counts as stalled: nothing tells its long command from a hang.
func (h *liveHost) stalled(s *liveSession) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	limit := h.b.waits.liveStall
	if limit <= 0 || !s.beats || s.lastBeat.IsZero() || time.Since(s.lastBeat) < limit {
		return false
	}
	for _, running := range s.tools {
		if running {
			return false
		}
	}
	return true
}

// liveAgainNote opens the message a fresh session gets after the turn of
// the one before it stalled.
const liveAgainNote = "<second_try>\nThe session that had the message below before you stopped getting answers from Claude's API, so it was ended and you start over. It may have done part of the work already, and the person has not seen a reply. Before each step that changes something or reaches somebody (a file, a booking, a message, a task you hand on), check whether it is done already, and do not do it twice. Say in your reply if something is left half done.\n</second_try>\n\n"

// again gives spec's message, on which the turn of old stalled, to a fresh
// session, once.
func (h *liveHost) again(ctx context.Context, r *commandRunner, old *liveSession, spec brain.RunSpec, cb claudecli.Callbacks, pol *runPolicy) claudecli.Result {
	// In the background, as WhatsApp may be slow to take it.
	go h.b.workingNotice(spec.Message.JID, outboundmsg.LiveStalledNotice)
	s, err := h.restart(ctx, r, spec, old)
	if err != nil {
		log.Printf("brain %s: the message is not tried again: %v", spec.ID, err)
		return claudecli.Result{Err: err}
	}
	prompt := spec.LivePrompt
	spec.LivePrompt = func(kind prompttext.LiveTurn) string { return liveAgainNote + prompt(kind) }
	cb.Notice = func() {} // the owner knows already
	return h.turn(ctx, r, s, spec, cb, pol)
}

// restart starts a session in place of old, which was stopped, and waits
// until it is ready. Its first call to Claude can hang as well, so a start
// that fails is tried once more.
func (h *liveHost) restart(ctx context.Context, r *commandRunner, spec brain.RunSpec, old *liveSession) (*liveSession, error) {
	// Never two at the same work. For a session on a node Done comes at
	// once, and the node ends it before it starts the next (brainStart).
	select {
	case <-old.proc.Done():
	case <-ctx.Done():
		return nil, runStopped(ctx, spec)
	}
	fingerprint := liveFingerprint(r, spec) + h.b.liveHostKey(spec.ID)
	var why string
	for range 2 {
		if h.ctx.Err() != nil {
			return nil, claudecli.ErrInterrupted
		}
		if h.b.locked() {
			return nil, &brain.RunRefused{Reason: "lockdown, and the message would start over", Notice: outboundmsg.LockdownRefusedNotice}
		}
		s := &liveSession{brain: old.brain, chat: old.chat, fingerprint: fingerprint, hub: claudecli.NewLiveHub(), started: time.Now(), nodeOnly: old.nodeID != ""}
		h.mu.Lock()
		if cur := h.sess[s.brain]; cur != nil && !cur.stopped {
			h.mu.Unlock()
			return nil, fmt.Errorf("%w, and another chat's session took its place", claudecli.ErrStalled)
		}
		h.sess[s.brain] = s
		h.mu.Unlock()
		started := make(chan struct{})
		h.wg.Go(func() {
			defer close(started)
			h.start(r, spec, s)
		})
		select {
		case <-started:
		case <-ctx.Done():
			h.mu.Lock()
			h.stopLocked(s)
			h.mu.Unlock()
			return nil, runStopped(ctx, spec)
		}
		h.mu.Lock()
		ready := s.ready && !s.stopped
		why = h.fails[s.brain].err
		h.mu.Unlock()
		if ready {
			return s, nil
		}
	}
	return nil, fmt.Errorf("%w, and a fresh session did not come up (%s)", claudecli.ErrStalled, why)
}

// runStopped is the error of a run whose ctx ended: at its time limit, or
// because somebody stopped it.
func runStopped(ctx context.Context, spec brain.RunSpec) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return claudecli.TimedOut(spec.Settings.RunTimeout)
	}
	return claudecli.ErrInterrupted
}
