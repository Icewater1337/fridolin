package app

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/history"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
)

// FrIDE through nodes (docs/NODES.md, "FrIDE"; PLAN.md, Workstream E):
// the core brain hands coding work to FrIDE on a node with the fride_*
// tools, fridolin keeps which chat each piece of work came from
// (store.FrideThread), relays FrIDE's news there, moves work between nodes
// through the vault, and archives a closed task's workspace into the vault.

// frideRuntime is the core's side of FrIDE. Its goroutines start with the
// first news or the first work, and stop with the bridge.
type frideRuntime struct {
	b *App
	// born is when this core started: the failover gives its nodes a
	// moment to connect again after it, and counts a node it never heard
	// from as offline since then.
	born time.Time

	once   sync.Once
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	news   chan frideNews
	kick   chan struct{}

	mu sync.Mutex
	// locks guard a thread's row between reading and writing it; busy
	// are the threads a move or a close works on.
	locks map[int64]*sync.Mutex
	busy  map[int64]string
	// lastErr is the last failure each thread's chat was told of, which
	// a quiet chat is not told again; sent is when the relay last sent a
	// node's text to a chat (frideSentKey), which it does not send again
	// within waits.frideRepeat. The relay alone uses both.
	lastErr map[int64]string
	sent    map[string]time.Time
	// stalled is the last stall notice of each thread the relay took
	// (FrideStallKey), which it drops again within waits.frideStallRepeat.
	stalled map[int64]frideStall
	// mergeErr is what closing each thread whose pull requests merged
	// last failed with, told once (mergeSeen); under mu.
	mergeErr map[int64]string

	// inst are the FrIDE instances (fride_instances.go).
	inst *frideInstances

	// stuck is when each instance (node/instance) was first seen unable
	// to run on the node its work is on (stranded).
	stuckMu sync.Mutex
	stuck   map[string]time.Time

	// bucketFailed is when each bucket (node/@bucket) last did not take
	// work (placeInBucket); under mu.
	bucketFailed map[string]time.Time
}

type frideStall struct {
	key string
	at  time.Time
}

type frideNews struct {
	node string
	ev   nodeproto.FrideEvent
}

func newFrideRuntime(b *App) *frideRuntime {
	ctx, cancel := context.WithCancel(context.Background())
	f := &frideRuntime{b: b, born: time.Now(), ctx: ctx, cancel: cancel, news: make(chan frideNews, 256), kick: make(chan struct{}, 1),
		locks: map[int64]*sync.Mutex{}, busy: map[int64]string{}, lastErr: map[int64]string{}, sent: map[string]time.Time{}, stalled: map[int64]frideStall{}, mergeErr: map[int64]string{},
		stuck: map[string]time.Time{}, bucketFailed: map[string]time.Time{}}
	f.inst = newFrideInstances(f)
	return f
}

// start runs the relay, the queue, the instances' loop and the look for
// merged work once.
func (f *frideRuntime) start() {
	if f.ctx.Err() != nil {
		return
	}
	f.once.Do(func() {
		f.wg.Go(f.relayLoop)
		f.wg.Go(f.queueLoop)
		f.wg.Go(f.inst.loop)
		f.wg.Go(f.mergeLoop)
	})
}

// Stop stops both and waits for them: before the store closes.
func (f *frideRuntime) Stop() {
	f.cancel()
	f.wg.Wait()
}

// onEvent takes a node's news (nodes.Options.OnEvent): FrIDE's, in order.
func (f *frideRuntime) onEvent(node string, ev nodeproto.Event) {
	if ev.Kind != nodeproto.EventFride {
		return
	}
	var fe nodeproto.FrideEvent
	if err := json.Unmarshal(ev.Data, &fe); err != nil {
		log.Printf("fride: unreadable news from node %s: %v", node, err)
		return
	}
	if f.ctx.Err() != nil {
		return
	}
	f.start()
	f.inst.touch(fe.Instance)
	select {
	case f.news <- frideNews{node: node, ev: fe}:
	default:
		log.Printf("fride: dropped %s of thread %d from node %s: too much news waiting", fe.Event, fe.ThreadID, node)
	}
}

// onDeclare hears that a node offers something new: waiting work may go
// there now, or to an instance that came up there.
func (f *frideRuntime) onDeclare(n *nodes.Node) {
	if n.Declared.Fride == nil && n.Declared.FrideHost == nil || f.ctx.Err() != nil {
		return
	}
	f.start()
	f.kickQueue()
}

// kickQueue offers waiting work to the nodes now.
func (f *frideRuntime) kickQueue() {
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

// relayLoop relays FrIDE's news in batches: what arrives within
// waits.frideGather of the first goes together, so that one text a node
// sends for several threads at once is sent once.
func (f *frideRuntime) relayLoop() {
	f.adoptAgentThreads(agentThreadsBefore)
	for {
		var batch []frideNews
		select {
		case <-f.ctx.Done():
			return
		case n := <-f.news:
			batch = append(batch, n)
		}
		gather := time.NewTimer(f.b.waits.frideGather)
	collect:
		for {
			select {
			case <-f.ctx.Done():
				gather.Stop()
				return
			case n := <-f.news:
				batch = append(batch, n)
			case <-gather.C:
				break collect
			}
		}
		var posts []fridePost
		for _, n := range batch {
			if p, ok := f.relay(n.node, n.ev); ok {
				posts = append(posts, p)
			}
		}
		f.post(posts)
	}
}

func (f *frideRuntime) queueLoop() {
	t := time.NewTicker(f.b.waits.frideRetry)
	defer t.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-t.C:
		case <-f.kick:
		}
		f.failover()
		f.retryQueued()
	}
}

// lock locks thread id's row; the returned func unlocks it.
func (f *frideRuntime) lock(id int64) func() {
	f.mu.Lock()
	l := f.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		f.locks[id] = l
	}
	f.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// frideBusyError is claim's: something else works on the thread.
type frideBusyError struct {
	id   int64
	what string
}

func (e *frideBusyError) Error() string { return fmt.Sprintf("FrIDE #%d is busy: %s", e.id, e.what) }

// claim marks thread id busy with what, unless something else works on it.
func (f *frideRuntime) claim(id int64, what string) (release func(), err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if other := f.busy[id]; other != "" {
		return nil, &frideBusyError{id: id, what: other}
	}
	f.busy[id] = what
	return func() {
		f.mu.Lock()
		delete(f.busy, id)
		f.mu.Unlock()
	}, nil
}

// onConnect hears a node connect: one with FrIDE instances may run some
// that idle, from before the core started.
func (f *frideRuntime) onConnect(n *nodes.Node) {
	if n.Declared.FrideHost != nil {
		f.start()
	}
}

// nodeName is how the chat names node id.
func (f *frideRuntime) nodeName(id string) string {
	if n, err := f.b.nodes.Registry().Get(id); err == nil && n.Name != "" {
		return n.Name
	}
	return id
}

// where is how the chat names the FrIDE of instance on node id: the
// node's name, and the instance's after a slash, or the bucket's.
func (f *frideRuntime) where(id, instance string) string {
	if instance == "" {
		return f.nodeName(id)
	}
	if b, ok := nodeproto.FrideBucketOf(instance); ok {
		return f.nodeName(id) + ", bucket " + b
	}
	return f.nodeName(id) + "/" + instance
}

// frideInstanceLoginFix is how the owner gives a node's FrIDE instances
// a Claude login again.
const frideInstanceLoginFix = "renew the Claude login of that node's FrIDE instances (fridolin node fride host setup there), then stop the instance (fride_stop): the next work starts it again"

// say sends text to the thread's chat and records it in the history of the
// brain that started the work, as FrIDE's: the core brain sees FrIDE's
// question there when the answer comes. A scheduled agent's thread only
// records it: its chat is no WhatsApp chat.
// Unless it asks the owner something, it goes to the app's Updates
// instead of the owner's chat (toUpdates), as an alert when alert.
func (f *frideRuntime) say(t store.FrideThread, text string) { f.tell(t, text, frideToUpdates) }

// How a piece of FrIDE's news reaches the owner.
const (
	frideToUpdates = iota // the app's Updates
	frideAlert            // the app's Updates, pushed
	frideAsk              // the chat: it waits for the owner's answer
)

