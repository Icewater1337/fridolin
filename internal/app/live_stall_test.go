package app

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodes"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
)

// stallLimit is the liveStall of the tests that run the fake CLI: longer
// than its hooks, processes of their own, take on a busy machine.
const stallLimit = 2 * time.Second

// onFakeNode has t's sessions start on a node, "mac", that runs them here
// while up says so, and counts the starts.
func onFakeNode(t *testing.T, up func(start int32) error) *atomic.Int32 {
	t.Helper()
	var starts atomic.Int32
	optionsOf(t).hooks.liveHostNode = func(string) (nodes.View, string) {
		return nodes.View{Node: &nodes.Node{ID: "n1", Name: "mac"}}, ""
	}
	optionsOf(t).hooks.liveStartOnNode = func(h *liveHost, r *commandRunner, spec brain.RunSpec, s *liveSession, v nodes.View) error {
		if err := up(starts.Add(1)); err != nil {
			return err
		}
		if err := h.launchHere(r, spec, s); err != nil {
			return err
		}
		h.mu.Lock()
		s.nodeID, s.nodeName = v.ID, v.Name
		h.mu.Unlock()
		return nil
	}
	return &starts
}

func startsOf(lines []liveLine) (n int) {
	for _, l := range lines {
		if l.Event == "start" {
			n++
		}
	}
	return n
}

// TestStalledLiveTurnStartsOver: a turn whose call to Claude hangs is given
// up after liveStall, the owner is told, and a fresh session on the same
// node gets the message once more, with the history and a word on the first
// try. That session serves on.
func TestStalledLiveTurnStartsOver(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_STALL_ON", "hang")
	optionsOf(t).waits.liveStall = stallLimit
	starts := onFakeNode(t, func(int32) error { return nil })
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "hang"}); got != outboundmsg.LiveStalledNotice {
		t.Fatalf("the first thing the owner hears: %q", got)
	}
	h.WaitSent(harnessDM, "live1:")
	msgs := messagesOf(log())
	if len(msgs) != 2 || msgs[0].PID == msgs[1].PID {
		t.Fatalf("want the message in two sessions, got %+v", msgs)
	}
	for _, want := range []string{"<second_try>", "<live_session>", "This session runs on mac, natively"} {
		if !strings.Contains(msgs[1].Content, want) {
			t.Errorf("the fresh session is not told %q:\n%s", want, msgs[1].Content)
		}
	}
	if n := starts.Load(); n != 2 {
		t.Errorf("%d starts on the node, want 2", n)
	}
	if got := h.Answer(inbound{JID: harnessDM, Text: "after"}); !strings.HasPrefix(got, "live2:") {
		t.Errorf("the message after it: %q", got)
	}
	if msgs := messagesOf(log()); strings.Contains(msgs[len(msgs)-1].Content, "<second_try>") {
		t.Error("a later message is told of the second try too")
	}
}

// TestLiveTurnThatStallsTwiceTellsThePerson: a message starts over once.
func TestLiveTurnThatStallsTwiceTellsThePerson(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_STALL_ON", "*")
	optionsOf(t).waits.liveStall = stallLimit
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	h.Inject(inbound{JID: harnessDM, Text: "two"})
	h.WaitSent(harnessDM, outboundmsg.LiveStalledNotice)
	h.WaitSent(harnessDM, outboundmsg.ChatErrStalled)
	if n := len(messagesOf(log())); n != 2 {
		t.Errorf("the message was given to a session %d times, want 2", n)
	}
}

// TestStalledLiveTurnStaysOnItsNode: what a session on a node began never
// starts over in the core's container, where the brain could not reach it.
func TestStalledLiveTurnStaysOnItsNode(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_STALL_ON", "hang")
	optionsOf(t).waits.liveStall = stallLimit
	starts := onFakeNode(t, func(start int32) error {
		if start > 1 {
			return errors.New("mac is offline")
		}
		return nil
	})
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	h.Inject(inbound{JID: harnessDM, Text: "hang"})
	h.WaitSent(harnessDM, outboundmsg.ChatErrStalled)
	if n := starts.Load(); n != 3 {
		t.Errorf("%d starts on the node, want the first and two more", n)
	}
	if n := startsOf(log()); n != 1 {
		t.Errorf("%d sessions ran, want the one that stalled alone", n)
	}
}

// TestStoppingWhileItStartsOver: !stop ends the message also while the
// fresh session starts, and the chat hears nothing more of it.
func TestStoppingWhileItStartsOver(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_STALL_ON", "hang")
	optionsOf(t).waits.liveStall = stallLimit
	starting, release := make(chan struct{}), make(chan struct{})
	starts := onFakeNode(t, func(start int32) error {
		if start == 2 {
			close(starting)
			<-release
			return errors.New("too late")
		}
		return nil
	})
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	h.Inject(inbound{JID: harnessDM, Text: "hang"})
	<-starting
	h.WaitSent(harnessDM, outboundmsg.LiveStalledNotice)
	before := len(h.SentTo(harnessDM))
	if !h.b.brainMgr.Get("main").StopCurrent(false) {
		t.Fatal("nothing to stop")
	}
	h.WaitFor("the run to end", func() bool { return !h.b.brainMgr.Get("main").StopCurrent(false) })
	close(release)
	if got := h.SentTo(harnessDM); len(got) != before {
		t.Errorf("the chat was told more after the stop: %q", got[before:])
	}
	if n, m := starts.Load(), len(messagesOf(log())); n != 2 || m != 1 {
		t.Errorf("%d starts and %d messages after the stop, want 2 and 1", n, m)
	}
}

