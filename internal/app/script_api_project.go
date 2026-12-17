package app

import (
	"context"
	"net/http"

	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"go.mau.fi/whatsmeow/types"
)

func (b *App) newScriptAPI() *httpapi.ScriptAPI {
	return &httpapi.ScriptAPI{
		Authorize:     func(r *http.Request) (chat.Principal, error) { return b.scriptAuth.authorize(r) },
		Recipient:     b.scriptRecipient,
		MaySend:       func(who chat.Principal, jid string) error { return b.maySend(who, jid, b.cfgs.Get()) },
		TokenRequired: errTokenRequired,
		SendExternal: func(ctx context.Context, who chat.Principal, jid, text string) (string, error) {
			return b.pipeline.SendExternal(ctx, who, jid, text)
		},
		ToUpdates: b.sendToUpdates,
		IngestPolicy: func() httpapi.IngestPolicy {
			cfg := b.cfgs.Get()
			return httpapi.IngestPolicy{Enabled: cfg.Ingest.Enabled, OwnerChat: ownerChat(cfg)}
		},
		Brain: func(id string) *brain.Brain { return b.brainMgr.Get(id) },
		IngestTarget: func(who chat.Principal, br *brain.Brain, paths []string, sender, text, owner string) (string, error) {
			return b.pipeline.Ingest(who, br, paths, sender, text, owner)
		},
		TakeCode: b.takeCode,
	}
}

func (b *App) scriptRecipient(ctx context.Context, raw string) (string, error) {
	to, err := chatJID(raw)
	if err == nil {
		err = checkRecipient(to)
	}
	if err != nil {
		return "", err
	}
	// Preserve number-based history when a recipient arrives as a LID.
	if to.Server == types.HiddenUserServer && b.lids != nil {
		to = canonicalUser(ctx, b.lids(), to, types.EmptyJID)
	}
	return to.String(), nil
}
