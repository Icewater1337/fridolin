package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/nodes"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
)

// Repositories and nodes (docs/NODES.md, "Repositories and nodes";
// docs/SECURITY-MODEL.md): before the core hands a repository to a node it
// never handed it to, the owner is asked once, in WhatsApp like the other
// approvals. A yes is remembered per (repository, node); a no keeps the
// repository off that node. The file, <data_dir>/repo-node-approvals.json,
// holds repository names and node ids, never a URL's credentials or a token.

// The states of a (repository, node) pair.
const (
	repoNodeApproved = "approved"
	repoNodeDenied   = "denied"
	repoNodePending  = "pending"
)

// repoNodePair is one repository and one node.
type repoNodePair struct {
	Repo     string    `json:"repo"`
	Node     string    `json:"node"`
	NodeName string    `json:"node_name,omitempty"`
	URL      string    `json:"url,omitempty"`
	State    string    `json:"state"`
	By       string    `json:"by,omitempty"`
	At       time.Time `json:"at"`
}

type repoNodeFile struct {
	// Seeded says the pairs that existed when this version first ran were
	// recorded as approved.
	Seeded bool                    `json:"seeded"`
	Pairs  map[string]repoNodePair `json:"pairs"`
}

type repoNodeApprovals struct {
	mu     sync.Mutex
	loaded bool
	state  repoNodeFile
}

func repoNodeKey(repo, node string) string { return strings.ToLower(repo) + "@" + node }

func (b *App) repoNodesPath() string { return b.cfgs.Boot().Layout().RepoNodeApprovals() }

// repoOn reports whether node view v already has repo (its FrIDE's
// repositories, or those of one of its instances).
func repoOn(repo string, v nodes.View) bool {
	if f := v.Effective.Fride; f != nil && slices.ContainsFunc(f.Repos, func(r string) bool { return strings.EqualFold(r, repo) }) {
		return true
	}
	if h := v.Effective.FrideHost; h != nil {
		for _, in := range h.Instances {
			if slices.ContainsFunc(in.Repos, func(r string) bool { return strings.EqualFold(r, repo) }) {
				return true
			}
		}
	}
	return false
}

// loadRepoNodes reads the file once and, the first time ever, records the
// pairs that exist (repositories already on a node) as approved, so that
// nothing running breaks at upgrade. The caller holds mu.
func (b *App) loadRepoNodes() {
	r := &b.repoNodes
	if r.loaded {
		return
	}
	r.loaded = true
	path := b.repoNodesPath()
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &r.state); err != nil {
			// Safer: an unreadable file approves nothing it cannot read.
			log.Printf("repo approvals: %s does not read, starting afresh without seeding: %v", filepath.Base(path), err)
			r.state.Seeded = true
		}
	}
	if r.state.Pairs == nil {
		r.state.Pairs = map[string]repoNodePair{}
	}
	if r.state.Seeded || b.nodes == nil {
		return
	}
	views, _ := b.nodes.Views()
	for _, v := range views {
		var repos []string
		if f := v.Effective.Fride; f != nil {
			repos = append(repos, f.Repos...)
		}
		if h := v.Effective.FrideHost; h != nil {
			for _, in := range h.Instances {
				repos = append(repos, in.Repos...)
			}
		}
		for _, repo := range repos {
			r.state.Pairs[repoNodeKey(repo, v.ID)] = repoNodePair{Repo: repo, Node: v.ID, NodeName: v.Name, State: repoNodeApproved, By: "upgrade", At: time.Now().UTC()}
		}
	}
	r.state.Seeded = true
	b.saveRepoNodes()
}

// saveRepoNodes writes the file; the caller holds mu.
func (b *App) saveRepoNodes() {
	data, err := json.MarshalIndent(b.repoNodes.state, "", "  ")
	if err == nil {
		path := b.repoNodesPath()
		if _, err = config.EnsureDir(filepath.Dir(path)); err == nil {
			err = fsx.WriteFileAtomic(path, data, 0o600, false)
		}
	}
	if err != nil {
		log.Printf("repo approvals: writing the file: %v", err)
	}
}

// repoNodeState is the state of (repo, v): approved when the owner said
// yes or the node has the repository, else denied, pending, or "".
func (b *App) repoNodeState(repo string, v nodes.View) string {
	b.repoNodes.mu.Lock()
	defer b.repoNodes.mu.Unlock()
	b.loadRepoNodes()
	if p, ok := b.repoNodes.state.Pairs[repoNodeKey(repo, v.ID)]; ok {
		return p.State
	}
	if repoOn(repo, v) {
		return repoNodeApproved
	}
	return ""
}

