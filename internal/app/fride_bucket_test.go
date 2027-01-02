package app

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/ghapp/ghapptest"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/testutil"
)

// bucketHarness is a core with one node, laptop, whose FrIDE has the open
// bucket work with the repositories shop and fride.
func bucketHarness(t *testing.T) (h *harness, ff, work *testutil.FakeFride, node bucketNode) {
	t.Helper()
	optionsOf(t).waits.frideRetry = 100 * time.Millisecond
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff = testutil.StartFakeFride(t, "api")
	work = ff.AddBucket("work", "shop", "fride")
	h = newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}, "fride": {"news": "all"}}`)
	h.AddBrain(manifest.Manifest{Notifications: manifest.NotificationsWhatsApp, ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	node.id, node.dir, node.stop = h.stoppableFrideNode("laptop", h.StartNodes(), ff)
	h.WaitFor("the bucket work", func() bool { return len(h.b.fride.openBuckets()["work"]) == 1 })
	return h, ff, work, node
}

// bucketNode is the node of bucketHarness: stop takes it offline.
type bucketNode struct {
	id, dir string
	stop    func()
}

// Work in a bucket: handed over, asked about, answered and closed in the
// bucket, which wakes for work and not for a question; nothing of it comes
// to the vault, and nothing of it is in the node's own FrIDE.
func TestFrideBucket(t *testing.T) {
	t.Parallel()
	h, ff, work, _ := bucketHarness(t)

	work.Sleep()
	reply := h.coreSays("fix the basket", step("fride_task", `{"message":"Fix the basket","bucket":"work","repos":["shop"]}`))
	if !strings.Contains(reply, "Handed to FrIDE on laptop, bucket work as FrIDE #1") || work.Asleep() {
		t.Fatalf("fride_task:\n%s", reply)
	}
	if work.Message(1) == "" || ff.Message(1) != "" {
		t.Errorf("the message went to FrIDE's own inbox (%q), not to the bucket's (%q)", ff.Message(1), work.Message(1))
	}
	if code := work.Ask(1, "Which basket?"); code != http.StatusNoContent {
		t.Fatalf("the webhook answered %d", code)
	}
	h.WaitSent(harnessDM, "❓ *FrIDE #1* asks (on laptop, bucket work):\n\nWhich basket?")

	// Asleep, a question is answered from what it said last.
	work.Sleep()
	reply = h.coreSays("how is it?", step("fride_status", `{"thread":1}`))
	if !strings.Contains(reply, "the bucket sleeps") || !strings.Contains(reply, "Which basket?") || !strings.Contains(reply, `"bucket": "work"`) || !work.Asleep() {
		t.Errorf("fride_status of a bucket that sleeps:\n%s", reply)
	}
	reply = h.coreSays("the red one", step("fride_reply", `{"thread":1,"text":"the red one"}`))
	if !strings.Contains(reply, "Passed on to FrIDE #1 on laptop, bucket work") || !slices.Equal(work.Replies(1), []string{"the red one"}) {
		t.Errorf("fride_reply:\n%s", reply)
	}
	work.Start(1, "basket", "feat/basket")
	h.WaitSent(harnessDM, "🛠️ *FrIDE #1* started on laptop, bucket work: task basket, branch feat/basket.")

	reply = h.coreSays("move it", step("fride_move", `{"thread":1,"node":"laptop"}`))
	if !strings.Contains(reply, "a bucket's work does not move") {
		t.Errorf("fride_move:\n%s", reply)
	}

	work.Sleep()
	reply = h.coreSays("close it", step("fride_close", `{"thread":1}`))
	if !strings.Contains(reply, "Closed task basket on laptop, bucket work (branch feat/basket).") || !strings.Contains(reply, "the bucket keeps a copy for 30 days") {
		t.Errorf("fride_close:\n%s", reply)
	}
	if there, _ := work.Task("basket"); there {
		t.Error("the closed task is still in the bucket")
	}
	if left, _ := filepath.Glob(filepath.Join(h.DataDir(), "vault", "workspaces", "*")); len(left) > 0 {
		t.Errorf("the vault has files of the bucket: %v", left)
	}
	for _, c := range ff.Calls() {
		if strings.Contains(c, "export") || strings.Contains(c, "buckets/") && strings.Contains(c, "import") {
			t.Errorf("the node asked FrIDE for %s", c)
		}
	}
}

// What the core refuses: a bucket that is not open, one it cannot tell
// apart, a repository the bucket does not have, and a place given twice.
func TestFrideBucketRefusals(t *testing.T) {
	t.Parallel()
	h, ff, work, _ := bucketHarness(t)
	for args, want := range map[string]string{
		`{"message":"x","bucket":"home"}`:                   `there is no FrIDE bucket "home" that is open to fridolin: open are work (on laptop; repos shop, fride)`,
		`{"message":"x","bucket":"../x"}`:                   "a bucket's name is",
		`{"message":"x","bucket":"work","instance":"acme"}`: "give bucket or instance, not both",
		`{"message":"x","instance":"@work"}`:                "name a bucket with bucket",
		`{"message":"x","bucket":"work","node":"nowhere"}`:  "it is on laptop",
	} {
		if reply := h.coreSays("x", step("fride_task", args)); !strings.Contains(reply, want) {
			t.Errorf("fride_task %s:\n%s\nwant %s", args, reply, want)
		}
	}
	reply := h.coreSays("x", step("fride_task", `{"message":"x","bucket":"work","repos":["api"]}`))
	if !strings.Contains(reply, "FrIDE #1 waits: the bucket work cannot take it now (it does not have api") {
		t.Errorf("a repository the bucket does not have:\n%s", reply)
	}
	if work.Message(1) != "" || ff.Message(1) != "" {
		t.Error("work went out that should wait")
	}

	// A second machine with a bucket of the same name is another place.
	mini := testutil.StartFakeFride(t, "api")
	theirs := mini.AddBucket("work", "shop", "fride")
	h.fakeFrideNode("mini", h.b.nodes.Addr(), mini)
	h.WaitFor("two buckets work", func() bool { return len(h.b.fride.openBuckets()["work"]) == 2 })
	if reply := h.coreSays("x", step("fride_task", `{"message":"x","bucket":"work"}`)); !strings.Contains(reply, "more than one machine has a bucket work: laptop and mini. Say which one (node)") {
		t.Errorf("two buckets of one name:\n%s", reply)
	}
	if reply := h.coreSays("x", step("fride_task", `{"message":"Hello mini","bucket":"work","node":"mini"}`)); !strings.Contains(reply, "on mini, bucket work") || !strings.Contains(theirs.Message(1), "Hello mini") {
		t.Errorf("a bucket of the named machine:\n%s", reply)
	}

	// Closed by its owner, the bucket's work is out of reach, and its news
	// that comes late is the core's to hear still.
	mini.CloseBucket("work")
	h.WaitFor("mini's bucket closed", func() bool { return len(h.b.fride.openBuckets()["work"]) == 1 })
	if reply := h.coreSays("x", step("fride_reply", `{"thread":2,"text":"go on"}`)); !strings.Contains(reply, "the bucket work on mini is not open to fridolin") {
		t.Errorf("a reply into a closed bucket:\n%s", reply)
	}
}

// A bucket's work on a node that is offline stays there, and one that is
// closed meanwhile is closed there once the node is back, without an
// archive.
func TestFrideBucketOfflineNode(t *testing.T) {
	t.Parallel()
	h, _, work, node := bucketHarness(t)
	h.coreSays("fix it", step("fride_task", `{"message":"Fix it","bucket":"work"}`))
	work.Start(1, "fix", "feat/fix")
	h.WaitSent(harnessDM, "🛠️ *FrIDE #1* started on laptop, bucket work")
	node.stop()
	h.WaitFor("laptop offline", func() bool { return h.b.fride.unreachableOn(node.id, "@work") != "" })
	h.b.fride.failover()
	if th, err := h.b.store.GetFrideThread(t.Context(), 1); err != nil || th.Node == "" || th.Instance != "@work" {
		t.Fatalf("the work left its bucket: %+v %v", th, err)
	}
	if reply := h.coreSays("close it", step("fride_close", `{"thread":1}`)); !strings.Contains(reply, "kept in the bucket for 30 days") {
		t.Errorf("closing it while laptop is offline:\n%s", reply)
	}
	h.runFakeAgent(node.dir)
	h.WaitFor("the task closed in the bucket", func() bool { there, _ := work.Task("fix"); return !there })
	if _, err := os.Stat(filepath.Join(h.DataDir(), "vault", "workspaces", "fix.fride.tar.gz")); err == nil {
		t.Error("the vault has the bucket's workspace")
	}
}

// Work for a bucket that does not start waits, without asking it again and
// again, and goes once it starts.
func TestFrideBucketWaits(t *testing.T) {
	t.Parallel()
	h, ff, work, _ := bucketHarness(t)
	work.SetCanStart(false)
	if reply := h.coreSays("fix it", step("fride_task", `{"message":"Fix it","bucket":"work"}`)); !strings.Contains(reply, "FrIDE #1 waits: the bucket work cannot take it now") || !strings.Contains(reply, "not enough memory") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	tries := func() (n int) {
		for _, c := range ff.Calls() {
			if c == "POST /api/companion/buckets/work/tasks" {
				n++
			}
		}
		return n
	}
	time.Sleep(500 * time.Millisecond) // several rounds of the queue
	if n := tries(); n != 1 {
		t.Errorf("a bucket that does not start was asked %d times", n)
	}
	work.SetCanStart(true)
	h.b.fride.mu.Lock()
	clear(h.b.fride.bucketFailed) // as after frideInstanceBackoff
	h.b.fride.mu.Unlock()
	h.WaitSent(harnessDM, "🛠️ *FrIDE #1* went to laptop, bucket work now.")
	if !strings.Contains(work.Message(1), "Fix it") {
		t.Errorf("the bucket got %q", work.Message(1))
	}
}

// Merged work in a bucket closes by itself too: the bucket is not woken to
// look, only to close.
func TestFrideBucketClosesMergedWork(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideMergeCheck = time.Hour // the test runs each round
	h, _, work, _ := bucketHarness(t)
	fake := useFakeGitHub(t, h.b.github)
	creds, err := h.b.github.client.Convert(t.Context(), ghapptest.Code)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.github.secrets.save(creds); err != nil {
		t.Fatal(err)
	}
	h.coreSays("fix it", step("fride_task", `{"message":"Fix it","bucket":"work","repos":["fride"]}`))
	work.Start(1, "fix", "feat/fix")
	h.WaitSent(harnessDM, "🛠️ *FrIDE #1* started on laptop, bucket work")
	work.Sleep()
	h.b.fride.closeMerged()
	if there, _ := work.Task("fix"); !there || !work.Asleep() {
		t.Fatalf("with no pull request: the task is there %v, the bucket sleeps %v", there, work.Asleep())
	}
	at := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	fake.SetPulls("you/fride", "feat/fix", `[{"number":4,"state":"closed","created_at":"`+at+`","merged_at":"`+at+`","html_url":"https://github.com/you/fride/pull/4"}]`)
	h.b.fride.closeMerged()
	h.WaitSent(harnessDM, "📦 *FrIDE #1* closed by itself: its pull requests merged (https://github.com/you/fride/pull/4). Closed task fix on laptop, bucket work (branch feat/fix).")
	if there, _ := work.Task("fix"); there {
		t.Error("the merged task is still in the bucket")
	}
}
