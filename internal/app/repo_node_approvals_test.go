package app

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/testutil"
)

// openRepos approves, for node id, the repositories the tests' fake nodes
// are handed (the config's instances' and api), unless the test sets
// gateRepos to see the questions: the other tests are about something else.
func (h *harness) openRepos(id, name string) {
	h.t.Helper()
	if h.gateRepos {
		return
	}
	b := h.b
	b.repoNodes.mu.Lock()
	defer b.repoNodes.mu.Unlock()
	b.loadRepoNodes()
	repos := []string{"api", "web"}
	for _, ic := range b.cfgs.Get().Fride.Instances {
		repos = append(repos, instanceRepoNames(ic)...)
	}
	for _, r := range repos {
		b.repoNodes.state.Pairs[repoNodeKey(r, id)] = repoNodePair{Repo: r, Node: id, NodeName: name, State: repoNodeApproved, By: "test", At: time.Now().UTC()}
	}
}

const repoGateConfig = `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}, "fride": {"news": "all", "instances": {
	"work": {"description": "work repositories", "repos": ["https://gitlab.example.com/group/app.git"], "identities": ["gitlab"]}
}}}`

func repoGateHarness(t *testing.T) (*harness, string) {
	t.Helper()
	optionsOf(t).waits.frideRetry = time.Hour
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	h := newServedHarness(t, repoGateConfig)
	h.gateRepos = true
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	return h, h.StartNodes()
}

func pairState(h *harness, repo, node string) string {
	for _, p := range h.b.RepoNodePairs() {
		if p.Repo == repo && p.Node == node {
			return p.State
		}
	}
	return ""
}

// The owner is asked once before a repository goes to a node for the
// first time; a yes is remembered and the work goes.
func TestRepoNodeAskedOnce(t *testing.T) {
	t.Parallel()
	h, addr := repoGateHarness(t)
	mini := h.fakeHostNode("node-a", addr, 32768, 16000, 6144)

	reply := h.coreSays("fix it", step("fride_task", `{"message":"Fix it","instance":"work"}`))
	if !strings.Contains(reply, "waiting for your approval to send app to node-a") {
		t.Fatalf("the work does not say it waits for the approval:\n%s", reply)
	}
	if got := pairState(h, "app", mini.ID); got != repoNodePending {
		t.Fatalf("pair state %q, want pending", got)
	}
	if len(instanceStarts(mini, "work")) != 0 {
		t.Fatal("the instance started before the owner answered")
	}
	if _, err := h.b.answerRepoNode("app", mini.ID, true, "owner"); err != nil {
		t.Fatal(err)
	}
	reply = h.coreSays("fix it again", step("fride_task", `{"message":"Fix it too","instance":"work"}`))
	if !strings.Contains(reply, "Handed to FrIDE on node-a/work") {
		t.Fatalf("after the yes:\n%s", reply)
	}
	if n := len(h.b.RepoNodePairs()); n != 1 || pairState(h, "app", mini.ID) != repoNodeApproved {
		t.Fatalf("pairs: %+v", h.b.RepoNodePairs())
	}
}

