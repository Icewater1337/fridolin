package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeagent"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
	"github.com/Icewater1337/fridolin/internal/testutil"
	"github.com/Icewater1337/fridolin/internal/webpush"
)

// fakeFrideNode is frideNode with a fake FrIDE, which needs no FrIDE
// checkout: the flow of TestFrideGate where it does not.
func (h *harness) fakeFrideNode(name, addr string, ff *testutil.FakeFride) (string, string) {
	h.t.Helper()
	id, dir, _ := h.stoppableFrideNode(name, addr, ff)
	return id, dir
}

// stoppableFrideNode is fakeFrideNode, with the func that takes the node
// offline.
func (h *harness) stoppableFrideNode(name, addr string, ff *testutil.FakeFride) (string, string, func()) {
	h.t.Helper()
	t := h.t
	w := h.Do("POST", "/api/nodes/join-code", map[string]any{})
	var jc struct{ Code string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &jc) != nil {
		t.Fatalf("join-code: %d %s", w.Code, w.Body.String())
	}
	dir := t.TempDir()
	j, err := nodeagent.Join(context.Background(), nodeagent.JoinOptions{Dir: dir, Core: addr, Code: jc.Code, Name: name, Capabilities: nodeproto.Capabilities{Host: true}, AndroidBuild: noAndroidBuild, Version: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	h.openRepos(j.ID, name)
	if _, err := nodeagent.PairFride(context.Background(), nodeagent.FridePairOptions{Dir: dir, URL: ff.URL, Code: ff.NewCode()}); err != nil {
		t.Fatal(err)
	}
	agent, stop := h.runFakeAgent(dir)
	h.WaitFor(name+" offering FrIDE", func() bool {
		n, err := h.b.nodes.Registry().Get(j.ID)
		return err == nil && h.b.nodes.Online(j.ID) && n.Declared.Fride != nil
	})
	for _, s := range []string{"approve", "approve-commands"} {
		if w := h.Do("POST", "/api/nodes/"+j.ID+"/"+s, nil); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", s, w.Code, w.Body.String())
		}
	}
	h.WaitFor(name+" approved", func() bool { return agent.State().Approved.Fride != nil })
	return j.ID, dir, stop
}

// runFakeAgent runs the node agent of dir until stop, or the test, ends
// it: stop takes the node offline, as a machine that shut down.
func (h *harness) runFakeAgent(dir string) (*nodeagent.Agent, func()) {
	h.t.Helper()
	agent, err := nodeagent.Load(dir, "test")
	if err != nil {
		h.t.Fatal(err)
	}
	agent.Logf, agent.HeartbeatEvery, agent.FrideCheckEvery = h.t.Logf, 100*time.Millisecond, 100*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = agent.Run(ctx); close(done) }()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	h.t.Cleanup(stop)
	return agent, stop
}

