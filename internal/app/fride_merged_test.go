package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/ghapp"
	"github.com/Icewater1337/fridolin/internal/ghapp/ghapptest"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/store"
	"github.com/Icewater1337/fridolin/internal/testutil"
)

// Work a fride_task started closes by itself once its pull requests
// merged: not for an earlier task's on its branch's name, not while one is still open, its agent works or FrIDE asks;
// not when closing fails to archive it, which leaves the workspace and
// tells the chat once; then archived, removed and told, and only once.
func TestFrideClosesMergedWork(t *testing.T) {
	t.Parallel()
	optionsOf(t).waits.frideMergeCheck = time.Hour // the test runs each round
	setenv(t, "FRIDOLIN_FAKE_MCP", "[]")
	ff := testutil.StartFakeFride(t, "fridolin", "fride")
	h := newServedHarness(t, `{"nodes": {"enabled": true, "listen": "127.0.0.1:8766"}}`)
	h.AddBrain(manifest.Manifest{Notifications: manifest.NotificationsWhatsApp, ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	fake := useFakeGitHub(t, h.b.github)
	creds, err := h.b.github.client.Convert(context.Background(), ghapptest.Code)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.b.github.secrets.save(creds); err != nil {
		t.Fatal(err)
	}
	h.fakeFrideNode("laptop", h.StartNodes(), ff)
	if reply := h.coreSays("add a health endpoint", step("fride_task", `{"message":"Add a health endpoint","repos":["fridolin","fride"]}`)); !strings.Contains(reply, "Handed to FrIDE on laptop as FrIDE #1") {
		t.Fatalf("fride_task:\n%s", reply)
	}
	ff.Start(1, "health", "feat/health")
	thread := func() store.FrideThread {
		th, err := h.b.store.GetFrideThread(context.Background(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return th
	}
	h.WaitFor("FrIDE #1 on task health", func() bool { return thread().TaskID == "health" })
	round := func() { h.b.fride.closeMerged() }
	open := func(why string) {
		t.Helper()
		round()
		if th := thread(); th.State != store.FrideSent {
			t.Fatalf("closed %s: %s", why, th.State)
		}
		if exists, _ := ff.Task("health"); !exists {
			t.Fatalf("the workspace went %s", why)
		}
	}
	opened := time.Now().UTC().Add(time.Minute).Format(time.RFC3339)
	merged := `[{"number":4,"state":"closed","created_at":"` + opened + `","merged_at":"` + opened + `","html_url":"https://github.com/you/fridolin/pull/4"}]`

	open("with no pull request")
	// An earlier task's pull request from a branch of the same name.
	fake.SetPulls("you/fridolin", "feat/health", `[{"number":1,"state":"closed","created_at":"2020-01-01T00:00:00Z","merged_at":"2020-01-02T00:00:00Z"}]`)
	open("with only an earlier task's merged pull request")
	fake.SetPulls("you/fridolin", "feat/health", merged)
	fake.SetPulls("you/fride", "feat/health", `[{"number":2,"state":"open","created_at":"`+opened+`","merged_at":null}]`)
	open("with a pull request still open")
	fake.SetPulls("you/fride", "feat/health", `[{"number":2,"state":"closed","created_at":"`+opened+`","merged_at":null}]`)
	ff.SetAgent("health", true, false)
	open("while its agent works")
	ff.SetAgent("health", true, true) // at its prompt: idle
	asks := thread()
	asks.FrideStatus = "needs_reply"
	if err := h.b.store.SaveFrideThread(context.Background(), asks); err != nil {
		t.Fatal(err)
	}
	open("while FrIDE asks")
	asks.FrideStatus = "active"
	if err := h.b.store.SaveFrideThread(context.Background(), asks); err != nil {
		t.Fatal(err)
	}

	ff.BreakExport("health", true)
	open("with an archive cut off")
	open("with an archive cut off, again")
	failed := 0
	for _, m := range h.SentTo(harnessDM) {
		if strings.Contains(m, "its pull requests merged, but closing it failed") {
			failed++
		}
	}
	if failed != 1 {
		t.Errorf("the failure was told %d times", failed)
	}

	ff.BreakExport("health", false)
	round()
	h.WaitSent(harnessDM, "📦 *FrIDE #1* closed by itself: its pull requests merged (https://github.com/you/fridolin/pull/4). Closed task health on laptop (branch feat/health).")
	if th := thread(); th.State != store.FrideClosed || th.Archive != "vault/workspaces/health.fride.tar.gz" {
		t.Errorf("FrIDE #1: %s %q", th.State, th.Archive)
	}
	checkBundle(t, filepath.Join(h.DataDir(), "vault", "workspaces", "health.fride.tar.gz"))
	if exists, _ := ff.Task("health"); exists {
		t.Error("the workspace is still on the laptop")
	}
	asked := fake.PullsCalls()
	round()
	if fake.PullsCalls() != asked || strings.Count(strings.Join(h.SentTo(harnessDM), "\n"), "closed by itself") != 1 {
		t.Error("a closed thread was looked at again")
	}
	if live := fake.Live(); len(live) != 0 {
		t.Errorf("tokens left unrevoked: %v", live)
	}
	// fride_close after it is the no-op it was.
	if reply := h.coreSays("close it", step("fride_close", `{"thread":1}`)); !strings.Contains(reply, "FrIDE #1 is closed already") {
		t.Errorf("fride_close:\n%s", reply)
	}
}

// mergedPulls: one merged at least, none open.
func TestMergedPulls(t *testing.T) {
	t.Parallel()
	at := time.Now()
	m := ghapp.PullRequest{State: "closed", MergedAt: &at, URL: "m"}
	closed := ghapp.PullRequest{State: "closed"}
	open := ghapp.PullRequest{State: "open"}
	for _, c := range []struct {
		prs  []ghapp.PullRequest
		want bool
	}{
		{nil, false},
		{[]ghapp.PullRequest{closed}, false},
		{[]ghapp.PullRequest{m, open}, false},
		{[]ghapp.PullRequest{m}, true},
		{[]ghapp.PullRequest{m, m}, true},
		{[]ghapp.PullRequest{closed, m}, true},
	} {
		if _, got := mergedPulls(c.prs); got != c.want {
			t.Errorf("%+v: %v, want %v", c.prs, got, c.want)
		}
	}
}