// repoApproved keeps of views the nodes that may be handed every one of
// repos: each approved, or already holding it. When none is left, it asks
// the owner about the first node that was neither approved nor turned
// down (one question, not one per node); a denied pair is never asked
// again, and a lockdown asks nothing. The node skip, where work moves
// from, does not count as one that is left.
func (b *App) repoApproved(repos []string, views []nodes.View, skip ...string) []nodes.View {
	if len(repos) == 0 {
		return views
	}
	var kept, unknown []nodes.View
	for _, v := range views {
		ok, ask := true, false
		for _, r := range repos {
			switch b.repoNodeState(r, v) {
			case repoNodeApproved:
			case repoNodeDenied:
				ok = false
			default:
				ok, ask = false, true
			}
			if !ok && !ask {
				break
			}
		}
		switch {
		case ok:
			kept = append(kept, v)
		case ask && !slices.ContainsFunc(repos, func(r string) bool { return b.repoNodeState(r, v) == repoNodeDenied }):
			unknown = append(unknown, v)
		}
	}
	left := slices.ContainsFunc(kept, func(v nodes.View) bool { return !slices.Contains(skip, v.ID) })
	if !left && len(unknown) > 0 {
		b.askRepoNode(repos, unknown[0])
	}
	return kept
}

// askRepoNode records what v has not been approved for as pending and
// tells the owner. In a lockdown it records nothing.
func (b *App) askRepoNode(repos []string, v nodes.View) {
	if b.locked() {
		return
	}
	b.repoNodes.mu.Lock()
	b.loadRepoNodes()
	added := false
	for _, repo := range repos {
		k := repoNodeKey(repo, v.ID)
		if _, ok := b.repoNodes.state.Pairs[k]; ok || repoOn(repo, v) {
			continue
		}
		b.repoNodes.state.Pairs[k] = repoNodePair{Repo: repo, Node: v.ID, NodeName: v.Name, State: repoNodePending, At: time.Now().UTC()}
		added = true
	}
	if added {
		b.saveRepoNodes()
	}
	b.repoNodes.mu.Unlock()
	if added {
		// On a goroutine Stop waits for: it writes the data dir (#1024).
		b.decisions.Go(func() { b.alertPendingApprovals(context.Background()) })
	}
}

// repoApprovalNote says why work waits or cannot go for repos: the pairs
// that wait for the owner and those they turned down; "" when none.
func (b *App) repoApprovalNote(repos []string) string {
	b.repoNodes.mu.Lock()
	defer b.repoNodes.mu.Unlock()
	b.loadRepoNodes()
	var wait, no []string
	for _, p := range b.repoNodes.state.Pairs {
		if !slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(r, p.Repo) }) {
			continue
		}
		pair := p.Repo + " to " + cmp.Or(p.NodeName, p.Node)
		switch p.State {
		case repoNodePending:
			wait = append(wait, pair)
		case repoNodeDenied:
			no = append(no, pair)
		}
	}
	slices.Sort(wait)
	slices.Sort(no)
	var out []string
	if len(wait) > 0 {
		out = append(out, "waiting for your approval to send "+strings.Join(wait, ", ")+" for the first time (answer the poll, or !approve)")
	}
	if len(no) > 0 {
		out = append(out, "you did not allow sending "+strings.Join(no, ", "))
	}
	return strings.Join(out, "; ")
}

// pendingRepoNodes are the pairs that wait for the owner.
func (b *App) pendingRepoNodes() []pendingItem {
	b.repoNodes.mu.Lock()
	b.loadRepoNodes()
	var pairs []repoNodePair
	for _, p := range b.repoNodes.state.Pairs {
		if p.State == repoNodePending {
			pairs = append(pairs, p)
		}
	}
	b.repoNodes.mu.Unlock()
	var out []pendingItem
	for _, p := range pairs {
		name := cmp.Or(p.NodeName, p.Node)
		it := pendingItem{kind: pendingRepoNode, key: "reponode:" + repoNodeKey(p.Repo, p.Node), since: p.At}
		it.expires = p.At.Add(approvalFreshFor)
		m := &it.msg
		m.Ref = "repo:" + repoNodeKey(p.Repo, p.Node)
		m.Label = "*" + p.Repo + "* on *" + name + "*"
		m.Subject = fmt.Sprintf("Send *%s* to node *%s* for the first time?", p.Repo, name)
		m.Option = fmt.Sprintf("Send %s to %s", p.Repo, name)
		m.When = p.At
		m.Allows = []string{"Lets the core hand " + p.Repo + " (and its git credentials, as placeholders or tokens) to " + name + "; you are asked only once for this pair."}
		m.Unexpected = "work for " + p.Repo + " needs it there."
		it.approve = func(ctx context.Context, by string) (string, error) {
			return b.answerRepoNode(p.Repo, p.Node, true, by)
		}
		it.deny = func(ctx context.Context, by string) (string, error) {
			return b.answerRepoNode(p.Repo, p.Node, false, by)
		}
		out = append(out, it)
	}
	return out
}