// A no keeps the repository off that node: placement asks about the
// other one, and the first never gets it.
func TestRepoNodeDeniedStaysOff(t *testing.T) {
	t.Parallel()
	h, addr := repoGateHarness(t)
	a := h.fakeHostNode("node-a", addr, 32768, 16000, 6144)
	b := h.fakeHostNode("node-b", addr, 32768, 12000, 6144)

	h.coreSays("go", step("fride_task", `{"message":"Go","instance":"work"}`))
	var first, second *fakeHost
	for _, f := range []*fakeHost{a, b} {
		if pairState(h, "app", f.ID) == repoNodePending {
			first = f
		}
	}
	if first == nil {
		t.Fatal("nobody was asked")
	}
	if _, err := h.b.answerRepoNode("app", first.ID, false, "owner"); err != nil {
		t.Fatal(err)
	}
	second = a
	if first == a {
		second = b
	}
	h.coreSays("go again", step("fride_task", `{"message":"Go on","instance":"work"}`))
	if pairState(h, "app", second.ID) != repoNodePending {
		t.Fatalf("the other node was not asked: %+v", h.b.RepoNodePairs())
	}
	if _, err := h.b.answerRepoNode("app", second.ID, true, "owner"); err != nil {
		t.Fatal(err)
	}
	reply := h.coreSays("go a third time", step("fride_task", `{"message":"Go on","instance":"work"}`))
	if !strings.Contains(reply, "Handed to FrIDE on") || len(instanceStarts(first, "work")) != 0 || len(instanceStarts(second, "work")) != 1 {
		t.Fatalf("the instance must run on the approved node only (denied got %d starts):\n%s", len(instanceStarts(first, "work")), reply)
	}
	if pairState(h, "app", first.ID) != repoNodeDenied {
		t.Fatalf("the no was forgotten: %+v", h.b.RepoNodePairs())
	}
}

