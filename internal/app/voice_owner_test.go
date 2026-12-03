package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/store"
)

// secondNumber is another person to write to.
const secondNumber = "+15550001235" // personal-data:ignore (a fictional 555 number)

// TestErrandByVoiceCountsAsTheOwnersOwnChat: a question from the owner's
// paired phone, answered in their DM, opens an errand to someone known
// without a poll, as a typed message does; the same words from any other
// source, chat or sender still ask.
func TestErrandByVoiceCountsAsTheOwnersOwnChat(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		m     chat.Inbound
		asked bool
	}{
		{"owner's phone, owner's DM", chat.Inbound{JID: harnessDM, Sender: "voice", Source: chat.SourceIngest, OwnerVoice: true}, false},
		{"ingest without the phone's mark", chat.Inbound{JID: harnessDM, Sender: "voice", Source: chat.SourceIngest}, true},
		{"a Plaud sync hand-off", chat.Inbound{JID: harnessDM, Sender: "plaud", Source: chat.SourceIngest}, true},
		{"the mark in another chat", chat.Inbound{JID: errandJID, Sender: "voice", Source: chat.SourceIngest, OwnerVoice: true}, true},
		{"the mark in a group", chat.Inbound{JID: "120363000000000000@g.us", Sender: "voice", Source: chat.SourceIngest, OwnerVoice: true}, true},
		{"the mark on a WhatsApp message from a stranger", chat.Inbound{JID: errandJID, Sender: errandNumber, Source: chat.SourceWhatsApp, OwnerVoice: true}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, _ := errandHarness(t)
			ctx := context.Background()
			if err := h.b.store.SaveErrandContact(ctx, store.ErrandContact{Contact: errandNumber, Name: "Alex", Brain: "core", State: store.ContactKnown, UpdatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			out, err := h.b.openErrand(ctx, h.errandCaller("core", c.m), dinner)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(out, "waits for the owner's approval"); got != c.asked {
				t.Errorf("asked = %v, want %v: %q", got, c.asked, out)
			}
		})
	}
	// A new person asks even from the owner's own voice.
	h, _ := errandHarness(t)
	voice := h.errandCaller("core", chat.Inbound{JID: harnessDM, Sender: "voice", Source: chat.SourceIngest, OwnerVoice: true})
	if out, err := h.b.openErrand(context.Background(), voice, dinner); err != nil || !strings.Contains(out, "Fridolin never wrote to them") {
		t.Errorf("someone new by voice: %q %v", out, err)
	}
}

// TestSpokenYesVotesOnlyOnWhatTheOwnerJustHeard: a spoken yes or no
// votes only on the one approval raised by a run that answered a voice
// question, within voiceVoteWindow of that spoken answer, and says what it
// decided. An older, unrelated approval in the owner's chat is never
// voted on, and the yes goes on to the brain (took false), #889.
func TestSpokenYesVotesOnlyOnWhatTheOwnerJustHeard(t *testing.T) {
	t.Parallel()
	h, _ := errandHarness(t)
	ctx := context.Background()
	ids := map[string]string{} // run → the approval it raised
	ask := func(c mcpCaller, number string) {
		t.Helper()
		defer func() {
			p, _, _ := h.b.store.Approvals(ctx, 0)
			for _, a := range p {
				if a.Run == c.run.ID {
					ids[c.run.ID] = a.ID
				}
			}
		}()
		r := dinner
		r.Number = number
		if out, err := h.b.openErrand(ctx, c, r); err != nil || !strings.Contains(out, "waits for the owner") {
			t.Fatalf("%q %v", out, err)
		}
	}
	status := func(run string) string {
		t.Helper()
		if id := ids[run]; id != "" {
			if a, err := h.b.store.ApprovalByID(ctx, id); err == nil {
				return a.Status
			}
		}
		return "none"
	}
	voiceRun := func() (mcpCaller, time.Time) {
		at := time.Now()
		c := h.errandCaller("core", chat.Inbound{JID: harnessDM, Sender: "voice", Source: chat.SourceIngest, OwnerVoice: true, At: at})
		h.b.voiceTurns.started(c.run.ID, at, time.Now())
		return c, at
	}

	// Hours ago a scheduled run asked; nobody answered the poll.
	scheduled := h.errandCaller("core", chat.Inbound{JID: harnessDM, Brain: "core", Sender: "fridolin", Text: "check-in", Source: chat.SourceSchedule})
	ask(scheduled, errandWritten)
	// Now a voice question whose answer asks nothing of the bridge.
	_, at := voiceRun()
	h.b.voiceTurns.answered(at, time.Now())
	if said, took := h.b.voiceVote(harnessDM, true); took {
		t.Fatalf("a yes after an unrelated voice answer voted: %q", said)
	}
	if got := status(scheduled.run.ID); got != store.ApprovalPending {
		t.Fatalf("the older approval is %s", got)
	}

	// A voice run raises an approval: not before the phone heard it.
	voice, at := voiceRun()
	ask(voice, secondNumber)
	if _, took := h.b.voiceVote(harnessDM, true); took {
		t.Error("a yes before the spoken answer voted")
	}
	h.b.voiceTurns.answered(at, time.Now())
	if _, took := h.b.voiceVote(errandJID, true); took {
		t.Error("a yes from another chat voted")
	}
	if said, took := h.b.voiceVote(harnessDM, false); !took || !strings.HasPrefix(said, "Declined: ") || len(said) <= len("Declined: ") {
		t.Errorf("with the heard one waiting: %q %v", said, took)
	}
	if got := status(voice.run.ID); got != store.ApprovalDenied {
		t.Errorf("the heard approval is %s", got)
	}
	if got := status(scheduled.run.ID); got != store.ApprovalPending {
		t.Errorf("the older approval is %s", got)
	}
	if said, took := h.b.voiceVote(harnessDM, true); took {
		t.Errorf("a second yes was taken: %q", said)
	}

	// Two heard approvals: no vote, the words go to the brain.
	two, at := voiceRun()
	// Own numbers: the declined errand above ends on a goroutine (errandDecided), so secondNumber may still be live.
	ask(two, "+15550001238") // personal-data:ignore (a fictional 555 number)
	ask(two, "+15550001236") // personal-data:ignore (a fictional 555 number)
	h.b.voiceTurns.answered(at, time.Now())
	if said, took := h.b.voiceVote(harnessDM, true); took {
		t.Errorf("with two heard: %q", said)
	}

	// Past the window: no vote.
	late, at := voiceRun()
	p, _, _ := h.b.store.Approvals(ctx, 0)
	for _, a := range p {
		h.b.decide(ctx, a.ID, store.ApprovalDenied, "", "test", answerAsMessage)
	}
	ask(late, "+15550001237") // personal-data:ignore (a fictional 555 number)
	h.b.voiceTurns.answered(at, time.Now().Add(-voiceVoteWindow-time.Minute))
	if said, took := h.b.voiceVote(harnessDM, true); took {
		t.Errorf("a yes past the window voted: %q", said)
	}
	// Within it, it votes and names the action.
	h.b.voiceTurns.answered(at, time.Now())
	if said, took := h.b.voiceVote(harnessDM, true); !took || !strings.HasPrefix(said, "Approved: ") {
		t.Errorf("within the window: %q %v", said, took)
	}
	if a, _, _ := h.b.store.Approvals(ctx, 0); len(a) != 0 {
		t.Errorf("still pending: %+v", a)
	}
}