// tell is say, with how.
func (f *frideRuntime) tell(t store.FrideThread, text string, how int) {
	update := false
	if !chat.IsInternalChat(t.Chat) {
		ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
		defer cancel()
		update = how != frideAsk && f.b.toUpdates(ctx, t.Chat, store.Update{Brain: t.Brain, Kind: updateFride, Source: fmt.Sprintf("FrIDE #%d", t.ID), Text: text, Alert: how == frideAlert})
		if !update {
			if err := f.b.wa.SendChunked(ctx, t.Chat, text); err != nil {
				log.Printf("fride: telling %s about FrIDE #%d: %v", t.Chat, t.ID, err)
				return
			}
		}
	}
	if br := f.b.brainMgr.Get(t.Brain); br != nil {
		br.AppendEntry(history.Entry{From: "fride", Chat: t.Chat, Text: text, Type: history.Out, Via: "fride", Update: update})
	}
}

// frideHow is how news of kind reaches the owner.
func frideHow(kind string) int {
	switch kind {
	case nodeproto.FrideQuestion:
		return frideAsk
	case nodeproto.FrideFailed:
		return frideAlert
	}
	return frideToUpdates
}

// sayLoginFailure tells of a failure for want of a Claude login. A scheduled
// agent's chat is no WhatsApp chat, so there it is a failure like any other
// (toAgent): a run of the agent tells the owner, who has to renew the login.
func (f *frideRuntime) sayLoginFailure(t store.FrideThread, node, notice string) {
	if chat.IsScheduleChat(t.Chat) {
		f.toAgent(t, outboundmsg.FrideNews{Thread: t.ID, Node: f.where(node, t.Instance), Kind: nodeproto.FrideFailed, Text: notice, Task: t.TaskID, Branch: t.Branch})
		return
	}
	f.tell(t, notice, frideAlert)
}

// fridePost is a piece of FrIDE's news that relay decided a chat gets.
type fridePost struct {
	t    store.FrideThread
	node string // its id, and its instance after a NUL
	kind string
	news outboundmsg.FrideNews
}

// relay takes FrIDE's news about one of its threads: it records it, and
// reports whether, and as what, the chat that started the work gets it
// (post sends it). A scheduled agent's work goes to a run of that agent
// instead (frideNews).
func (f *frideRuntime) relay(node string, ev nodeproto.FrideEvent) (fridePost, bool) {
	ctx := f.ctx
	t, err := f.b.store.FrideThreadOn(ctx, node, ev.Instance, ev.ThreadID)
	if err != nil {
		if !errors.Is(err, store.ErrNoFrideThread) {
			log.Printf("fride: finding the thread of FrIDE's news: %v", err)
		} else {
			log.Printf("fride: news of thread %d on node %s, which no chat started here (moved away, or started elsewhere); dropped", ev.ThreadID, node)
		}
		return fridePost{}, false
	}
	unlock := f.lock(t.ID)
	t, err = f.b.store.GetFrideThread(ctx, t.ID)
	if err != nil || t.Node != node || t.Instance != ev.Instance || t.FrideThread != ev.ThreadID {
		unlock()
		return fridePost{}, false
	}
	if ev.Status != "" {
		t.FrideStatus = ev.Status
	}
	if ev.TaskID != "" {
		t.TaskID = ev.TaskID
	}
	if ev.Branch != "" {
		t.Branch = ev.Branch
	}
	if err := f.b.store.SaveFrideThread(ctx, t); err != nil {
		log.Printf("fride: recording FrIDE #%d: %v", t.ID, err)
	}
	kind := ev.Kind()
	if ev.Text == "" && ev.Question != "" {
		// A FrIDE that sends only the short form: the long one is both.
		ev.Text = strings.TrimSpace(ev.Question + "\n\n" + ev.Details)
	}
	if kind == nodeproto.FrideQuestion && ev.Question == "" && !outboundmsg.FrideAsks(ev.Text) {
		// Progress FrIDE marked as needing a reply (fride#16): news.
		kind = nodeproto.FrideUpdate
	}
	if outboundmsg.FrideStalled(ev.Text) && (kind == nodeproto.FrideQuestion || kind == nodeproto.FrideUpdate) {
		// "agent … has not moved for 2h", every half hour (#306): progress,
		// and the same again within hours is not news at all.
		kind = nodeproto.FrideUpdate
		key, now := outboundmsg.FrideStallKey(ev.Text), time.Now()
		if last, ok := f.stalled[t.ID]; ok && last.key == key && now.Sub(last.at) < f.b.waits.frideStallRepeat {
			unlock()
			return fridePost{}, false
		}
		f.stalled[t.ID] = frideStall{key: key, at: now}
	}
	item := store.FrideNewsItem{Thread: t.ID, Kind: kind, Text: ev.Text}
	if kind == nodeproto.FrideQuestion {
		item.Question, item.Options, item.Details = ev.Question, ev.Options, ev.Details
	}
	if err := f.b.store.AddFrideNews(ctx, item); err != nil {
		log.Printf("fride: keeping FrIDE #%d's news: %v", t.ID, err)
	}
	// A question for the owner is in the app's Questions tab (app_push.go):
	// only once the downgrade and the stall de-dup above kept it one (#993).
	if kind == nodeproto.FrideQuestion && !chat.IsScheduleChat(t.Chat) {
		go f.b.notifyApp()
	}
	quiet := f.b.cfgs.Get().Live.Fride.News != config.FrideNewsAll
	if kind == nodeproto.FrideFailed && nodeproto.FrideNotLoggedIn(ev.Text) && t.Instance != "" {
		// An instance's work stays on it: the owner logs it in again.
		unlock()
		fix := frideInstanceLoginFix
		if threadBucket(t) != "" {
			fix = frideBucketLoginFix
		}
		notice := outboundmsg.FrideNotLoggedInNotice(t.ID, f.where(node, t.Instance), "", fix)
		if quiet && f.lastErr[t.ID] == notice {
			return fridePost{}, false
		}
		f.lastErr[t.ID] = notice
		f.sayLoginFailure(t, node, notice)
		return fridePost{}, false
	}
	if kind == nodeproto.FrideFailed && nodeproto.FrideNotLoggedIn(ev.Text) {
		// FrIDE there cannot think (#288): the work goes to another
		// FrIDE if one takes it, and stays here for a retry otherwise.
		// It keeps its branch, and a fresh ref: the same ref would get
		// back the failed thread from a node it was on before (#826).
		moved := t
		moved.State, moved.Node, moved.FrideThread, moved.FrideStatus, moved.TaskID = store.FrideQueued, "", 0, "", ""
		moved.Failovers++
		pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		placed, _ := f.place(pctx, &moved, node)
		cancel()
		unlock()
		to := ""
		if placed {
			t, to = moved, f.nodeName(moved.Node)
		}
		notice := outboundmsg.FrideNotLoggedInNotice(t.ID, f.nodeName(node), to, nodeproto.FrideLoginFix)
		if quiet && !placed && f.lastErr[t.ID] == notice {
			return fridePost{}, false
		}
		f.lastErr[t.ID] = notice
		f.sayLoginFailure(t, node, notice)
		return fridePost{}, false
	}
	unlock()
	news := outboundmsg.FrideNews{
		Thread: t.ID, Node: f.where(node, t.Instance), Kind: kind, Text: ev.Text,
		Task: t.TaskID, Branch: t.Branch, Rationale: orDefault(ev.RationalePath, t.Rationale),
		Question: item.Question, Options: item.Options, Details: item.Details,
	}
	if chat.IsScheduleChat(t.Chat) {
		f.toAgent(t, news)
		return fridePost{}, false
	}
	if quiet {
		switch kind {
		case nodeproto.FrideDone, nodeproto.FrideQuestion:
		case nodeproto.FrideFailed:
			if f.lastErr[t.ID] == ev.Text {
				return fridePost{}, false
			}
			f.lastErr[t.ID] = ev.Text
		default:
			// Progress and bookkeeping stay on the FrIDE page; a merge
			// does not, whatever FrIDE calls it.
			if outboundmsg.FrideBookkeeping(ev.Text) || !outboundmsg.FrideMerged(ev.Text) {
				return fridePost{}, false
			}
		}
	}
	return fridePost{t: t, node: node + "\x00" + t.Instance, kind: kind, news: news}, true
}

// agentThreadsBefore is when #300 shipped. From then on, a thread a
// scheduled agent starts reports to the agent's chat from its start, so
// only older threads may need adopting. A newer thread in a person's chat
// is that person's, even when it began while a run of an agent went on
// (#337).
var agentThreadsBefore = time.Date(2026, 10, 25, 19, 55, 29, 0, time.UTC)