// The core's side of FrIDE against two fake FrIDEs: placement by FrIDE's
// memory check, news relayed to the chat, answers passed on, a move
// through the vault and a close that archives, and the tools only on the
// core brain.
func TestFrideThroughNodes(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideRetry = 100 * time.Millisecond
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	laptopFride, miniFride := testutil.StartFakeFride(t, "api"), testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}, "fride": {"news": "all"}}`)
	h.AddBrain(manifest.Manifest{Notifications: manifest.NotificationsWhatsApp, ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	h.AddBrain(manifest.Manifest{Notifications: manifest.NotificationsWhatsApp, ID: "family", Name: "Family", Routing: manifest.Routing{Groups: []string{harnessGroup}}})
	addr := h.StartNodes()
	miniFride.SetCanStart(false)
	h.fakeFrideNode("laptop", addr, laptopFride)
	mini, _ := h.fakeFrideNode("mini", addr, miniFride)

	// A sub-brain has no FrIDE tools.
	setenv(t, "FRIDOLIN_FAKE_MCP", `[{"brain":"family"}]`)
	if reply := h.Answer(inbound{JID: harnessGroup, Sender: "15551234567", Text: "@claude fix the app #mcp"}); strings.Contains(reply, "fride_") {
		t.Errorf("family has FrIDE tools:\n%s", reply)
	}

	// The mini may not start a stack, so the work goes to the laptop.
	reply := h.coreSays("add a health endpoint", step("fride_task", `{"message":"Add a health endpoint","repos":["api"]}`))
	if !strings.Contains(reply, "Handed to FrIDE on laptop as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	if code := laptopFride.Ask(1, "Which empty state?"); code != http.StatusNoContent {
		t.Fatalf("the webhook answered %d", code)
	}
	h.WaitSent(harnessDM, "❓ *FrIDE #1* asks (on laptop):\n\nWhich empty state?")
	reply = h.coreSays("the no-results one", step("fride_reply", `{"thread":1,"text":"the no-results one"}`), step("fride_reply", `{"thread":9,"text":"x"}`), step("fride_close", `{}`))
	if !strings.Contains(reply, "Passed on to FrIDE #1 on laptop") || !strings.Contains(reply, "[core:fride_reply failed] there is no FrIDE #9") || !strings.Contains(reply, "[core:fride_close failed] thread is missing") {
		t.Fatalf("fride_reply:\n%s", reply)
	}
	if got := laptopFride.Replies(1); len(got) != 1 || got[0] != "the no-results one" {
		t.Errorf("FrIDE got %q", got)
	}
	laptopFride.Start(1, "health", "feat/health")
	h.WaitSent(harnessDM, "🛠️ *FrIDE #1* started on laptop: task health, branch feat/health.")

	// Moving refuses a node without FrIDE, then goes through the vault.
	h.Inject(inbound{JID: harnessDM, Text: "!move 1 nowhere"})
	h.WaitSent(harnessDM, `⚠️ *FrIDE #1* did not move: no online node offers FrIDE that is or is tagged "nowhere"`)
	h.Inject(inbound{JID: harnessDM, Text: "!move"})
	h.WaitSent(harnessDM, "🚚 Use `!move <thread> <node>`")
	h.Inject(inbound{JID: harnessGroup, Sender: "15551234567", Text: "@claude !move 1 mini"})
	h.WaitSent(harnessGroup, "🚚 !move answers only in a direct chat.")
	reply = h.coreSays("move it to the mini", step("fride_move", `{"thread":1,"node":"`+mini+`"}`))
	if !strings.Contains(reply, "🚚 *FrIDE #1* moved from laptop to mini: task health continues there.") {
		t.Fatalf("fride_move:\n%s", reply)
	}
	checkBundle(t, filepath.Join(h.DataDir(), "vault", "workspaces", "moves", "health.bundle"))
	if exists, _ := laptopFride.Task("health"); exists {
		t.Error("health is still on the laptop")
	}
	if exists, status := miniFride.Task("health"); !exists || status != "in_progress" {
		t.Errorf("health on the mini: %v %s", exists, status)
	}
	// A reply to moved work starts a thread on its new node.
	reply = h.coreSays("also add a test", step("fride_reply", `{"thread":1,"text":"also add a test"}`), step("fride_status", `{}`))
	if !strings.Contains(reply, "as a new thread there for task health (it was moved)") || !strings.Contains(reply, `"node": "mini"`) {
		t.Fatalf("a reply after the move:\n%s", reply)
	}

	// Closing archives into the vault, then removes the workspace; done
	// comes with the branch and the rationale.
	reply = h.coreSays("close it", step("fride_close", `{"thread":1}`))
	if !strings.Contains(reply, "Closed task health on mini (branch feat/health). Rationale: /fake/ws/health/docs/rationale/health.md. Its workspace is archived in the vault as vault/workspaces/health.fride.tar.gz") {
		t.Fatalf("fride_close:\n%s", reply)
	}
	h.WaitSent(harnessDM, "✅ *FrIDE #1* is done on mini: task health, branch feat/health.\nRationale: /fake/ws/health/docs/rationale/health.md")
	checkBundle(t, filepath.Join(h.DataDir(), "vault", "workspaces", "health.fride.tar.gz"))
	if exists, _ := miniFride.Task("health"); exists {
		t.Error("health's workspace is still on the mini")
	}

	// Nothing may start: the work waits, and goes once a FrIDE may start a
	// stack again.
	laptopFride.SetCanStart(false)
	reply = h.coreSays("and docs", step("fride_task", `{"message":"Write docs"}`))
	if !strings.Contains(reply, "FrIDE #2 waits") {
		t.Fatalf("fride_task with no room:\n%s", reply)
	}
	h.WaitSent(harnessDM, "⏳ *FrIDE #2* waits: no node with FrIDE can take it now (laptop: not enough memory for another stack; mini: not enough memory for another stack)")
	miniFride.SetCanStart(true)
	h.WaitSent(harnessDM, "🛠️ *FrIDE #2* went to mini now.")

	// Work that waits can be dropped.
	reply = h.coreSays("on the gpu box", step("fride_task", `{"message":"Train","node":"gpu"}`), step("fride_close", `{"thread":3}`))
	if !strings.Contains(reply, "FrIDE #3 no longer waits for a node: dropped.") {
		t.Fatalf("closing waiting work:\n%s", reply)
	}

	// In a lockdown (M5) FrIDE's writing tools and !move are refused;
	// reading its status goes on.
	if _, err := h.b.setLockdown(context.Background(), true, "dashboard"); err != nil {
		t.Fatal(err)
	}
	reply = h.coreSays("and a changelog", step("fride_task", `{"message":"Write a changelog"}`), step("fride_status", `{"thread":2}`))
	if !strings.Contains(reply, "[core:fride_task failed] the bridge is in lockdown") || strings.Contains(reply, "[core:fride_status failed]") {
		t.Fatalf("FrIDE in a lockdown:\n%s", reply)
	}
	h.Inject(inbound{JID: harnessDM, Text: "!move 2 laptop"})
	h.WaitSent(harnessDM, outboundmsg.LockdownRefusedNotice)
}