// TestLongToolCallIsNoStall: a command that runs far longer than liveStall
// is waited for, as the hooks say it runs.
func TestLongToolCallIsNoStall(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_LIVE_TOOL_ON", "build")
	setenv(t, "FRIDOLIN_FAKE_LIVE_TOOL_MS", "3500")
	optionsOf(t).waits.liveStall = stallLimit
	h, log := liveHarness(t, manifest.LiveSessionOwnerDM, nil)
	h.Answer(inbound{JID: harnessDM, Text: "one"})
	h.waitLive("main")
	if got := h.Answer(inbound{JID: harnessDM, Text: "build"}); !strings.HasPrefix(got, "live1:") {
		t.Errorf("the answer after a long command: %q", got)
	}
	if n := startsOf(log()); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
}

// TestLiveBeats: what the hooks report, in the order it can come in, and
// whether the turn then counts as stalled once liveStall has passed.
func TestLiveBeats(t *testing.T) {
	t.Parallel()
	pre := func(tool, id, agent string) httpapi.LiveBeat {
		return httpapi.LiveBeat{Event: "PreToolUse", Tool: tool, IDs: []string{id}, Agent: agent}
	}
	over := func(agent string, ids ...string) httpapi.LiveBeat {
		return httpapi.LiveBeat{Event: "PostToolBatch", IDs: ids, Agent: agent}
	}
	prompt := httpapi.LiveBeat{Event: "UserPromptSubmit"}
	stop := httpapi.LiveBeat{Event: "Stop"}
	for _, tc := range []struct {
		name  string
		old   bool // a fridolin without live-beat
		beats []httpapi.LiveBeat
		want  bool
	}{
		{"the first call hangs", false, []httpapi.LiveBeat{prompt}, true},
		{"an older fridolin", true, []httpapi.LiveBeat{prompt}, false},
		{"a tool runs", false, []httpapi.LiveBeat{prompt, pre("Bash", "1", "")}, false},
		{"the call after a tool", false, []httpapi.LiveBeat{prompt, pre("Bash", "1", ""), over("", "1")}, true},
		{"one of two tools still runs", false, []httpapi.LiveBeat{pre("Bash", "1", ""), pre("Read", "2", ""), over("", "2")}, false},
		{"the end comes in before the start", false, []httpapi.LiveBeat{prompt, over("", "1"), pre("Bash", "1", "")}, true},
		{"a subagent's call", false, []httpapi.LiveBeat{pre("Agent", "1", ""), pre("Bash", "2", "a"), over("a", "2")}, true},
		{"a subagent's tool", false, []httpapi.LiveBeat{pre("Agent", "1", ""), pre("Bash", "2", "a")}, false},
		{"after the turn", false, []httpapi.LiveBeat{prompt, stop}, false},
		{"a subagent goes on after the turn", false, []httpapi.LiveBeat{prompt, stop, pre("Bash", "2", "a"), over("a", "2")}, false},
		{"a tool whose end was lost, a turn later", false, []httpapi.LiveBeat{pre("Bash", "1", ""), stop, prompt}, true},
		{"a tool whose start comes in after the turn, a turn later", false, []httpapi.LiveBeat{over("", "1"), stop, pre("Read", "1", ""), prompt}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := defaultWaits()
			h := newLiveHost(&App{waits: w})
			t.Cleanup(h.Stop)
			s := &liveSession{brain: "main", hub: claudecli.NewLiveHub()}
			h.token["tok"] = s
			h.turnOver(s, !tc.old) // its check
			for _, b := range tc.beats {
				if b.Event == "Stop" {
					h.turnOver(s, !tc.old)
				} else if err := h.beat("tok", b); err != nil {
					t.Fatal(err)
				}
			}
			if h.stalled(s) {
				t.Error("stalled at once")
			}
			h.mu.Lock()
			if !s.lastBeat.IsZero() {
				s.lastBeat = s.lastBeat.Add(-w.liveStall)
			}
			h.mu.Unlock()
			if got := h.stalled(s); got != tc.want {
				t.Errorf("stalled after liveStall: %v, want %v", got, tc.want)
			}
		})
	}
	h := newLiveHost(&App{waits: defaultWaits()})
	t.Cleanup(h.Stop)
	if err := h.beat("other", prompt); err == nil {
		t.Error("a token that is no live session's was taken")
	}
}