// adoptAgentThreads gives the open threads a scheduled agent started
// before their news stayed with it (#300) to that agent's chat, so that
// their news follows the agent's routing (#306). A thread is the agent's
// when it began before cutoff, and while a run of it went on or with its
// message's first line in the agent's task, and that holds for no other
// agent of its brain. The relay passes agentThreadsBefore.
func (f *frideRuntime) adoptAgentThreads(cutoff time.Time) {
	threads, err := f.b.store.FrideThreads(f.ctx, "")
	if err != nil {
		log.Printf("fride: listing the threads scheduled agents may have started: %v", err)
		return
	}
	for _, t := range threads {
		if t.State == store.FrideClosed || chat.IsInternalChat(t.Chat) || !t.CreatedAt.Before(cutoff) {
			continue
		}
		br := f.b.brainMgr.Get(t.Brain)
		if br == nil {
			continue
		}
		var by []string
		for _, s := range br.Manifest().EffectiveSchedules() {
			if s.Command == nil && f.b.agents.startedFride(br, s, t) {
				by = append(by, s.Name)
			}
		}
		if len(by) != 1 {
			continue
		}
		to := chat.ScheduleChatPrefix + by[0]
		if err := f.b.store.SetFrideThreadChat(f.ctx, t.ID, to); err != nil {
			log.Printf("fride: giving FrIDE #%d to scheduled agent %s: %v", t.ID, by[0], err)
			continue
		}
		log.Printf("fride: FrIDE #%d, which scheduled agent %s of brain %s started, now reports to it, not to %s", t.ID, by[0], t.Brain, t.Chat)
	}
}

// toAgent hands news of a scheduled agent's thread to that agent: it is
// recorded in the agent's chat, and a question, or work done or failed,
// starts a run of the agent with it.
func (f *frideRuntime) toAgent(t store.FrideThread, n outboundmsg.FrideNews) {
	text := outboundmsg.FrideAgentNews(n, t.Message)
	if br := f.b.brainMgr.Get(t.Brain); br != nil {
		br.AppendEntry(history.Entry{From: "fride", Chat: t.Chat, Text: text, Type: history.Out, Via: "fride"})
	}
	switch n.Kind {
	case nodeproto.FrideQuestion, nodeproto.FrideDone, nodeproto.FrideFailed:
		f.b.agents.frideNews(t.Brain, strings.TrimPrefix(t.Chat, chat.ScheduleChatPrefix), text)
	}
}

// frideSentKey names a text node sent, as chat got it.
func frideSentKey(node, chat, kind, text string) string {
	return node + "\x00" + chat + "\x00" + kind + "\x00" + outboundmsg.FrideBodyKey(text)
}

// post sends the news relay let through: one text a node sent for
// several threads goes to each chat once, naming its threads, and not
// again within waits.frideRepeat.
func (f *frideRuntime) post(posts []fridePost) {
	now := time.Now()
	for k, at := range f.sent {
		if now.Sub(at) > f.b.waits.frideRepeat {
			delete(f.sent, k)
		}
	}
	var order []string
	groups := map[string][]fridePost{}
	for _, p := range posts {
		k := frideSentKey(p.node, p.t.Chat, p.kind, p.news.Text)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], p)
	}
	for _, k := range order {
		g := groups[k]
		if _, ok := f.sent[k]; ok {
			log.Printf("fride: news of FrIDE #%d from %s went to %s a moment ago; not sent again", g[0].t.ID, g[0].news.Node, g[0].t.Chat)
			continue
		}
		f.sent[k] = now
		if len(g) == 1 {
			f.tell(g[0].t, outboundmsg.FrideNewsMessage(g[0].news), frideHow(g[0].kind))
			continue
		}
		var ids []int64
		for _, p := range g {
			if !slices.Contains(ids, p.t.ID) {
				ids = append(ids, p.t.ID)
			}
		}
		f.tell(g[0].t, outboundmsg.FrideFanoutMessage(g[0].news.Node, g[0].kind, ids, g[0].news.Text), frideHow(g[0].kind))
	}
}

// frideNodes are the online nodes whose FrIDE may serve the core now and
// matches want (a node's id, name or one of its tags; "" for any) and has
// repos, in the registry's order.
func (f *frideRuntime) frideNodes(want string, repos []string) []nodes.View {
	return f.frideNodesSkipping(want, repos, "")
}

// frideNodesSkipping is frideNodes for work that leaves node skip: that
// node does not count as a place the work could go when the owner is
// asked about repos.
func (f *frideRuntime) frideNodesSkipping(want string, repos []string, skip string) []nodes.View {
	views, err := f.b.nodes.Views()
	if err != nil {
		log.Printf("fride: reading the node registry: %v", err)
	}
	var out []nodes.View
	for _, v := range views {
		fc := v.Effective.Fride
		if !v.Online || fc == nil {
			continue
		}
		if !wantedNode(v, want) {
			continue
		}
		if len(fc.Repos) > 0 && slices.ContainsFunc(repos, func(r string) bool { return !slices.Contains(fc.Repos, r) }) {
			continue
		}
		out = append(out, v)
	}
	// Never a node the node policy keeps coding in these repos off.
	out, _ = allowedForRepos(out, f.b.repoLimits(repos), repos)
	// Nor one the owner has not let the core hand these repos to.
	return f.b.repoApproved(repos, out, skip)
}

// noFrideNode says why no node can take work for want and repos.
func (f *frideRuntime) noFrideNode(want string, repos []string) string {
	why := "no online node offers FrIDE"
	if want != "" {
		why += fmt.Sprintf(" that is or is tagged %q", want)
	}
	if len(repos) > 0 {
		why += " with " + strings.Join(repos, ", ")
	}
	for _, l := range f.b.repoLimits(repos) {
		why += " that the node policy allows for coding: " + l.Text()
	}
	if note := f.b.repoApprovalNote(repos); note != "" {
		why += " (" + note + ")"
	}
	return why
}

// place hands thread t to the FrIDE of a node other than skip that may
// take it: one that matches, whose memory check says a stack may start,
// the first in fride.node_priority, then the one with the most memory
// free, and one whose Claude is not
// logged in only when no other takes it. It reports why none took it.
func (f *frideRuntime) place(ctx context.Context, t *store.FrideThread, skip string) (placed bool, why string) {
	cands := slices.DeleteFunc(f.frideNodesSkipping(t.WantNode, t.Repos, skip), func(v nodes.View) bool { return v.ID == skip })
	if len(cands) == 0 {
		return false, f.noFrideNode(t.WantNode, t.Repos)
	}
	return f.placeAmong(ctx, t, cands)
}

// placeAmong hands thread t to the FrIDE of one of cands, chosen as place
// says, and reports why none took it.
func (f *frideRuntime) placeAmong(ctx context.Context, t *store.FrideThread, cands []nodes.View) (placed bool, why string) {
	type fit struct {
		v   nodes.View
		mem nodeproto.FrideMem
	}
	var fits []fit
	var reasons []string
	for _, v := range cands {
		mem, err := f.b.nodes.FrideMem(ctx, v.ID)
		switch {
		case err != nil:
			reasons = append(reasons, v.Name+": "+err.Error())
		case !mem.CanStart:
			reasons = append(reasons, v.Name+": "+orDefault(mem.Reason, "FrIDE says no stack may start now"))
		default:
			fits = append(fits, fit{v, mem})
		}
	}
	prio := f.b.cfgs.Get().Fride.NodePriority
	slices.SortStableFunc(fits, func(a, b fit) int {
		switch al, bl := a.v.Effective.Fride.NotLoggedIn, b.v.Effective.Fride.NotLoggedIn; {
		case al != bl && bl:
			return -1
		case al != bl:
			return 1
		case rankOrder(frideRank(prio, a.v), frideRank(prio, b.v)) != 0:
			return rankOrder(frideRank(prio, a.v), frideRank(prio, b.v))
		case a.mem.HostFree > b.mem.HostFree:
			return -1
		case a.mem.HostFree < b.mem.HostFree:
			return 1
		}
		return 0
	})
	for _, c := range fits {
		th, err := f.b.nodes.FrideTask(ctx, c.v.ID, nodeproto.FrideTaskParams{Message: frideBrief(*t), Repos: t.Repos, Ref: frideRef(*t), Source: "fridolin"})
		if err != nil {
			reasons = append(reasons, c.v.Name+": "+err.Error())
			continue
		}
		t.Node, t.FrideThread, t.State, t.FrideStatus, t.TaskID = c.v.ID, th.ThreadID, store.FrideSent, th.Status, th.TaskID
		if err := f.b.store.SaveFrideThread(ctx, *t); err != nil {
			log.Printf("fride: recording where FrIDE #%d went: %v", t.ID, err)
		}
		why := "most room"
		if r := frideRank(prio, c.v); r > 0 {
			why = fmt.Sprintf("priority rank %d", r)
		}
		log.Printf("fride: FrIDE #%d went to %s (%s) as its thread %d (%s)", t.ID, c.v.Name, c.v.ID, th.ThreadID, why)
		return true, ""
	}
	return false, strings.Join(reasons, "; ")
}

