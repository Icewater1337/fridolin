package app

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/ghapp"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
)

// Closing merged work (docs/NODES.md, "Merged work closes by itself"):
// FrIDE's news says nothing reliable about pull requests, so the core asks
// GitHub, through its GitHub app, for the pull requests of each open
// thread's branches, and closes the thread the way fride_close does once
// they merged.

// mergeLoop runs closeMerged every waits.frideMergeCheck.
func (f *frideRuntime) mergeLoop() {
	t := time.NewTicker(f.b.waits.frideMergeCheck)
	defer t.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-t.C:
		}
		f.closeMerged()
	}
}

// closeMerged closes each open thread whose task's pull requests merged
// (closeIfMerged). Without a GitHub app it does nothing: it cannot see a
// merge.
func (f *frideRuntime) closeMerged() {
	g := f.b.github
	if g == nil {
		return
	}
	creds, ok, err := g.secrets.load()
	if err != nil || !ok {
		return
	}
	threads, err := f.b.store.FrideThreads(f.ctx, store.FrideSent)
	if err != nil {
		log.Printf("fride: reading the work on nodes for merges: %v", err)
		return
	}
	for _, t := range threads {
		if f.ctx.Err() != nil {
			return
		}
		f.closeIfMerged(t, creds.Owner)
	}
}

// closeIfMerged closes open thread t with close, which archives its
// workspace into the vault and removes it from the node only once the
// archive reads whole, when its task is idle (its agent not at work, FrIDE
// asking nothing) and its pull requests merged (mergedPulls), each in the
// repository of owner's that has the name of FrIDE's. The chat is told it
// closed, or why it could not: then the thread stays open and the next
// round tries again.
func (f *frideRuntime) closeIfMerged(t store.FrideThread, owner string) {
	if t.TaskID == "" || t.Node == "" || t.FrideStatus == "needs_reply" || f.unreachableOn(t.Node, t.Instance) != "" {
		return // a stopped instance is not started only to look
	}
	ctx, cancel := context.WithTimeout(f.ctx, 25*time.Minute)
	defer cancel()
	task, err := f.b.nodes.FrideTaskInfoOn(ctx, t.Node, t.Instance, t.TaskID)
	if err != nil || !task.Exists || task.AgentRunning && !task.AgentWaiting {
		return
	}
	prs, err := f.pullsOf(ctx, owner, task.Branches, t.CreatedAt)
	if err != nil {
		if f.mergeSeen(t.ID, err.Error()) {
			log.Printf("fride: FrIDE #%d: asking GitHub whether its pull requests merged: %v", t.ID, err)
		}
		return
	}
	links, merged := mergedPulls(prs)
	if !merged {
		return
	}
	if cur, err := f.thread(ctx, t.ID); err != nil || cur.State != store.FrideSent {
		return // closed meanwhile, by fride_close or a schedule
	}
	text, err := f.close(ctx, t.ID)
	if errors.As(err, new(*frideBusyError)) {
		return // a move or a close works on it: the next round sees
	}
	if err != nil {
		log.Printf("fride: FrIDE #%d merged, but closing it failed: %v", t.ID, err)
		if notice := outboundmsg.FrideAutoCloseFailedNotice(t.ID, err.Error()); f.mergeSeen(t.ID, notice) {
			f.tell(t, notice, frideAlert)
		}
		return
	}
	f.mergeSeen(t.ID, "")
	f.say(t, outboundmsg.FrideAutoClosedNotice(t.ID, links, text))
}

// mergeSeen records what closeIfMerged last met for thread id ("" for
// nothing), and reports whether it is new: the same failure is told once.
func (f *frideRuntime) mergeSeen(id int64, what string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mergeErr[id] == what {
		return false
	}
	if what == "" {
		delete(f.mergeErr, id)
	} else {
		f.mergeErr[id] = what
	}
	return true
}

// pullsOf lists the pull requests of branches (FrIDE's repository name →
// the task's branch there), each in owner's repository of that name, with
// a token that may read only their pull requests. Those opened before
// since, when the thread began, are left out: an earlier task's, on a
// branch of the same name.
func (f *frideRuntime) pullsOf(ctx context.Context, owner string, branches map[string]string, since time.Time) ([]ghapp.PullRequest, error) {
	var names, repos []string
	for name, branch := range branches {
		if branch != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		repos = append(repos, owner+"/"+name)
	}
	if len(repos) == 0 {
		return nil, nil
	}
	g := f.b.github
	tok, revoke, err := g.Mint(ctx, chat.GitHubGrant{Repos: repos, Permissions: map[string]string{"pull_requests": "read", "metadata": "read"}})
	if err != nil {
		return nil, err
	}
	defer revoke()
	var all []ghapp.PullRequest
	for i, repo := range repos {
		prs, err := g.client.PullsFrom(ctx, tok, repo, branches[names[i]])
		if err != nil {
			return nil, err
		}
		for _, p := range prs {
			if !p.CreatedAt.Before(since) {
				all = append(all, p)
			}
		}
	}
	return all, nil
}

// mergedPulls reports whether prs, all the pull requests of a task, say
// its work is in: one merged at least, and none still open (one closed
// unmerged beside a merged one was given up). It returns the merged ones'
// links. No pull request, or only closed unmerged ones, is no merge.
func mergedPulls(prs []ghapp.PullRequest) ([]string, bool) {
	var links []string
	for _, p := range prs {
		switch {
		case p.MergedAt != nil:
			links = append(links, p.URL)
		case p.State != "closed":
			return nil, false
		}
	}
	return links, len(links) > 0
}
