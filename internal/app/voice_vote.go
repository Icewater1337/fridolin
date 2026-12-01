package app

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/Icewater1337/fridolin/internal/chat"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
)

// voiceVote takes a spoken yes or no from the owner's paired phone (the
// plaud package checks its signature) as a vote on the approval waiting in
// the owner's own chat, as a vote on its WhatsApp poll is taken. It
// resolves only when exactly one thing waits there; with several, or one
// that is a question, it asks back and changes nothing. took is false when
// nothing waits, so the words go to the brain as any question do.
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
	var mine []store.Approval
	for _, a := range pending {
		if chat.IdentityKey(a.Chat) == chat.IdentityKey(owner) && a.ExpiresAt.After(time.Now()) {
			mine = append(mine, a)
		}
	}
	switch {
	case len(mine) == 0:
		return "", false
	case len(mine) > 1 || mine[0].Kind != approvalKind:
		return "Something waits for your answer, but I am not sure which one it is. Please answer in WhatsApp.", true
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
		return "Approved.", true
	case err == nil && got.Status == store.ApprovalDenied:
		return "Denied.", true
	}
	return "That is no longer waiting for an answer.", true
}