// placeOnInstance hands thread t to its FrIDE instance, which it starts
// first when it does not run (medium, unless its config fixes the
// memory); auto is the queue's own try (frideInstances.ensure). It
// reports why it could not, and what a start did.
func (f *frideRuntime) placeOnInstance(ctx context.Context, t *store.FrideThread, by string, auto bool) (placed bool, why string, started frideStarted) {
	s, err := f.inst.ensure(ctx, t.Instance, "", by, fmt.Sprintf("FrIDE #%d", t.ID), auto)
	if err != nil {
		if f.b.locked() {
			return false, err.Error(), s
		}
		instance := t.Instance
		placed, cwhy := f.placeOnCompanion(ctx, t)
		if placed {
			f.say(*t, outboundmsg.FrideInstanceCompanionNotice(t.ID, instance, f.nodeName(t.Node), err.Error()))
			return true, "", frideStarted{}
		}
		if cwhy != "" {
			return false, err.Error() + "; " + cwhy, s
		}
		return false, err.Error(), s
	}
	if l, deny := manifest.Denying(f.b.repoLimits(t.Repos), s.NodeID, s.Node); deny {
		log.Printf("node policy: FrIDE #%d not handed to the instance %s on %s: coding in %s may run %s", t.ID, t.Instance, s.Node, strings.Join(t.Repos, ", "), l.Text())
		return false, fmt.Sprintf("the node policy lets coding in %s run %s, and the FrIDE instance %s runs on %s", strings.Join(t.Repos, ", "), l.Text(), t.Instance, s.Node), s
	}
	th, err := f.b.nodes.FrideTask(ctx, s.NodeID, nodeproto.FrideTaskParams{FrideOn: nodeproto.FrideOn{Instance: t.Instance}, Message: frideBrief(*t), Repos: t.Repos, Ref: frideRef(*t), Source: "fridolin"})
	if err != nil {
		return false, fmt.Sprintf("%s: %v", f.where(s.NodeID, t.Instance), err), s
	}
	t.Node, t.FrideThread, t.State, t.FrideStatus, t.TaskID = s.NodeID, th.ThreadID, store.FrideSent, th.Status, th.TaskID
	if err := f.b.store.SaveFrideThread(ctx, *t); err != nil {
		log.Printf("fride: recording where FrIDE #%d went: %v", t.ID, err)
	}
	f.inst.touch(t.Instance)
	log.Printf("fride: FrIDE #%d went to the FrIDE instance %s on %s (%s) as its thread %d", t.ID, t.Instance, s.Node, s.NodeID, th.ThreadID)
	return true, "", s
}

// placeOnCompanion hands thread t, work for its FrIDE instance that no
// instance host can take, to the own FrIDE of a node the instance's
// companion_nodes lists (docs/NODES.md, "Instance work on a node's own
// FrIDE"): online, with the work's repositories (else all of the
// instance's), allowed by the node policy and the repository approvals,
// chosen as place chooses. Placed, t is a plain node thread from then on
// (Instance ""). It reports why none took it: "" when the instance lists
// no such node and no node's own FrIDE has its repositories.
func (f *frideRuntime) placeOnCompanion(ctx context.Context, t *store.FrideThread) (placed bool, why string) {
	ic := f.inst.configured()[t.Instance]
	repos := t.Repos
	if len(repos) == 0 {
		repos = instanceRepoNames(ic)
	}
	var cands, others []nodes.View
	for _, v := range f.frideNodes("", repos) {
		if nodeListed(ic.CompanionNodes, v) {
			cands = append(cands, v)
		} else {
			others = append(others, v)
		}
	}
	if len(cands) == 0 {
		if len(ic.CompanionNodes) > 0 {
			return false, fmt.Sprintf("nor can the own FrIDE of its companion_nodes (%s): %s", strings.Join(ic.CompanionNodes, ", "), f.noFrideNode("", repos))
		}
		if len(others) > 0 {
			names := make([]string, len(others))
			for k, v := range others {
				names[k] = v.Name
			}
			return false, fmt.Sprintf("the own FrIDE of %s has its repositories; listing it in the instance's companion_nodes would let it take such work, without a sandbox", strings.Join(names, ", "))
		}
		return false, ""
	}
	instance, repos0 := t.Instance, t.Repos
	// Recorded before FrIDE gets it, so that its first news finds the thread.
	if err := f.b.store.SetFrideThreadInstance(ctx, t.ID, "", repos); err != nil {
		return false, "recording the move to a node's own FrIDE: " + err.Error()
	}
	t.Instance, t.Repos = "", repos
	placed, why = f.placeAmong(ctx, t, cands)
	if !placed {
		t.Instance, t.Repos = instance, repos0
		if err := f.b.store.SetFrideThreadInstance(context.WithoutCancel(ctx), t.ID, instance, repos0); err != nil {
			log.Printf("fride: FrIDE #%d is recorded off its instance %s, which no node's own FrIDE took: %v", t.ID, instance, err)
		}
		return false, "nor can the own FrIDE of its companion_nodes: " + why
	}
	log.Printf("fride: FrIDE #%d, work for the FrIDE instance %s, which no instance host can take, runs in the own FrIDE of %s (companion_nodes; no sandbox)", t.ID, instance, f.nodeName(t.Node))
	f.b.audit.Append(audit.Entry{Kind: audit.FrideInstance, By: "core", ID: instance, Detail: fmt.Sprintf("FrIDE #%d runs in the own FrIDE of %s (%s) [companion]: no instance host could take it", t.ID, f.nodeName(t.Node), t.Node), Outcome: "ok"})
	return true, ""
}

// instanceNotice is what the chat of thread t hears of a start its work
// made: that the instance got less memory than it asked for.
func (f *frideRuntime) instanceNotice(t store.FrideThread, s frideStarted) {
	if s.less() {
		f.say(t, outboundmsg.FrideInstanceSmallerNotice(s.Name, s.Node, s.MemoryMB, s.Wanted))
	}
}

// addRepo adds a repository to the FrIDE of a node that matches a.Node:
// the first, in the registry's order, unless one has it already. With
// a.Instance, to that FrIDE instance, which it starts first when it does
// not run.
func (f *frideRuntime) addRepo(ctx context.Context, a repoAddArgs) (string, error) {
	if a.Instance != "" {
		return f.addRepoOn(ctx, a)
	}
	// The node need not have the repository yet: the policy alone limits.
	cands, _ := allowedForRepos(f.frideNodes(a.Node, nil), f.b.repoLimits([]string{a.Name}), []string{a.Name})
	if len(cands) == 0 {
		return "", errors.New(f.noFrideNode(a.Node, []string{a.Name}))
	}
	for _, v := range cands {
		if slices.Contains(v.Effective.Fride.Repos, a.Name) {
			return fmt.Sprintf("FrIDE on %s has %s already: fride_task can work in it.", v.Name, a.Name), nil
		}
	}
	// Only a clone hands a repository over; a new one is made on the node.
	if a.URL != "" {
		cands = f.b.repoApproved([]string{a.Name}, cands)
	}
	if len(cands) == 0 {
		return "", errors.New(f.noFrideNode(a.Node, []string{a.Name}))
	}
	v := cands[0]
	p := nodeproto.FrideRepoParams{Name: a.Name, URL: a.URL}
	var repo nodeproto.FrideRepo
	var err error
	if a.URL != "" {
		repo, err = f.b.nodes.FrideRepoClone(ctx, v.ID, p)
	} else {
		p.GitHub = a.GitHub == nil || *a.GitHub
		p.Public = a.Private != nil && !*a.Private
		repo, err = f.b.nodes.FrideRepoNew(ctx, v.ID, p)
	}
	if err != nil {
		return "", fmt.Errorf("adding %s to FrIDE on %s: %w", a.Name, v.Name, err)
	}
	log.Printf("fride: added the repository %s to FrIDE on %s (%s) at %s", a.Name, v.Name, v.ID, repo.Path)
	return repoAddedText(a, repo, v.Name), nil
}

