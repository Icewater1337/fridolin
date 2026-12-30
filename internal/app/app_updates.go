package app

import (
	"context"
	"log"
	"os"
	"strings"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/history"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/store"
)

// The app's Updates tab (docs/APP.md, "Updates"): what runs and the
// bridge tell the owner unasked goes there instead of the owner's
// WhatsApp chat, unless the brain's notifications setting says whatsapp.
// Replies to what the owner wrote, and questions, are not updates.

// Kinds of update: what sent it.
const (
	updateAgent        = "agent"
	updateFride        = "fride"
	updateNodeAgent    = "node-agent"
	updateHousekeeping = "housekeeping"
	updateDisk         = "disk"
	updateBrain        = "brain"
	updateBridge       = "bridge"
)

// updateRunsLink is the app's Runs tab, where a scheduled agent's runs are.
const updateRunsLink = "#runs"

// sentToUpdates is where a scheduled run's result went, as its record says.
const sentToUpdates = "the app's Updates"

// toUpdates takes text, news for chat that nobody asked for, into the
// Updates feed, when chat is the owner's direct chat and brain (the
// owner's DM brain for "") notifies in the app. It reports whether it
// did: if not, the caller sends text to chat as before. Nothing in
// Updates is pushed: only questions and approvals are (app_push.go). An
// alert goes to WhatsApp as well while no browser subscribed to the
// app's pushes, so that a failure is never heard of nowhere; toUpdates
// then keeps it and reports false.
func (b *App) toUpdates(ctx context.Context, jid string, u store.Update) bool {
	if !b.updatesFor(jid, u.Brain) {
		return false
	}
	if _, err := b.store.AddUpdate(ctx, u); err != nil {
		log.Printf("updates: keeping %s's news: %v", orDefault(u.Source, u.Kind), err)
		return false
	}
	if !u.Alert {
		return true
	}
	return b.appPushDevices() > 0
}

// notifyOwner tells the owner u.Text, the bridge's own news: in the
// app's Updates when toUpdates takes it, else in target, the owner's
// chat, through the outbox as before.
func (b *App) notifyOwner(ctx context.Context, target string, u store.Update) error {
	if b.toUpdates(ctx, target, u) {
		return nil
	}
	return b.outbox.Text(ctx, target, u.Text, b.cfgs.Get().MaxChunkSize)
}

// sendToUpdates takes what a brain sends the owner through /send (a
// progress ping, a job done, an alert) into the app's Updates, as
// toUpdates does, and records it in the owner's DM brain's history as
// /send does. A request for a one-time code stays in the chat, which
// answers it; so does what a script sends, whose /send contract stays.
func (b *App) sendToUpdates(ctx context.Context, who chat.Principal, jid, text string, alert bool) bool {
	if who.Kind != chat.CallerBrain {
		return false
	}
	br := b.brainMgr.BrainFor(jid, false)
	if br != nil && br.AsksForCode(text) {
		return false
	}
	if !b.toUpdates(ctx, jid, store.Update{Brain: who.Brain, Kind: updateBrain, Source: who.Brain, Text: text, Alert: alert}) {
		return false
	}
	if br != nil {
		br.AppendEntry(history.Entry{From: who.Brain, Chat: jid, Text: text, Type: history.Out, Via: who.Via(), Update: true})
	}
	return true
}

// updatesFor reports whether news for jid from brain goes to the Updates
// feed: jid is the owner's direct chat, and the brain notifies in the app.
func (b *App) updatesFor(jid, brain string) bool {
	if !chat.IsDirectJID(jid) || !b.isOwner(jid) {
		return false
	}
	br := b.brainMgr.Get(brain)
	if br == nil {
		br = b.brainMgr.BrainFor(jid, false)
	}
	return br == nil || br.Manifest().NotifiesInApp()
}

// appPushDevices is how many browsers subscribed to the app's pushes.
func (b *App) appPushDevices() int {
	b.appPush.Lock()
	defer b.appPush.Unlock()
	if _, err := os.Stat(b.appPushPath()); err != nil {
		return 0
	}
	f, _, err := b.loadAppPush()
	if err != nil {
		return 0
	}
	return len(f.Subscriptions)
}

// appUpdates answers GET /api/app/updates.
func (b *App) appUpdates(ctx context.Context, limit int) (httpapi.AppUpdates, error) {
	rows, unread, err := b.store.Updates(ctx, limit)
	out := httpapi.AppUpdates{Items: make([]httpapi.AppUpdate, 0, len(rows)), Unread: unread}
	for _, u := range rows {
		out.Items = append(out.Items, httpapi.AppUpdate{ID: u.ID, Kind: u.Kind, Source: u.Source, Brain: u.Brain,
			Text: strings.TrimSpace(u.Text), Link: u.Link, Alert: u.Alert, Read: u.Read, At: u.At})
	}
	return out, err
}

// appReadUpdates answers POST /api/app/updates/read.
func (b *App) appReadUpdates(ctx context.Context, id int64) error {
	return b.store.ReadUpdates(ctx, id)
}