// A task that is no longer in FrIDE when its thread is closed: FrIDE put a
// follow-up into the task of an earlier thread, and closing that one
// archived and removed it, so the follow-up's thread closes with its
// archive; a task removed on the machine closes with none. Neither stays
// open, which would keep its FrIDE from stopping.
func TestFrideCloseOfAGoneTask(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}, "fride": {"news": "all"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("laptop", addr, ff)
	for _, msg := range []string{"Add a health endpoint", "Also log the checks", "Write docs"} {
		if reply := h.coreSays(msg, step("fride_task", `{"message":"`+msg+`","repos":["api"]}`)); !strings.Contains(reply, "Handed to FrIDE on laptop") {
			t.Fatalf("fride_task %q:\n%s", msg, reply)
		}
	}
	// FrIDE puts the follow-up (its thread 2) into the task of thread 1.
	for thread, task := range map[int]string{1: "health", 2: "health", 3: "docs"} {
		ff.Start(thread, task, "feat/"+task)
		h.WaitFor("FrIDE #"+strconv.Itoa(thread)+" on task "+task, func() bool {
			th, err := h.b.store.GetFrideThread(context.Background(), int64(thread))
			return err == nil && th.TaskID == task
		})
	}

	reply := h.coreSays("close it", step("fride_close", `{"thread":1}`))
	if !strings.Contains(reply, "Its workspace is archived in the vault as vault/workspaces/health.fride.tar.gz") {
		t.Fatalf("closing the first:\n%s", reply)
	}
	reply = h.coreSays("and the follow-up", step("fride_close", `{"thread":2}`))
	if !strings.Contains(reply, "Task health on laptop was closed already, with FrIDE #1, so FrIDE #2 is closed too. Its workspace is archived in the vault as vault/workspaces/health.fride.tar.gz.") {
		t.Fatalf("closing the follow-up:\n%s", reply)
	}
	ff.Drop("docs")
	reply = h.coreSays("and the docs", step("fride_close", `{"thread":3}`))
	if !strings.Contains(reply, "Task docs is no longer on laptop, so there was nothing to close or archive there: FrIDE #3 is closed.") {
		t.Fatalf("closing a removed task:\n%s", reply)
	}
	for id, archive := range map[int64]string{2: "vault/workspaces/health.fride.tar.gz", 3: ""} {
		th, err := h.b.store.GetFrideThread(context.Background(), id)
		if err != nil || th.State != store.FrideClosed || th.Archive != archive {
			t.Errorf("FrIDE #%d: %s %q %v", id, th.State, th.Archive, err)
		}
	}
	reply = h.coreSays("close it again", step("fride_close", `{"thread":2}`))
	if !strings.Contains(reply, "FrIDE #2 is closed already; its archive is vault/workspaces/health.fride.tar.gz.") {
		t.Fatalf("closing it twice:\n%s", reply)
	}
}