// addRepoOn is addRepo for a FrIDE instance.
func (f *frideRuntime) addRepoOn(ctx context.Context, a repoAddArgs) (string, error) {
	s, err := f.inst.ensure(ctx, a.Instance, "", "core brain", "fride_repo_add "+a.Name, false)
	if err != nil {
		return "", err
	}
	where := f.where(s.NodeID, a.Instance)
	if v, ok := f.b.nodeView(s.NodeID); ok && a.URL != "" && len(f.b.repoApproved([]string{a.Name}, []nodes.View{v})) == 0 {
		return "", fmt.Errorf("%s is not sent to %s: %s", a.Name, where, f.b.repoApprovalNote([]string{a.Name}))
	}
	p := nodeproto.FrideRepoParams{FrideOn: nodeproto.FrideOn{Instance: a.Instance}, Name: a.Name, URL: a.URL}
	var repo nodeproto.FrideRepo
	if a.URL != "" {
		repo, err = f.b.nodes.FrideRepoClone(ctx, s.NodeID, p)
	} else {
		p.GitHub = a.GitHub == nil || *a.GitHub
		p.Public = a.Private != nil && !*a.Private
		repo, err = f.b.nodes.FrideRepoNew(ctx, s.NodeID, p)
	}
	if err != nil {
		return "", fmt.Errorf("adding %s to FrIDE on %s: %w", a.Name, where, err)
	}
	f.inst.touch(a.Instance)
	log.Printf("fride: added the repository %s to the FrIDE instance %s on %s at %s", a.Name, a.Instance, s.Node, repo.Path)
	return repoAddedText(a, repo, where), nil
}

