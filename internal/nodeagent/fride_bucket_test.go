package nodeagent

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/testutil"
)

// The node declares the buckets that are open and no others, passes on what
// a bucket takes, and refuses what would carry files out of it. News of a
// bucket names it, and one that names nonsense is refused.
func TestFrideBucketCalls(t *testing.T) {
	t.Parallel()
	c, events := startCoreWithEvents(t)
	ff := testutil.StartFakeFride(t, "api")
	work := ff.AddBucket("work", "shop")
	ff.AddBucket("Bad Name")
	a := joinNode(t, c, nodeproto.Capabilities{Host: true})
	a.FrideCheckEvery = 50 * time.Millisecond
	ctx := context.Background()
	if _, err := PairFride(ctx, FridePairOptions{Dir: a.Dir, URL: ff.URL, Code: ff.NewCode()}); err != nil {
		t.Fatal(err)
	}
	runAgent(t, a)
	buckets := func() []nodeproto.FrideBucket {
		n, err := c.svc.Registry().Get(a.ID())
		if err != nil || n.Declared.Fride == nil {
			return nil
		}
		return n.Declared.Fride.Buckets
	}
	waitFor(t, "the bucket declared", func() bool { return len(buckets()) > 0 })
	if b := buckets(); len(b) != 1 || b[0].ID != "work" || b[0].State != "awake" || !b[0].Walled || len(b[0].Repos) != 1 {
		t.Fatalf("declared: %+v", b)
	}
	in := nodeproto.FrideOn{Instance: "@work"}
	if _, err := c.svc.FrideTask(ctx, a.ID(), nodeproto.FrideTaskParams{FrideOn: in, Message: "x"}); !isCode(err, nodeproto.CodeDenied) {
		t.Fatalf("fride.task before the approval: %v", err)
	}
	approveUpd(t, c, a.ID())
	waitFor(t, "the approval to arrive", func() bool { return a.State().Approved.Fride != nil })

	work.Sleep()
	waitFor(t, "the bucket declared asleep", func() bool { b := buckets(); return len(b) == 1 && b[0].State == "asleep" })
	if _, err := c.svc.FrideStatusOn(ctx, a.ID(), "@work", 1); !isCode(err, nodeproto.CodeAsleep) {
		t.Errorf("a question to a bucket that sleeps: %v", err)
	}
	th, err := c.svc.FrideTask(ctx, a.ID(), nodeproto.FrideTaskParams{FrideOn: in, Message: "fix it", Ref: "one"})
	if err != nil || th.ThreadID != 1 || work.Message(1) != "fix it" || ff.Message(1) != "" {
		t.Fatalf("fride.task: %+v %v", th, err)
	}
	if code := work.Start(1, "fix", "feat/fix"); code != http.StatusNoContent {
		t.Fatalf("its news: %d", code)
	}
	waitFor(t, "its news at the core", func() bool { return len(events()) == 1 })
	if e := events()[0]; e.Instance != "@work" || e.Bucket != "" || e.ThreadID != 1 {
		t.Errorf("its news: %+v", e)
	}
	if code := ff.Emit(map[string]any{"event": "done", "thread_id": 1, "bucket": "../x"}); code != http.StatusBadRequest {
		t.Errorf("news of a bucket that cannot be: %d", code)
	}
	// Its login is its own: the node's FrIDE still takes work.
	work.Emit(map[string]any{"event": "failed", "thread_id": 1, "text": "Not logged in · Please run /login"})
	waitFor(t, "the failure at the core", func() bool { return len(events()) == 2 })
	if n, _ := c.svc.Registry().Get(a.ID()); n.Declared.Fride.NotLoggedIn {
		t.Error("a bucket without a login made the node's FrIDE one without")
	}

	if _, _, err := c.svc.FrideExport(ctx, a.ID(), nodeproto.FrideExportParams{FrideOn: in, TaskID: "fix"}, &bytes.Buffer{}); !isCode(err, nodeproto.CodeUnsupported) {
		t.Errorf("an export out of a bucket: %v", err)
	}
	for _, method := range []string{nodeproto.MethodFrideRead, nodeproto.MethodFrideWrite, nodeproto.MethodFrideImport, nodeproto.MethodFrideRepoNew} {
		if err := c.svc.Call(ctx, a.ID(), method, map[string]any{"instance": "@work", "name": "x"}, nil); !isCode(err, nodeproto.CodeUnsupported) {
			t.Errorf("%s for a bucket: %v", method, err)
		}
	}
	for _, name := range []string{"@", "@../work", "@Work", "@home"} {
		if _, err := c.svc.FrideTaskInfoOn(ctx, a.ID(), name, "fix"); !isCode(err, nodeproto.CodeBadRequest) && !isCode(err, nodeproto.CodeNotFound) {
			t.Errorf("a call for %q: %v", name, err)
		}
	}
	if task, err := c.svc.FrideCloseOn(ctx, a.ID(), "@work", "fix"); err != nil || task.Status != "done" {
		t.Errorf("fride.close: %+v %v", task, err)
	}
	if err := c.svc.FrideDeleteOn(ctx, a.ID(), "@work", "fix", true); err != nil {
		t.Error(err)
	}
	if there, _ := work.Task("fix"); there {
		t.Error("the task is still there after fride.delete")
	}
	ff.CloseBucket("work")
	waitFor(t, "the closed bucket gone", func() bool { return len(buckets()) == 0 })
}