var errRepoNodeLocked = errors.New("the core is in lockdown: nothing new is approved until it is unlocked")

// answerRepoNode records the owner's answer for the pair.
func (b *App) answerRepoNode(repo, node string, yes bool, by string) (string, error) {
	if yes && b.locked() {
		b.auditRepoNode(by, repo, node, "approve", errRepoNodeLocked)
		return "", errRepoNodeLocked
	}
	b.repoNodes.mu.Lock()
	b.loadRepoNodes()
	k := repoNodeKey(repo, node)
	p, ok := b.repoNodes.state.Pairs[k]
	if !ok || p.State != repoNodePending {
		b.repoNodes.mu.Unlock()
		return "", fmt.Errorf("%s on %s waits for no answer (any more)", repo, node)
	}
	p.State, p.By, p.At = repoNodeDenied, by, time.Now().UTC()
	if yes {
		p.State = repoNodeApproved
	}
	b.repoNodes.state.Pairs[k] = p
	b.saveRepoNodes()
	b.repoNodes.mu.Unlock()
	b.auditRepoNode(by, repo, node, p.State, nil)
	if yes && b.fride != nil {
		b.fride.kickQueue()
	}
	name := cmp.Or(p.NodeName, node)
	if yes {
		return outboundmsg.RepoNodeAnswered(repo, name, true), nil
	}
	return outboundmsg.RepoNodeAnswered(repo, name, false), nil
}

func (b *App) auditRepoNode(by, repo, node, what string, err error) {
	e := audit.Entry{Kind: audit.RepoNodeApproval, By: by, ID: repo, Detail: node + ": " + what, Outcome: "ok"}
	if err != nil {
		e.Outcome = "refused: " + err.Error()
	}
	b.audit.Append(e)
}

// RepoNodePairs are the pairs, for the dashboard and the CLI.
func (b *App) RepoNodePairs() []repoNodePair {
	b.repoNodes.mu.Lock()
	defer b.repoNodes.mu.Unlock()
	b.loadRepoNodes()
	out := make([]repoNodePair, 0, len(b.repoNodes.state.Pairs))
	for _, p := range b.repoNodes.state.Pairs {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, c repoNodePair) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Repo), strings.ToLower(c.Repo)), cmp.Compare(a.Node, c.Node))
	})
	return out
}

// RevokeRepoNode forgets the pair: the next hand-over asks again. It
// takes nothing off the node.
func (b *App) RevokeRepoNode(repo, node, by string) error {
	b.repoNodes.mu.Lock()
	b.loadRepoNodes()
	k := repoNodeKey(repo, node)
	_, ok := b.repoNodes.state.Pairs[k]
	delete(b.repoNodes.state.Pairs, k)
	if ok {
		b.saveRepoNodes()
	}
	b.repoNodes.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s was never approved for or turned down on %s", repo, node)
	}
	b.auditRepoNode(by, repo, node, "revoke", nil)
	return nil
}

// nodeView is the node id's view.
func (b *App) nodeView(id string) (nodes.View, bool) {
	if b.nodes == nil {
		return nodes.View{}, false
	}
	views, _ := b.nodes.Views()
	i := slices.IndexFunc(views, func(v nodes.View) bool { return v.ID == id })
	if i < 0 {
		return nodes.View{}, false
	}
	return views[i], true
}

// approvedRepoURLs are the clone URLs of urls that may go to v; it asks
// the owner about the others.
func (b *App) approvedRepoURLs(urls []string, v nodes.View) []string {
	var out, ask []string
	for _, u := range urls {
		if b.repoNodeState(repoName(u), v) == repoNodeApproved {
			out = append(out, u)
		} else if b.repoNodeState(repoName(u), v) == "" {
			ask = append(ask, repoName(u))
		}
	}
	if len(ask) > 0 {
		b.askRepoNode(ask, v)
	}
	return out
}