// repoAddedText says what adding a repository to FrIDE on where did.
func repoAddedText(a repoAddArgs, repo nodeproto.FrideRepo, where string) string {
	var sb strings.Builder
	if a.URL != "" {
		fmt.Fprintf(&sb, "Cloned %s into %s on %s.", a.URL, repo.Path, where)
	} else {
		fmt.Fprintf(&sb, "Made the repository %s in %s on %s, with an initial commit.", a.Name, repo.Path, where)
		if repo.GitHubURL != "" {
			fmt.Fprintf(&sb, " On GitHub: %s.", repo.GitHubURL)
		}
	}
	if repo.Warning != "" {
		sb.WriteString(" " + repo.Warning + ".")
	}
	switch {
	case repo.Rescanned && slices.Contains(repo.Repos, a.Name):
		fmt.Fprintf(&sb, " FrIDE knows it now: fride_task can work in %s.", a.Name)
	case repo.Rescanned:
		fmt.Fprintf(&sb, " FrIDE read its folders again but does not list %s.", a.Name)
	default:
		sb.WriteString(" FrIDE could not be asked to read its folders again; it knows the repository after its next re-check or restart.")
	}
	return sb.String()
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// retryQueued offers waiting work to the nodes again, and tells each chat
// whose work found one.
func (f *frideRuntime) retryQueued() {
	queued, err := f.b.store.FrideThreads(f.ctx, store.FrideQueued)
	if err != nil {
		log.Printf("fride: reading the waiting work: %v", err)
		return
	}
	for _, q := range queued {
		if f.ctx.Err() != nil {
			return
		}
		unlock := f.lock(q.ID)
		t, err := f.b.store.GetFrideThread(f.ctx, q.ID)
		if err != nil || t.State != store.FrideQueued {
			unlock()
			continue
		}
		if threadBucket(t) != "" {
			// FrIDE wakes it first, which the first time makes its machine.
			ctx, cancel := context.WithTimeout(f.ctx, 20*time.Minute)
			placed, _ := f.placeInBucket(ctx, &t, true)
			cancel()
			unlock()
			if placed {
				f.say(t, outboundmsg.FridePlacedNotice(t.ID, f.where(t.Node, t.Instance)))
			}
			continue
		}
		if t.Instance != "" {
			// A start may make its sandbox and clone its repositories.
			ctx, cancel := context.WithTimeout(f.ctx, 25*time.Minute)
			placed, _, s := f.placeOnInstance(ctx, &t, frideByQueue, true)
			cancel()
			unlock()
			// Placed on a node's own FrIDE (Instance ""), its chat was told.
			if placed && t.Instance != "" {
				f.instanceNotice(t, s)
				f.say(t, outboundmsg.FridePlacedNotice(t.ID, f.where(t.Node, t.Instance)))
			}
			continue
		}
		ctx, cancel := context.WithTimeout(f.ctx, 2*time.Minute)
		placed, _ := f.place(ctx, &t, "")
		cancel()
		unlock()
		if placed {
			f.say(t, outboundmsg.FridePlacedNotice(t.ID, f.nodeName(t.Node)))
		}
	}
}

// newWork records work the core brain hands to FrIDE for chat and tries to
// place it at once: on instance when it names one (started first when it
// does not run), in a bucket when that is what instance names ("@work"),
// else on a node's own FrIDE. A thread nothing can take waits, and its chat
// is told.
func (f *frideRuntime) newWork(ctx context.Context, chat, brain, message string, repos []string, want, instance string) (store.FrideThread, bool, string, frideStarted, error) {
	bucket, inBucket := nodeproto.FrideBucketOf(instance)
	if inBucket {
		if _, err := f.bucketHost(want, bucket); err != nil {
			return store.FrideThread{}, false, "", frideStarted{}, err
		}
	} else if instance != "" {
		if _, ok := f.inst.configured()[instance]; !ok {
			return store.FrideThread{}, false, "", frideStarted{}, f.inst.errUnknown(instance)
		}
	}
	f.start()
	t := store.FrideThread{Chat: chat, Brain: brain, Message: message, Repos: repos, WantNode: want, Instance: instance, State: store.FrideQueued}
	// The row's lock is taken before anyone can see the row: a start's
	// declare kicks the queue, which would place the new queued thread
	// itself and make this call place it a second time.
	f.mu.Lock()
	id, err := f.b.store.AddFrideThread(ctx, t)
	if err != nil {
		f.mu.Unlock()
		return t, false, "", frideStarted{}, err
	}
	t.ID = id
	l := &sync.Mutex{}
	l.Lock()
	f.locks[id] = l
	f.mu.Unlock()
	unlock := l.Unlock
	var placed bool
	var why string
	var s frideStarted
	switch {
	case inBucket:
		placed, why = f.placeInBucket(ctx, &t, false)
	case instance != "":
		placed, why, s = f.placeOnInstance(ctx, &t, "core brain", false)
	default:
		placed, why = f.place(ctx, &t, "")
	}
	unlock()
	switch {
	case !placed && inBucket:
		f.say(t, outboundmsg.FrideBucketQueuedNotice(t.ID, bucket, why))
	case !placed && instance != "":
		f.say(t, outboundmsg.FrideInstanceQueuedNotice(t.ID, instance, why))
	case !placed:
		f.say(t, outboundmsg.FrideQueuedNotice(t.ID, why))
	default:
		f.instanceNotice(t, s)
	}
	return t, placed, why, s, nil
}

// thread reads thread id for a tool or a command.
func (f *frideRuntime) thread(ctx context.Context, id int64) (store.FrideThread, error) {
	t, err := f.b.store.GetFrideThread(ctx, id)
	if errors.Is(err, store.ErrNoFrideThread) {
		return t, fmt.Errorf("there is no FrIDE #%d", id)
	}
	return t, err
}

// unreachableOn reports why instance's FrIDE on node id cannot serve now
// ("" for the node's own FrIDE), "" when it can.
func (f *frideRuntime) unreachableOn(id, instance string) string {
	if instance == "" {
		return f.unreachable(id)
	}
	if b, ok := nodeproto.FrideBucketOf(instance); ok {
		if why := f.unreachable(id); why != "" {
			return why
		}
		return f.bucketClosed(id, b)
	}
	n, err := f.b.nodes.Registry().Get(id)
	switch {
	case err != nil:
		return fmt.Sprintf("node %s is not in the registry", id)
	case !f.b.nodes.Online(id):
		return n.Name + " is offline"
	case n.Effective().FrideHost == nil:
		return n.Name + " does not offer FrIDE instances now, or they are not approved there"
	}
	in := n.Effective().FrideHost.Instance(instance)
	switch {
	case in == nil:
		return fmt.Sprintf("%s has no FrIDE instance %s", n.Name, instance)
	case in.State != nodeproto.FrideInstanceRunning:
		return fmt.Sprintf("the FrIDE instance %s on %s is %s", instance, n.Name, in.State)
	}
	return ""
}

// unreachable reports why node id's own FrIDE cannot serve now, "" when
// it can.
func (f *frideRuntime) unreachable(id string) string {
	n, err := f.b.nodes.Registry().Get(id)
	switch {
	case err != nil:
		return fmt.Sprintf("node %s is not in the registry", id)
	case !f.b.nodes.Online(id):
		return n.Name + " is offline"
	case n.Effective().Fride == nil:
		return "FrIDE on " + n.Name + " does not answer, or is not approved there"
	}
	return ""
}

// status is FrIDE's word on thread t, with what fridolin knows of it.
func (f *frideRuntime) status(ctx context.Context, t store.FrideThread) map[string]any {
	out := map[string]any{"thread": t.ID, "state": t.State, "message": t.Message, "chat": t.Chat}
	if t.Node != "" {
		out["node"] = f.nodeName(t.Node)
	}
	instance, bucket := splitInstance(t.Instance)
	for k, v := range map[string]string{"task": t.TaskID, "branch": t.Branch, "fride_status": t.FrideStatus, "archive": t.Archive, "wants_node": t.WantNode, "instance": instance, "bucket": bucket} {
		if v != "" {
			out[k] = v
		}
	}
	if t.State == store.FrideQueued || t.State == store.FrideClosed || t.Node == "" {
		return out
	}
	if why := f.unreachableOn(t.Node, t.Instance); why != "" {
		out["live"] = "not available: " + why
		return out
	}
	if t.FrideThread == 0 {
		if t.TaskID != "" {
			if task, err := f.b.nodes.FrideTaskInfoOn(ctx, t.Node, t.Instance, t.TaskID); err == nil {
				out["fride_task"] = task
			} else {
				out["live"] = "not available: " + err.Error()
			}
		}
		return out
	}
	st, err := f.b.nodes.FrideStatusOn(ctx, t.Node, t.Instance, t.FrideThread)
	if bucketAsleep(err) {
		out["live"] = "the bucket sleeps, so nothing works in it now; this is what it said last (a reply wakes it)"
		if news, err := f.b.store.FrideNews(ctx, t.ID); err == nil && len(news) > 0 {
			out["last_news"] = news[len(news)-1].Text
		}
		return out
	}
	if err != nil {
		out["live"] = "not available: " + err.Error()
		return out
	}
	if len(st.Thread.Messages) > 12 {
		st.Thread.Messages = st.Thread.Messages[len(st.Thread.Messages)-12:]
	}
	out["fride_thread"] = st.Thread
	if st.Task != nil {
		out["fride_task"] = st.Task
	}
	unlock := f.lock(t.ID)
	if cur, err := f.b.store.GetFrideThread(ctx, t.ID); err == nil && cur.Node == t.Node && cur.Instance == t.Instance && cur.FrideThread == t.FrideThread {
		cur.FrideStatus = st.Thread.Status
		if st.Thread.TaskID != "" {
			cur.TaskID = st.Thread.TaskID
		}
		if st.Task != nil && st.Task.Branch != "" {
			cur.Branch = st.Task.Branch
		}
		_ = f.b.store.SaveFrideThread(ctx, cur)
	}
	unlock()
	return out
}

// reply passes text to thread id's FrIDE thread. Work that moved has no
// thread on its node yet: the reply starts one there, naming the task.
func (f *frideRuntime) reply(ctx context.Context, id int64, text string) (string, error) {
	unlock := f.lock(id)
	defer unlock()
	t, err := f.thread(ctx, id)
	if err != nil {
		return "", err
	}
	switch {
	case t.State == store.FrideQueued:
		return "", fmt.Errorf("FrIDE #%d still waits for a node; nothing has read it yet", id)
	case t.State == store.FrideClosed:
		return "", fmt.Errorf("FrIDE #%d is closed", id)
	}
	if why := f.reachable(ctx, t); why != "" {
		return "", errors.New(why)
	}
	name := f.where(t.Node, t.Instance)
	f.inst.touch(t.Instance)
	if t.FrideThread == 0 {
		msg := fmt.Sprintf("%s\n\n(This continues task %s, which was moved here.)\n\n%s", text, t.TaskID, frideCommitRule)
		th, err := f.b.nodes.FrideTask(ctx, t.Node, nodeproto.FrideTaskParams{FrideOn: nodeproto.FrideOn{Instance: t.Instance}, Message: msg, Ref: fmt.Sprintf("fridolin-%d-%d", t.ID, time.Now().UnixNano()), Source: "fridolin"})
		if err != nil {
			return "", err
		}
		t.FrideThread, t.FrideStatus = th.ThreadID, th.Status
		if err := f.b.store.SaveFrideThread(ctx, t); err != nil {
			return "", err
		}
		return fmt.Sprintf("Passed on to FrIDE on %s, as a new thread there for task %s (it was moved).", name, t.TaskID), nil
	}
	th, err := f.b.nodes.FrideReplyOn(ctx, t.Node, t.Instance, t.FrideThread, text)
	if err != nil {
		return "", err
	}
	t.FrideStatus = th.Status
	_ = f.b.store.SaveFrideThread(ctx, t)
	return fmt.Sprintf("Passed on to FrIDE #%d on %s (FrIDE's status: %s).", id, name, orDefault(th.Status, "unknown")), nil
}

// reachable says why the FrIDE of thread t's work cannot serve now, ""
// when it can. Its FrIDE instance is started again where the work is
// when it stopped (forced, or its node restarted): what the start
// answered counts, before the node's declaration says it runs.
func (f *frideRuntime) reachable(ctx context.Context, t store.FrideThread) string {
	if t.Instance == "" || threadBucket(t) != "" {
		return f.unreachableOn(t.Node, t.Instance)
	}
	s, err := f.inst.ensure(ctx, t.Instance, "", "core brain", fmt.Sprintf("FrIDE #%d", t.ID), false)
	switch {
	case err != nil:
		return err.Error()
	case s.NodeID != t.Node && f.unreachableOn(t.Node, t.Instance) != "":
		// Two copies can run (#851): one that holds the task serves it.
		return fmt.Sprintf("the FrIDE instance %s runs on %s, but the work of FrIDE #%d is on %s", t.Instance, s.Node, t.ID, f.nodeName(t.Node))
	}
	return ""
}

// vaultWorkspaces is the vault's workspaces folder, made when missing.
func (f *frideRuntime) vaultWorkspaces(sub ...string) (string, error) {
	return config.EnsureDir(filepath.Join(append([]string{f.b.cfgs.Boot().Layout().VaultWorkspaces()}, sub...)...))
}

// fetch exports task from node into the vault folder dir as name, through a
// temporary file, and checks it is a whole gzip'd tar. It returns the
// path and the size.
func (f *frideRuntime) fetch(ctx context.Context, node, instance, task string, stop bool, dir, name string) (string, int64, error) {
	tmp, err := os.CreateTemp(dir, "."+name+".*.tmp")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	n, _, err := f.b.nodes.FrideExport(ctx, node, nodeproto.FrideExportParams{FrideOn: nodeproto.FrideOn{Instance: instance}, TaskID: task, Stop: stop}, tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, fmt.Errorf("exporting %s: %w", task, err)
	}
	if err := verifyBundle(tmp.Name()); err != nil {
		return "", 0, fmt.Errorf("the export of %s does not read: %w", task, err)
	}
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err == nil {
		path = filepath.Join(dir, strings.TrimSuffix(name, bundleSuffix(name))+"-"+time.Now().UTC().Format("20060102T150405Z")+bundleSuffix(name))
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", 0, err
	}
	return path, n, nil
}

func bundleSuffix(name string) string {
	for _, s := range []string{".fride.tar.gz", ".bundle"} {
		if strings.HasSuffix(name, s) {
			return s
		}
	}
	return filepath.Ext(name)
}

// verifyBundle checks that path is a gzip'd tar that reads to its end, as
// FrIDE's export is: a cut-off download is not.
func verifyBundle(path string) error {
	fh, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	if st, err := fh.Stat(); err != nil || st.Size() == 0 {
		return errors.New("it is empty")
	}
	gz, err := gzip.NewReader(fh)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	entries := 0
	for {
		_, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return err
		}
		entries++
	}
	if entries == 0 {
		return errors.New("it holds no files")
	}
	return gz.Close()
}

// vaultRel is path as the vault names it, as the chat is told.
func (f *frideRuntime) vaultRel(path string) string {
	if f.b.vault != nil {
		// The vault's own path (vault/workspaces/...), which vault_get,
		// fridolin vault get and the Vault page take.
		if rel, ok := f.b.vault.currentLayout().rel(path); ok && rel != "" {
			return rel
		}
	}
	if rel, err := filepath.Rel(f.b.cfgs.Boot().Layout().Vault(), path); err == nil {
		return filepath.ToSlash(rel)
	}
	return path
}