// fride_repo_add through a node: a clone and a new repository land in the
// fake FrIDE's base folder, which then knows them; a repository it has is
// not added twice; the arguments are checked first.
func TestFrideRepoAddTool(t *testing.T) {
	// Serial: puts a fake git on the process's PATH and git's settings in
	// its environment, which the node agent runs git with.
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(tmp, "src")
	repos := filepath.Join(tmp, "repos")
	bin := filepath.Join(tmp, "bin")
	for _, d := range []string{src, repos, bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitcfg := filepath.Join(tmp, "gitconfig")
	cfg := "[user]\n\tname = Test\n\temail = you@example.com\n[init]\n\tdefaultBranch = main\n[url \"" + src + "\"]\n\tinsteadOf = https://example.com/acme/api.git\n"
	if err := os.WriteFile(gitcfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitcfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	runGit(t, src, "init", "--quiet")
	runGit(t, src, "commit", "--quiet", "--allow-empty", "-m", "first")
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho \"https://github.com/you/$3\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "web")
	ff.SetBaseFolders(repos)
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	id, _ := h.fakeFrideNode("mini", addr, ff)

	reply := h.coreSays("work on api", step("fride_repo_add", `{"name":"api","url":"https://example.com/acme/api.git"}`), step("fride_repo_add", `{"name":"web","url":"https://example.com/acme/web.git"}`), step("fride_repo_add", `{"name":"x"}`))
	if !strings.Contains(reply, "Cloned https://example.com/acme/api.git into "+filepath.Join(repos, "api")+" on mini. FrIDE knows it now: fride_task can work in api.") ||
		!strings.Contains(reply, "FrIDE on mini has web already") ||
		!strings.Contains(reply, "[core:fride_repo_add failed] give either url, to clone a repository, or new, to make one") {
		t.Fatalf("fride_repo_add:\n%s", reply)
	}
	h.WaitFor("api offered", func() bool {
		n, err := h.b.nodes.Registry().Get(id)
		return err == nil && n.Declared.Fride != nil && slices.Contains(n.Declared.Fride.Repos, "api")
	})
	reply = h.coreSays("a new tool", step("fride_repo_add", `{"name":"tool","new":true}`), step("fride_repo_add", `{"name":"api","url":"https://example.com/acme/api.git","node":"gpu"}`))
	if !strings.Contains(reply, "Made the repository tool in "+filepath.Join(repos, "tool")+" on mini, with an initial commit. On GitHub: https://github.com/you/tool.") ||
		!strings.Contains(reply, `[core:fride_repo_add failed] no online node offers FrIDE that is or is tagged "gpu"`) {
		t.Fatalf("fride_repo_add new:\n%s", reply)
	}
	if _, err := os.Stat(filepath.Join(repos, "tool", ".git")); err != nil {
		t.Fatal(err)
	}

	if _, err := h.b.setLockdown(context.Background(), true, "dashboard"); err != nil {
		t.Fatal(err)
	}
	reply = h.coreSays("another", step("fride_repo_add", `{"name":"more","new":true}`))
	if !strings.Contains(reply, "[core:fride_repo_add failed] the bridge is in lockdown") {
		t.Fatalf("fride_repo_add in a lockdown:\n%s", reply)
	}
}

// A FrIDE whose Claude is not logged in (#288): its failed thread moves
// to another node, the node says so in what it declares, and new work
// goes elsewhere while another node can take it.
func TestFrideNotLoggedIn(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideRetry = time.Hour
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	boxFride, miniFride := testutil.StartFakeFride(t, "api"), testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	box, _ := h.fakeFrideNode("box", addr, boxFride)
	h.fakeFrideNode("mini", addr, miniFride)

	reply := h.coreSays("add a health endpoint", step("fride_task", `{"message":"Add a health endpoint","repos":["api"]}`))
	if !strings.Contains(reply, "Handed to FrIDE on box as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	boxFride.Emit(map[string]any{"event": "failed", "thread_id": 1, "text": "FrIDE inbox #1 · failed\nthe orchestrator could not think: Not logged in · Please run /login", "status": "failed"})
	h.WaitSent(harnessDM, "*FrIDE #1* could not start on box: FrIDE's Claude there is not logged in. It went to mini instead.")
	h.WaitFor("box declaring that its Claude is not logged in", func() bool {
		n, err := h.b.nodes.Registry().Get(box)
		return err == nil && n.Declared.Fride != nil && n.Declared.Fride.NotLoggedIn
	})

	reply = h.coreSays("and docs", step("fride_task", `{"message":"Write docs"}`))
	if !strings.Contains(reply, "Handed to FrIDE on mini as FrIDE #2") {
		t.Fatalf("new work went to the node without a login:\n%s", reply)
	}
}

// Not logged in on both nodes (#826): each move gets a fresh ref, so
// the node it left first starts a new thread instead of handing back its
// failed one, and the branch the work has goes along.
func TestFrideNotLoggedInPingPong(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideRetry = time.Hour
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	boxFride, miniFride := testutil.StartFakeFride(t, "api"), testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("box", addr, boxFride)
	h.fakeFrideNode("mini", addr, miniFride)

	if reply := h.coreSays("add a health endpoint", step("fride_task", `{"message":"Add a health endpoint","repos":["api"]}`)); !strings.Contains(reply, "Handed to FrIDE on box as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	boxFride.Start(1, "health", "fix/x")
	h.WaitFor("FrIDE #1 on branch fix/x", func() bool {
		th, err := h.b.store.GetFrideThread(context.Background(), 1)
		return err == nil && th.Branch == "fix/x"
	})
	notLoggedIn := "the orchestrator could not think: Not logged in · Please run /login"
	boxFride.Emit(map[string]any{"event": "failed", "thread_id": 1, "text": "FrIDE inbox #1 · failed\n" + notLoggedIn, "status": "failed"})
	h.WaitSent(harnessDM, "*FrIDE #1* could not start on box: FrIDE's Claude there is not logged in. It went to mini instead.")
	if msg := miniFride.Message(1); !strings.Contains(msg, "existing branch fix/x") {
		t.Errorf("mini's brief lost the branch:\n%s", msg)
	}
	miniFride.Emit(map[string]any{"event": "failed", "thread_id": 1, "text": "FrIDE inbox #1 · failed\n" + notLoggedIn, "status": "failed"})
	h.WaitSent(harnessDM, "*FrIDE #1* could not start on mini: FrIDE's Claude there is not logged in. It went to box instead.")
	if msg := boxFride.Message(2); !strings.Contains(msg, "existing branch fix/x") {
		t.Errorf("box handed back its failed thread instead of starting a new one with the branch: %q", msg)
	}
	if th, err := h.b.store.GetFrideThread(context.Background(), 1); err != nil || th.FrideThread != 2 || th.Branch != "fix/x" {
		t.Errorf("FrIDE #1 is recorded as %+v (%v)", th, err)
	}
}

// A move to a tag the thread's own node carries too goes to the other
// node with it (#831), and says "already there" only when the own node
// is the one match.
func TestFrideMoveToATag(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	boxFride, miniFride := testutil.StartFakeFride(t, "api"), testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	miniFride.SetCanStart(false)
	box, _ := h.fakeFrideNode("box", addr, boxFride)
	mini, _ := h.fakeFrideNode("mini", addr, miniFride)
	for id, tags := range map[string][]string{box: {"mac", "solo"}, mini: {"mac"}} {
		if w := h.Do("PUT", "/api/nodes/"+id+"/tags", map[string]any{"tags": tags}); w.Code != http.StatusOK {
			t.Fatalf("tags: %d %s", w.Code, w.Body.String())
		}
	}
	if reply := h.coreSays("add a health endpoint", step("fride_task", `{"message":"Add a health endpoint","repos":["api"]}`)); !strings.Contains(reply, "Handed to FrIDE on box as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	boxFride.Start(1, "health", "feat/health")
	h.WaitFor("FrIDE #1 on task health", func() bool {
		th, err := h.b.store.GetFrideThread(context.Background(), 1)
		return err == nil && th.TaskID == "health"
	})
	reply := h.coreSays("move it", step("fride_move", `{"thread":1,"node":"solo"}`), step("fride_move", `{"thread":1,"node":"mac"}`))
	if !strings.Contains(reply, "[core:fride_move failed] FrIDE #1 is on box already") || !strings.Contains(reply, "🚚 *FrIDE #1* moved from box to mini") {
		t.Fatalf("fride_move:\n%s", reply)
	}
}

// FrIDE's news in a chat that handed it work, quiet by default: one text
// the node sends for every thread goes out once naming the threads;
// bookkeeping, progress, progress dressed up as a question and a stall
// notice stay on the dashboard; an identical error goes out once per thread; a long text
// is cut to a few lines, whole on the dashboard.
func TestFrideNewsQuiet(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideGather = 300 * time.Millisecond
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}}`)
	h.AddBrain(manifest.Manifest{Notifications: manifest.NotificationsWhatsApp, ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("mini", addr, ff)

	steps := make([]testutil.FakeMCPStep, 10)
	for i := range steps {
		steps[i] = step("fride_task", `{"message":"Fix issue","repos":["api"]}`)
	}
	if reply := h.coreSays("fix the ten issues", steps...); !strings.Contains(reply, "as FrIDE #10") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	dm := len(h.SentTo(harnessDM))
	since := func() []string { return h.SentTo(harnessDM)[dm:] }

	// One report for every thread, in the same second: one message.
	report := "Orchestrator report: all ten tasks are merged."
	for i := 1; i <= 10; i++ {
		ff.Emit(map[string]any{"event": "update", "thread_id": i, "text": report, "status": "running"})
	}
	h.WaitSent(harnessDM, "*FrIDE on mini* (#1, #2, #3, #4, #5, #6, #7, #8, #9, #10):\n"+report)
	time.Sleep(time.Second)
	if n := len(since()); n != 1 {
		t.Fatalf("the fan-out went out %d times: %q", n, since())
	}
	// The same text again within the minute is not sent again.
	ff.Emit(map[string]any{"event": "update", "thread_id": 3, "text": report, "status": "running"})

	// Bookkeeping, progress and a question that asks nothing stay quiet.
	ff.Emit(map[string]any{"event": "update", "thread_id": 1, "text": "Created task fix-1 on `api`, with new branch fix/1", "status": "running"})
	ff.Emit(map[string]any{"event": "update", "thread_id": 1, "text": "• → agent: Fix GitHub issue #1", "status": "running"})
	ff.Emit(map[string]any{"event": "started", "thread_id": 2, "task_id": "fix-2", "text": "started", "status": "running"})
	ff.Emit(map[string]any{"event": "question", "thread_id": 2, "text": "FrIDE inbox #2 · needs your reply\nThe agent is still working; I'd resend it later.", "status": "needs_reply"})
	// A stall notice is progress, however it asks (#306).
	ff.Emit(map[string]any{"event": "question", "thread_id": 3, "text": "FrIDE inbox #3 · needs your reply\nAgent fix-3 has not moved for 2h. Should I nudge it?", "status": "needs_reply"})
	// An error twice: once.
	for range 2 {
		ff.Emit(map[string]any{"event": "failed", "thread_id": 4, "text": "the build broke", "status": "failed"})
	}
	// A real question, long: whole, since the owner has to answer it.
	long := "Which way should I fix it?\nOption one\nOption two\nOption three\nOption four"
	ff.Emit(map[string]any{"event": "question", "thread_id": 5, "text": long, "status": "needs_reply"})
	h.WaitSent(harnessDM, "❓ *FrIDE #5* asks (on mini):\n\n"+long+"\n\nAnswer here, and I'll pass it on.")
	h.WaitSent(harnessDM, "⚠️ *FrIDE #4* failed on mini.\nthe build broke")
	time.Sleep(time.Second)
	if got := since(); len(got) != 3 {
		t.Fatalf("a quiet chat got %d messages:\n%s", len(got), strings.Join(got, "\n---\n"))
	}

	// The dashboard has every piece in full.
	w := h.Do("GET", "/api/fride", nil)
	for _, want := range []string{"Created task fix-1", "Option four", "resend it later", "has not moved for 2h"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("GET /api/fride lacks %q", want)
		}
	}
}

// A stall notice that only repeats the last one, but for its hours, is
// dropped, even where the chat hears all of FrIDE's news (#306).
func TestFrideStallNoticeOnce(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}, "fride": {"news": "all"}}`)
	h.AddBrain(manifest.Manifest{Notifications: manifest.NotificationsWhatsApp, ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("mini", addr, ff)
	if reply := h.coreSays("fix it", step("fride_task", `{"message":"Fix issue","repos":["api"]}`)); !strings.Contains(reply, "as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	dm := len(h.SentTo(harnessDM))
	for _, n := range []string{"2", "3"} {
		ff.Emit(map[string]any{"event": "update", "thread_id": 1, "text": "Agent fix-1 has not moved for " + n + "h.", "status": "running"})
		time.Sleep(200 * time.Millisecond)
	}
	ff.Emit(map[string]any{"event": "update", "thread_id": 1, "text": "Tests pass now.", "status": "running"})
	h.WaitSent(harnessDM, "Tests pass now.")
	var stalls int
	for _, m := range h.SentTo(harnessDM)[dm:] {
		if strings.Contains(m, "has not moved") {
			stalls++
		}
	}
	if stalls != 1 {
		t.Errorf("the DM got the stall notice %d times: %q", stalls, h.SentTo(harnessDM)[dm:])
	}
}

// The app is pushed only for what stays a question for the owner: not for
// progress FrIDE marks as needing a reply, nor for a stall notice (#993).
func TestFrideAppPushOnlyRealQuestions(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8767"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("mini", addr, ff)
	var pushes atomic.Int32
	push := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pushes.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(push.Close)
	h.b.appPush.Lock()
	f, _, err := h.b.loadAppPush()
	if err == nil {
		f.Subscriptions = append(f.Subscriptions, webpush.Subscription{Endpoint: push.URL + "/sub"})
		err = h.b.saveAppPush(f)
	}
	h.b.appPush.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if reply := h.coreSays("fix it", step("fride_task", `{"message":"Fix issue","repos":["api"]}`)); !strings.Contains(reply, "as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": "FrIDE inbox #1 · needs your reply\nThe agent is still working; I'd resend it later.", "status": "needs_reply"})
	for _, n := range []string{"2", "3"} {
		ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": "Agent fix-1 has not moved for " + n + "h. Should I nudge it?", "status": "needs_reply"})
		time.Sleep(200 * time.Millisecond)
	}
	ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": "Which way should I fix it?", "status": "needs_reply"})
	h.WaitSent(harnessDM, "Which way should I fix it?")
	for deadline := time.Now().Add(10 * time.Second); pushes.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	if n := pushes.Load(); n != 1 {
		t.Errorf("the app got %d pushes, want 1: the real question only", n)
	}
}

// A question FrIDE asks at the end of a long report reaches the owner as
// that question alone, with the answers to tap, the report behind the
// details, and never the brief the owner wrote (FrIDE #377). A FrIDE that
// sends the short form itself is taken at its word.
func TestFrideQuestionIsShort(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8768"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("mini", addr, ff)
	brief := "Fix issue 377: " + strings.Repeat("the brief goes on and on. ", 20)
	if reply := h.coreSays("fix it", step("fride_task", `{"message":"`+brief+`","repos":["api"]}`)); !strings.Contains(reply, "as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	report := "FrIDE inbox #1 · needs your reply\nI fixed the bug. " + strings.Repeat("Every check ran and passed. ", 15) + "\n\nShould I merge PR #9 now?"
	ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": report, "status": "needs_reply"})
	h.WaitSent(harnessDM, "❓ *FrIDE #1* asks (on mini):\n\nShould I merge PR #9 now?\nYes / No\n\n"+outboundmsg.AskDetailsWhere+"\n\nAnswer here, and I'll pass it on.")

	open := func() httpapi.AppQuestion {
		t.Helper()
		w := h.Do("GET", "/api/app/questions", nil)
		var q httpapi.AppQuestions
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &q) != nil || len(q.Open) != 1 {
			t.Fatalf("GET /api/app/questions: %d %s", w.Code, w.Body.String())
		}
		return q.Open[0]
	}
	q := open()
	if q.Text != "Should I merge PR #9 now?" || !slices.Equal(q.Options, []string{"Yes", "No"}) ||
		!strings.HasPrefix(q.Details, "I fixed the bug.") || q.Context != q.Details || strings.Contains(q.Details, "the brief goes on") {
		t.Errorf("the long question in the app: %+v", q)
	}

	ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": report, "question": "Merge PR #9?", "options": []string{"Merge", "Wait"}, "details": "CI is green.", "status": "needs_reply"})
	for deadline := time.Now().Add(10 * time.Second); open().Text != "Merge PR #9?" && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	if q := open(); q.Text != "Merge PR #9?" || !slices.Equal(q.Options, []string{"Merge", "Wait"}) || q.Details != "CI is green." {
		t.Errorf("FrIDE's short form in the app: %+v", q)
	}
}

// A FrIDE thread that waits for a reply shows FrIDE's latest message in the
// app's Questions tab, also when that message asks with no question mark and
// relay kept it as progress: never the placeholder alone.
func TestFrideNeedsReplyCardShowsTheMessage(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8769"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("mini", addr, ff)
	if reply := h.coreSays("build it", step("fride_task", `{"message":"Build the pilot","repos":["api"]}`)); !strings.Contains(reply, "as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	msg := "The pilot is built: draft PR #9 is open. Decide whether to merge it and how to handle the packaging risk."
	ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": "FrIDE inbox #1 · needs your reply\n" + msg, "status": "needs_reply"})
	var q httpapi.AppQuestions
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		w := h.Do("GET", "/api/app/questions", nil)
		if q = (httpapi.AppQuestions{}); w.Code == 200 && json.Unmarshal(w.Body.Bytes(), &q) == nil && len(q.Open) == 1 && q.Open[0].Text != "FrIDE waits for your reply." {
			break
		}
	}
	if len(q.Open) != 1 || !strings.HasPrefix(q.Open[0].Text, "The pilot is built") || !strings.Contains(q.Open[0].Text+q.Open[0].Details, "packaging risk") {
		t.Fatalf("the card of a thread that needs a reply: %+v", q.Open)
	}
}

// The owner's answer in the app to what FrIDE asks goes to the brain that
// handed the work over, as a reply in WhatsApp does, not to FrIDE: "Do
// that" to "someone must update the core" reached a FrIDE with no way to
// the core, which refused it four times (FrIDE #475). The card is gone
// once answered, and back when FrIDE says more.
func TestAppAnswerToFrideGoesToTheBrain(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	prompts := filepath.Join(t.TempDir(), "prompts.log")
	setenv(t, "FRIDOLIN_FAKE_PROMPT_LOG", prompts)
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8770"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("mini", addr, ff)
	if reply := h.coreSays("build it", step("fride_task", `{"message":"Build the app","repos":["api"]}`)); !strings.Contains(reply, "as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	open := func() []httpapi.AppQuestion {
		t.Helper()
		w := h.Do("GET", "/api/app/questions", nil)
		var q httpapi.AppQuestions
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &q) != nil {
			t.Fatalf("GET /api/app/questions: %d %s", w.Code, w.Body.String())
		}
		return q.Open
	}
	ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": "PR #9 is merged. Someone with access to the core must run the update.\n\nDo you want to do that, or give the agent a route to the core?", "status": "needs_reply"})
	h.WaitFor("FrIDE's question in the app", func() bool { return len(open()) == 1 })

	if w := h.Do("POST", "/api/app/questions/fride:1", map[string]string{"answer": "Do that"}); w.Code != 200 {
		t.Fatalf("the answer: %d %s", w.Code, w.Body.String())
	}
	var got string
	h.WaitFor("the brain's run with the answer", func() bool {
		for _, p := range fakePromptsIn(t, prompts) {
			if strings.Contains(p, "Do that") {
				got = p
			}
		}
		return got != ""
	})
	for _, want := range []string{"[reply to fride: ", "FrIDE #1 asks (on mini): Do you want to do that, or give the agent a route to the core?", "must run the update"} {
		if !strings.Contains(got, want) {
			t.Errorf("the brain's prompt lacks %q:\n%s", want, got)
		}
	}
	if r := ff.Replies(1); len(r) != 0 {
		t.Errorf("FrIDE got the answer itself: %q", r)
	}
	if q := open(); len(q) != 0 {
		t.Errorf("the card after the answer: %+v", q)
	}
	if w := h.Do("GET", "/api/fride", nil); !strings.Contains(w.Body.String(), `"kind":"answer"`) {
		t.Errorf("the FrIDE page lacks the owner's answer: %s", w.Body.String())
	}

	ff.Emit(map[string]any{"event": "question", "thread_id": 1, "text": "Should I close the task?", "status": "needs_reply"})
	h.WaitFor("FrIDE's next question", func() bool { q := open(); return len(q) == 1 && q[0].Text == "Should I close the task?" })
	if w := h.Do("POST", "/api/app/questions/fride:7", map[string]string{"answer": "x"}); w.Code != 404 {
		t.Errorf("an answer to an unknown thread: %d, want 404", w.Code)
	}
}

// Work a group's brain handed over is not the owner's DM's: the answer in
// the app goes straight to FrIDE.
func TestAppAnswerToFrideOfAnotherChat(t *testing.T) {
	t.Parallel()
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "api")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8771"}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	addr := h.StartNodes()
	h.fakeFrideNode("mini", addr, ff)
	if reply := h.coreSays("build it", step("fride_task", `{"message":"Build the app","repos":["api"]}`)); !strings.Contains(reply, "as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	if err := h.b.store.SetFrideThreadChat(context.Background(), 1, "120363000000000000@g.us"); err != nil {
		t.Fatal(err)
	}
	if w := h.Do("POST", "/api/app/questions/fride:1", map[string]string{"answer": "Yes"}); w.Code != 200 {
		t.Fatalf("the answer: %d %s", w.Code, w.Body.String())
	}
	if r := ff.Replies(1); len(r) != 1 || r[0] != "Yes" {
		t.Errorf("FrIDE's replies: %q", r)
	}
}