// Repositories a node has at upgrade count as approved; a revoke makes
// the next hand-over ask again.
func TestRepoNodeGrandfatheredAndRevoked(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "web")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}}`)
	h.gateRepos = true
	addr := h.StartNodes()
	id, _ := h.fakeFrideNode("node-a", addr, ff)
	// The upgrade: no file yet, the node has its repositories.
	h.b.repoNodes.mu.Lock()
	h.b.repoNodes.loaded, h.b.repoNodes.state = false, repoNodeFile{}
	_ = os.Remove(h.b.repoNodesPath())
	h.b.repoNodes.mu.Unlock()
	pairs := h.b.RepoNodePairs()
	if len(pairs) != 1 || pairs[0].Repo != "web" || pairs[0].State != repoNodeApproved || pairs[0].By != "upgrade" {
		t.Fatalf("pairs at the first look: %+v", pairs)
	}
	if err := h.b.RevokeRepoNode("web", id, "dashboard"); err != nil {
		t.Fatal(err)
	}
	// The node still has it, so it is not asked about what it holds.
	v, _ := h.b.nodeView(id)
	if got := h.b.repoNodeState("web", v); got != repoNodeApproved {
		t.Fatalf("a repo the node holds is %q", got)
	}
	if got := h.b.repoNodeState("api", v); got != "" {
		t.Fatalf("an unknown repo is %q", got)
	}
	if err := h.b.RevokeRepoNode("api", id, "dashboard"); err == nil {
		t.Fatal("revoking a pair that does not exist worked")
	}
}

// In a lockdown nothing new is asked and nothing new approved.
func TestRepoNodeLockdown(t *testing.T) {
	t.Parallel()
	h, addr := repoGateHarness(t)
	a := h.fakeHostNode("node-a", addr, 32768, 16000, 6144)
	v, _ := h.b.nodeView(a.ID)
	h.b.askRepoNode([]string{"app"}, v)
	if pairState(h, "app", a.ID) != repoNodePending {
		t.Fatal("not asked")
	}
	if _, err := h.b.setLockdown(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.b.answerRepoNode("app", a.ID, true, "owner"); !errors.Is(err, errRepoNodeLocked) {
		t.Fatalf("a yes in lockdown: %v", err)
	}
	h.b.askRepoNode([]string{"web"}, v)
	if pairState(h, "web", a.ID) != "" || pairState(h, "app", a.ID) != repoNodePending {
		t.Fatalf("pairs in lockdown: %+v", h.b.RepoNodePairs())
	}
	// A no is allowed: it only narrows.
	if _, err := h.b.answerRepoNode("app", a.ID, false, "owner"); err != nil {
		t.Fatal(err)
	}
}

const nativeConfig = `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}, "fride": {"news": "all", "instances": {
	"listed": {"description": "may run natively on node-n", "native_nodes": ["node-n"]},
	"unlisted": {"description": "no native_nodes"},
	"fridolin": {"description": "fridolin", "native_nodes": ["node-n"], "nodes": ["node-s"]}
}}}`

// A native node (no VM) takes only the instances whose config lists it;
// the audit says native or sandbox; a sandbox node is unchanged.
func TestNativeInstanceNeedsOptIn(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideRetry = time.Hour
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	h := newServedHarness(t, nativeConfig)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.hostNative = true
	n := h.fakeHostNode("node-n", addr, 32768, 16000, 6144)
	h.hostNative = false

	// Not listed: never placed there, and the reason names native_nodes.
	reply := h.coreSays("go", step("fride_task", `{"message":"Go","instance":"unlisted"}`))
	if !strings.Contains(reply, "runs instances natively (no VM)") || !strings.Contains(reply, "native_nodes") || len(instanceStarts(n, "unlisted")) != 0 {
		t.Fatalf("an instance without native_nodes:\n%s", reply)
	}
	// Listed: it starts there, and the tool shows the mode.
	reply = h.coreSays("go", step("fride_task", `{"message":"Go","instance":"listed"}`))
	if !strings.Contains(reply, "Handed to FrIDE on node-n/listed") || len(instanceStarts(n, "listed")) != 1 {
		t.Fatalf("an instance that lists the node:\n%s", reply)
	}
	if reply = h.coreSays("what runs", step("fride_instances", `{}`)); !strings.Contains(reply, `"mode": "native"`) {
		t.Fatalf("fride_instances does not say native:\n%s", reply)
	}
	found := false
	for _, l := range h.auditOf("fride_instance") {
		found = found || strings.Contains(l["detail"].(string), "started on node-n ("+n.ID+") [native]")
	}
	if !found {
		t.Fatalf("the audit does not say native: %v", h.auditOf("fride_instance"))
	}
}

// A node approved without native that starts declaring it asks again: its
// native part is not covered by the approval it has.
func TestNativeHostNeedsItsOwnApproval(t *testing.T) {
	t.Parallel()
	approved := nodeproto.Capabilities{Host: true, FrideHost: &nodeproto.FrideHostCap{}}
	native := nodeproto.Capabilities{Host: true, FrideHost: &nodeproto.FrideHostCap{Native: true, Ready: true}}
	if nodeproto.Covers(approved.Asked(), native) {
		t.Fatal("an approval of fride_host covers native")
	}
	if !nodeproto.Covers(native.Asked(), native) || !nodeproto.Covers(native.Asked(), approved) {
		t.Fatal("an approval of native does not cover itself, or the sandbox mode")
	}
	if nodeproto.Intersect(native, approved.Asked()).FrideHost != nil {
		t.Fatal("native is served before it is approved")
	}
}

// The node priority orders native nodes like any other: a listed native
// node first in the list takes the instance, and one that does not list
// it is skipped whatever its rank.
func TestNativeInstanceFollowsNodePriority(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideRetry = time.Hour
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}, "fride": {"node_priority": ["node-n", "node-s"], "instances": {
		"listed": {"native_nodes": ["node-n"]}, "unlisted": {}}}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.hostNative = true
	n := h.fakeHostNode("node-n", addr, 32768, 16000, 6144)
	h.hostNative = false
	s := h.fakeHostNode("node-s", addr, 65536, 60000, 6144)

	h.coreSays("go", step("fride_task", `{"message":"Go","instance":"listed"}`))
	h.coreSays("go", step("fride_task", `{"message":"Go","instance":"unlisted"}`))
	if len(instanceStarts(n, "listed")) != 1 || len(instanceStarts(s, "listed")) != 0 {
		t.Errorf("listed: native %d, sandbox %d starts", len(instanceStarts(n, "listed")), len(instanceStarts(s, "listed")))
	}
	if len(instanceStarts(s, "unlisted")) != 1 || len(instanceStarts(n, "unlisted")) != 0 {
		t.Errorf("unlisted: native %d, sandbox %d starts", len(instanceStarts(n, "unlisted")), len(instanceStarts(s, "unlisted")))
	}
}