// move moves thread id's task to node want: exported with its agents
// stopped from the node it is on into the vault (workspaces/moves/), imported
// on the target, removed from the source. It returns what the chat is
// told.
func (f *frideRuntime) move(ctx context.Context, id int64, want string) (string, error) {
	release, err := f.claim(id, "it is being moved")
	if err != nil {
		return "", err
	}
	defer release()
	unlock := f.lock(id)
	t, err := f.thread(ctx, id)
	unlock()
	if err != nil {
		return "", err
	}
	if b := threadBucket(t); b != "" {
		return "", fmt.Errorf("FrIDE #%d is work in the bucket %s, and stays there: a bucket's work does not move to another machine", id, b)
	}
	if t.State == store.FrideSent && t.Node != "" {
		if _, stuck := f.stranded(t); stuck {
			// Its node cannot hand it over (offline, or unable to run its
			// instance): it resumes from its pushed branch (an instance's
			// work on its instance elsewhere).
			if t.Instance == "" && len(f.frideNodes(want, t.Repos)) == 0 {
				return "", errors.New(f.noFrideNode(want, t.Repos))
			}
			text, err := f.failoverThread(ctx, id, want, "core brain")
			if text == "" && err == nil {
				err = fmt.Errorf("FrIDE #%d changed while it was being moved; try again", id)
			}
			return text, err
		}
	}
	if t.Instance != "" {
		return "", fmt.Errorf("FrIDE #%d is work of the FrIDE instance %s, and stays on it: an instance's work does not move to another node or instance", id, t.Instance)
	}
	if t.State != store.FrideSent {
		return "", fmt.Errorf("FrIDE #%d is %s; only work FrIDE has can move", id, t.State)
	}
	if t.TaskID == "" {
		st := f.status(ctx, t)
		if task, ok := st["task"].(string); ok {
			t.TaskID = task
		}
		if t, err = f.thread(ctx, id); err != nil {
			return "", err
		}
		if t.TaskID == "" {
			return "", fmt.Errorf("FrIDE has not started a task for #%d yet, so there is nothing to move", id)
		}
	}
	targets := f.frideNodes(want, nil)
	// The work's repositories limit where it may move to, but need not be
	// on the target already: the move brings them.
	targets, _ = allowedForRepos(targets, f.b.repoLimits(t.Repos), t.Repos)
	if len(targets) == 0 {
		return "", errors.New(f.noFrideNode(want, t.Repos))
	}
	// Its own node is no target, but another with the same tag is (#831).
	others := slices.DeleteFunc(slices.Clone(targets), func(v nodes.View) bool { return v.ID == t.Node })
	if len(others) == 0 {
		return "", fmt.Errorf("FrIDE #%d is on %s already", id, targets[0].Name)
	}
	// A node the owner has not let the core hand these repos to is none.
	if others = f.b.repoApproved(t.Repos, others); len(others) == 0 {
		return "", errors.New(f.noFrideNode(want, t.Repos))
	}
	target := others[0]
	if why := f.unreachable(t.Node); why != "" {
		return "", fmt.Errorf("its node cannot hand it over: %s", why)
	}
	from := f.nodeName(t.Node)
	info, err := f.b.nodes.FrideTaskInfo(ctx, t.Node, t.TaskID)
	if err != nil {
		return "", fmt.Errorf("reading task %s on %s: %w", t.TaskID, from, err)
	}
	dir, err := f.vaultWorkspaces("moves")
	if err != nil {
		return "", err
	}
	path, size, err := f.fetch(ctx, t.Node, "", t.TaskID, true, dir, t.TaskID+".bundle")
	if err != nil {
		return "", err
	}
	f.b.vault.track(ctx, path)
	log.Printf("fride: FrIDE #%d: task %s from %s is in the vault as %s (%d bytes)", id, t.TaskID, from, f.vaultRel(path), size)
	imported, err := f.importTo(ctx, target.ID, path, t.TaskID, info.AgentRunning)
	if err != nil {
		return "", fmt.Errorf("importing on %s: %w (the task stays on %s; its bundle is in the vault as %s)", target.Name, err, from, f.vaultRel(path))
	}
	if err := f.b.nodes.FrideDelete(ctx, t.Node, t.TaskID, true); err != nil {
		log.Printf("fride: FrIDE #%d moved, but removing task %s from %s failed: %v", id, t.TaskID, from, err)
	}
	unlock = f.lock(id)
	defer unlock()
	if t, err = f.thread(ctx, id); err != nil {
		return "", err
	}
	t.Node, t.FrideThread, t.TaskID, t.FrideStatus = target.ID, 0, imported.TaskID, imported.Status
	if imported.Branch != "" {
		t.Branch = imported.Branch
	}
	if err := f.b.store.SaveFrideThread(ctx, t); err != nil {
		return "", err
	}
	return outboundmsg.FrideMovedNotice(id, from, target.Name, imported.TaskID), nil
}

// importTo imports the bundle at path on node, under task's own id, or
// task-moved when that id is taken there.
func (f *frideRuntime) importTo(ctx context.Context, node, path, task string, startAgent bool) (nodeproto.FrideTask, error) {
	try := func(as string) (nodeproto.FrideTask, error) {
		fh, err := os.Open(path)
		if err != nil {
			return nodeproto.FrideTask{}, err
		}
		defer fh.Close()
		return f.b.nodes.FrideImport(ctx, node, fh, as, startAgent)
	}
	out, err := try("")
	if pe, ok := errors.AsType[*nodeproto.Error](err); ok && strings.Contains(pe.Message, "409") {
		out, err = try(task + "-moved")
	}
	return out, err
}

// drop closes thread id, sent to FrIDE but never a task there (it
// failed, or still waits in FrIDE's queue), here only: news of it still
// reaches its chat.
func (f *frideRuntime) drop(ctx context.Context, id int64, t store.FrideThread) (string, error) {
	unlock := f.lock(id)
	defer unlock()
	cur, err := f.thread(ctx, id)
	if err != nil {
		return "", err
	}
	cur.State = store.FrideClosed
	if err := f.b.store.SaveFrideThread(ctx, cur); err != nil {
		return "", err
	}
	where := f.where(t.Node, t.Instance)
	switch t.FrideStatus {
	case "queued":
		return fmt.Sprintf("FrIDE #%d never became a task in FrIDE on %s, where it still waits in the queue: closed here. Should FrIDE start it after all, its news still comes here.", id, where), nil
	case "failed":
		return fmt.Sprintf("FrIDE #%d never became a task in FrIDE on %s, where it failed: closed here, with nothing to archive.", id, where), nil
	}
	return fmt.Sprintf("FrIDE #%d never became a task in FrIDE on %s, which answered it without one (%s): closed here, with nothing to archive.", id, where, t.FrideStatus), nil
}

// droppable reports whether a thread FrIDE made no task of, in FrIDE's
// status, closes on the core alone: it failed, waits in FrIDE's queue,
// or FrIDE answered or finished it without a task (it cancelled it, say).
// One whose FrIDE still asks (needs_reply) or works does not.
func droppable(status string) bool {
	switch status {
	case "failed", "queued", "answered", "done", "cancelled":
		return true
	}
	return false
}

// taskGone reports whether err is FrIDE saying the task is not there:
// its 404 for a task, `no task "…"`. A node's own not-found, such as an
// instance that is not on it, says nothing about the task, and keeps the
// thread.
func taskGone(err error) bool {
	var pe *nodeproto.Error
	return errors.As(err, &pe) && pe.Code == nodeproto.CodeNotFound && strings.HasPrefix(pe.Message, "no task ")
}

// reapGone closes open thread t when FrIDE says its task is gone, and
// reports whether it did. An unreachable node or any other answer keeps it.
func (f *frideRuntime) reapGone(ctx context.Context, t store.FrideThread) bool {
	if !f.isGone(ctx, t) {
		return false
	}
	_, err := f.closeGone(ctx, t.ID, f.where(t.Node, t.Instance))
	return err == nil
}

// isGone reports whether FrIDE says open thread t's task is gone.
func (f *frideRuntime) isGone(ctx context.Context, t store.FrideThread) bool {
	if t.TaskID == "" || t.Node == "" {
		return false
	}
	_, err := f.b.nodes.FrideTaskInfoOn(ctx, t.Node, t.Instance, t.TaskID)
	return taskGone(err)
}

