package app

import (
	"context"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/Icewater1337/fridolin/internal/chat"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
)

// voiceVoteWindow is how long after a voice question's spoken answer a
// spoken yes or no may still vote on an approval its run raised.
const voiceVoteWindow = 10 * time.Minute

// voiceTurns are the runs that answer a voice question from the owner's
// paired phone (admitRun), by run id, and when the phone got the answer.
// Only memory: after a restart no spoken word votes until the next voice
// question, which only narrows what one may approve.
type voiceTurns struct {
	mu   sync.Mutex
	runs map[string]*voiceTurn
}

type voiceTurn struct {
	question time.Time // the question's Inbound.At, which submitAsk set
	started  time.Time
	answered time.Time // zero until the spoken answer went to the phone
}

// started notes run as one that answers the voice question asked at
// question, and forgets the turns too old to vote for.
func (v *voiceTurns) started(run string, question, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.runs == nil {
		v.runs = map[string]*voiceTurn{}
	}
	for id, t := range v.runs {
		// A run is stopped after maxApprovalWait and its own timeout
		// long before a day passes; one never answered goes then too.
		if (!t.answered.IsZero() && now.Sub(t.answered) > voiceVoteWindow) || now.Sub(t.started) > 24*time.Hour {
			delete(v.runs, id)
		}
	}
	v.runs[run] = &voiceTurn{question: question, started: now}
}

// answered notes that the answer to the question asked at question was
// read to the phone at now.
func (v *voiceTurns) answered(question, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, t := range v.runs {
		if t.question.Equal(question) {
			t.answered = now
		}
	}
}

// heard reports whether run answered a voice question whose spoken
// answer the phone got at most voiceVoteWindow before now.
func (v *voiceTurns) heard(run string, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	t := v.runs[run]
	return t != nil && !t.answered.IsZero() && !now.Before(t.answered) && now.Sub(t.answered) <= voiceVoteWindow
}

// voiceVote takes a spoken yes or no from the owner's paired phone (the
// plaud package checks its signature) as a vote on the approval the owner
// just heard about by voice, as a vote on its WhatsApp poll is taken: one
// raised by a run that answered a voice question, at most voiceVoteWindow
// after the phone got that answer. Only when exactly one such approval
// waits does it vote, and the reply names the action; with none, several,
// or a question waiting, took is false and the words go to the brain as
// any voice question do (#889).
// shortcut: the spoken reply is English only, as plaud's spokenDetailsInChat is; add the recording's language when the site sends one.
func (b *App) voiceVote(jid string, yes bool) (spoken string, took bool) {
	owner := ownerChat(b.cfgs.Get())
	if owner == "" || chat.IdentityKey(jid) != chat.IdentityKey(owner) {
		return "", false
	}
	ctx := context.Background()
	pending, _, err := b.store.Approvals(ctx, 0)
	if err != nil {
		return "", false
	}
	now := time.Now()
	var mine []store.Approval
	for _, a := range pending {
		if chat.IdentityKey(a.Chat) == chat.IdentityKey(owner) && a.ExpiresAt.After(now) && b.voiceTurns.heard(a.Run, now) {
			mine = append(mine, a)
		}
	}
	if len(mine) != 1 || mine[0].Kind != approvalKind {
		return "", false
	}
	choice := outboundmsg.ApprovalNo
	if yes {
		choice = outboundmsg.ApprovalYes
	}
	voter, err := types.ParseJID(owner)
	if err != nil {
		return "", false
	}
	a := mine[0]
	b.approvalVote(a.ID, pollVote{Poll: store.SentPoll{Ref: approvalRefPrefix + a.ID, Chat: a.Chat, Brain: a.Brain}, Voter: voter, Selected: []string{choice}})
	switch got, err := b.store.ApprovalByID(ctx, a.ID); {
	case err == nil && got.Status == store.ApprovalApproved:
		return "Approved: " + a.Action, true
	case err == nil && got.Status == store.ApprovalDenied:
		return "Declined: " + a.Action, true
	}
	return "That is no longer waiting for an answer.", true
}
