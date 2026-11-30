package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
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

// TestSpokenYesAnswersTheOnePendingApproval: a spoken yes or no votes on
// the one approval waiting in the owner's chat; with several waiting, or
// from another chat, nothing is decided.
func TestSpokenYesAnswersTheOnePendingApproval(t *testing.T) {
	t.Parallel()
	h, _ := errandHarness(t)
	ctx := context.Background()
	scheduled := func(number string) {
		t.Helper()
		r := dinner
		r.Number = number
		c := h.errandCaller("core", chat.Inbound{JID: harnessDM, Brain: "core", Sender: "fridolin", Text: "check-in", Source: chat.SourceSchedule})
		if out, err := h.b.openErrand(ctx, c, r); err != nil || !strings.Contains(out, "waits for the owner") {
			t.Fatalf("%q %v", out, err)
		}
	}
	pending := func() int {
		p, _, _ := h.b.store.Approvals(ctx, 0)
		return len(p)
	}
	if _, took := h.b.voiceVote(harnessDM, true); took {
		t.Error("a yes with nothing waiting was taken")
	}
	scheduled(errandWritten)
	if _, took := h.b.voiceVote(errandJID, true); took || pending() != 1 {
		t.Error("a yes from another chat counted")
	}
	scheduled(secondNumber)
	if said, took := h.b.voiceVote(harnessDM, true); !took || !strings.Contains(said, "not sure which") || pending() != 2 {
		t.Errorf("with two waiting: %q %v, %d pending", said, took, pending())
	}
	p, _, _ := h.b.store.Approvals(ctx, 0)
	h.b.decide(ctx, p[1].ID, store.ApprovalDenied, "", "test", answerAsMessage)
	if said, took := h.b.voiceVote(harnessDM, true); !took || said != "Approved." {
		t.Errorf("with one waiting: %q %v", said, took)
	}
	if a, _ := h.b.store.ApprovalByID(ctx, p[0].ID); a.Status != store.ApprovalApproved || a.Answer != outboundmsg.ApprovalYes {
		t.Errorf("approval = %+v", a)
	}
	if said, took := h.b.voiceVote(harnessDM, true); took {
		t.Errorf("a second yes was taken: %q", said)
	}
}
