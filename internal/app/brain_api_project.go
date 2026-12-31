package app

import (
	"context"
	"net/http"
	"strings"

	brainruntime "github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/httpapi"
)

func (b *App) brainAPIHandler() http.Handler {
	return (&httpapi.BrainAPI{
		BrainForToken: func(tok string) *brainruntime.Brain { return b.brainMgr.Get(b.runTokens.brainOf(tok)) },
		OwnsChat:      b.ownsChat,
		ReadPoll: func(ctx context.Context, id string) (string, any, error) {
			p, err := b.store.Poll(ctx, id)
			if err != nil {
				return "", nil, err
			}
			return p.ChatJID, p, nil
		},
		RecentPolls: func(ctx context.Context, jid string, n int, keep func(string) bool) (any, int, error) {
			p, err := b.store.RecentPolls(ctx, jid, n, keep)
			return p, len(p), err
		},
		Google:         func() httpapi.BrainCalendarService { return b.google },
		CalendarWrites: calendarWrites{b},
		MailWrites:     calendarWrites{b},
		MailInbox:      mailInbox{b},
		MCPTools:       b.mcpToolsFor,
		MCPCall:        b.mcpCall,
		LiveNext:       b.live.next,
		LiveEnd:        b.live.end,
		LiveGuard:      b.live.guard,
		LiveBeat:       b.live.beat,
		Memory:         brainMemory{b},
	}).Handler()
}

// remoteBrainAPIHandler is the brain API on the tailnet listener: for the
// token of a live session that runs on a node (runInfo.Node), which reaches
// the core over the tailnet, and no other. Every other run's token works on
// this machine's loopback alone, as before.
func (b *App) remoteBrainAPIHandler() http.Handler {
	return nodeSessionsOnly(b.runTokens.runOf, b.brainAPIHandler())
}

// nodeSessionsOnly passes inner the requests whose token is a run's on a
// node (runOf), and refuses the rest.
func nodeSessionsOnly(runOf func(string) (runInfo, bool), inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if info, ok := runOf(tok); !ok || info.Node == "" {
			httpapi.WriteErr(w, http.StatusUnauthorized, "the brain API answers on the tailnet only to a live session that runs on a node")
			return
		}
		inner.ServeHTTP(w, r)
	})
}