// close closes thread id's task in FrIDE, archives its workspace into the
// vault (workspaces/<task>.fride.tar.gz), which keeps it cold, and removes
// the workspace from the node once the archive reads whole. A bucket's work
// is not archived here (bucketGone). Work still waiting for a node is only
// dropped.
func (f *frideRuntime) close(ctx context.Context, id int64) (string, error) {
	release, err := f.claim(id, "it is being closed")
	if err != nil {
		return "", err
	}
	defer release()
	unlock := f.lock(id)
	t, err := f.thread(ctx, id)
	if err == nil && t.State == store.FrideQueued {
		t.State = store.FrideClosed
		err = f.b.store.SaveFrideThread(ctx, t)
		unlock()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("FrIDE #%d no longer waits for a node: dropped.", id), nil
	}
	unlock()
	if err != nil {
		return "", err
	}
	if t.State == store.FrideClosed {
		return fmt.Sprintf("FrIDE #%d is closed already; its archive is %s.", id, orDefault(t.Archive, "not in the vault")), nil
	}
	if t.TaskID == "" && droppable(t.FrideStatus) {
		// It never became a task there (FrIDE could not think, say):
		// nothing to archive, and it no longer keeps its instance where
		// it is, which need not be reachable for that.
		return f.drop(ctx, id, t)
	}
	if s, stuck := f.stranded(t); stuck {
		// Its node cannot close it now (offline, or unable to run its
		// instance): closed here, and there once it can (failover's
		// orphans).
		return f.detach(ctx, t, s)
	}
	if why := f.reachable(ctx, t); why != "" {
		return "", errors.New(why)
	}
	f.inst.touch(t.Instance)
	if t.TaskID == "" {
		f.status(ctx, t)
		if t, err = f.thread(ctx, id); err != nil {
			return "", err
		}
		if t.TaskID == "" {
			return "", fmt.Errorf("FrIDE has not started a task for #%d, so there is nothing to close; it may still be asking (fride_status)", id)
		}
	}
	name := f.where(t.Node, t.Instance)
	closed, err := f.b.nodes.FrideCloseOn(ctx, t.Node, t.Instance, t.TaskID)
	if taskGone(err) {
		// reachable made sure that FrIDE runs there, so it is the task
		// that is gone: closed with another thread of it, or removed.
		return f.closeGone(ctx, id, name)
	}
	if err != nil {
		return "", fmt.Errorf("closing task %s on %s: %w", t.TaskID, name, err)
	}
	// Recorded now: FrIDE's done comes at its next look at the task,
	// which may be after the workspace, and the document in it, is gone.
	unlock = f.lock(id)
	if cur, err := f.thread(ctx, id); err == nil {
		cur.Rationale = closed.RationalePath
		if closed.Branch != "" {
			cur.Branch = closed.Branch
		}
		_ = f.b.store.SaveFrideThread(ctx, cur)
	}
	unlock()
	var archive, became string
	if threadBucket(t) != "" {
		if became, err = f.bucketGone(ctx, t.Node, t.Instance, t.TaskID); err != nil {
			log.Printf("fride: FrIDE #%d: removing task %s from %s: %v", id, t.TaskID, name, err)
		}
	} else {
		dir, err := f.vaultWorkspaces()
		if err != nil {
			return "", err
		}
		path, size, err := f.fetch(ctx, t.Node, t.Instance, t.TaskID, false, dir, t.TaskID+".fride.tar.gz")
		if err != nil {
			return "", fmt.Errorf("task %s is closed on %s, but its workspace stays there: %w", t.TaskID, name, err)
		}
		// Into the vault now: uploaded to the cold tier, where the policy
		// (archived-workspace) lets it go cold at once.
		f.b.vault.track(ctx, path)
		archive = f.vaultRel(path)
		removed := fmt.Sprintf("and removed from %s", name)
		if err := f.b.nodes.FrideDeleteOn(ctx, t.Node, t.Instance, t.TaskID, true); err != nil {
			log.Printf("fride: FrIDE #%d: removing task %s from %s: %v", id, t.TaskID, name, err)
			removed = fmt.Sprintf("but removing it from %s failed (%v)", name, err)
		}
		became = fmt.Sprintf("Its workspace is archived in the vault as %s (%d bytes), %s.", archive, size, removed)
	}
	unlock = f.lock(id)
	defer unlock()
	if cur, err := f.thread(ctx, id); err == nil {
		t = cur
	}
	t.State, t.Archive, t.FrideStatus = store.FrideClosed, archive, closed.Status
	if closed.Branch != "" {
		t.Branch = closed.Branch
	}
	if err := f.b.store.SaveFrideThread(ctx, t); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Closed task %s on %s", t.TaskID, name)
	if t.Branch != "" {
		fmt.Fprintf(&b, " (branch %s)", t.Branch)
	}
	b.WriteString(".")
	if closed.RationalePath != "" {
		fmt.Fprintf(&b, " Rationale: %s.", closed.RationalePath)
	}
	b.WriteString(" " + became)
	return b.String(), nil
}

// closeGone closes thread id, whose task is no longer in the FrIDE on its
// node (name), so nothing is left to close or archive there. FrIDE puts a
// follow-up that belongs to a task into that task, so two threads may have
// one: the first close archives it and removes it, and the other then
// shares that thread's archive. A task removed some other way has none.
func (f *frideRuntime) closeGone(ctx context.Context, id int64, name string) (string, error) {
	unlock := f.lock(id)
	defer unlock()
	t, err := f.thread(ctx, id)
	if err != nil {
		return "", err
	}
	return f.closeGoneLocked(ctx, t, name)
}

// closeStillGone is closeGone for thread seen, which isGone checked
// earlier without its lock: only while it is still where it was then, as
// work moved or put back since lives on (#828).
func (f *frideRuntime) closeStillGone(ctx context.Context, seen store.FrideThread) error {
	unlock := f.lock(seen.ID)
	defer unlock()
	t, err := f.thread(ctx, seen.ID)
	if err != nil || t.State != seen.State || t.Node != seen.Node || t.Instance != seen.Instance || t.TaskID != seen.TaskID || t.FrideThread != seen.FrideThread {
		return err
	}
	_, err = f.closeGoneLocked(ctx, t, f.where(t.Node, t.Instance))
	return err
}

// closeGoneLocked is closeGone with thread t's lock held.
func (f *frideRuntime) closeGoneLocked(ctx context.Context, t store.FrideThread, name string) (string, error) {
	id := t.ID
	var with store.FrideThread
	closed, err := f.b.store.FrideThreads(ctx, store.FrideClosed)
	if err != nil {
		return "", err
	}
	for _, o := range closed { // oldest first: the last one closed it
		if o.ID != id && o.Node == t.Node && o.Instance == t.Instance && o.TaskID == t.TaskID && o.Archive != "" {
			with = o
		}
	}
	t.State = store.FrideClosed
	if with.ID != 0 {
		t.Archive = with.Archive
		if t.Branch == "" {
			t.Branch = with.Branch
		}
		if t.Rationale == "" {
			t.Rationale = with.Rationale
		}
	}
	if err := f.b.store.SaveFrideThread(ctx, t); err != nil {
		return "", err
	}
	if with.ID != 0 {
		return fmt.Sprintf("Task %s on %s was closed already, with FrIDE #%d, so FrIDE #%d is closed too. Its workspace is archived in the vault as %s.", t.TaskID, name, with.ID, id, with.Archive), nil
	}
	return fmt.Sprintf("Task %s is no longer on %s, so there was nothing to close or archive there: FrIDE #%d is closed.", t.TaskID, name, id), nil
}

// moveCommand runs !move: it says the move began, and how it ended.
func (f *frideRuntime) moveCommand(_ context.Context, jid, thread, node string) {
	notice := func(text string) {
		ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
		defer cancel()
		_ = f.b.wa.SendMessage(ctx, jid, text)
	}
	id, err := strconv.ParseInt(thread, 10, 64)
	if err != nil || id <= 0 {
		notice(outboundmsg.FrideMoveUsage)
		return
	}
	// A move changes work on two nodes: not in a lockdown (M5), as
	// fride_move is not.
	if f.b.locked() {
		notice(outboundmsg.LockdownRefusedNotice)
		return
	}
	f.start()
	notice(outboundmsg.FrideMovingNotice(id, node))
	f.wg.Go(func() {
		ctx, cancel := context.WithTimeout(f.ctx, 30*time.Minute)
		defer cancel()
		text, err := f.move(ctx, id, node)
		if err != nil {
			text = outboundmsg.FrideMoveFailedNotice(id, err.Error())
		}
		notice(text)
	})
}
