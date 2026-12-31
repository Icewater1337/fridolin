package gitrepo

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// world is an engine behind a small HTTP server, a folder as the original
// and git clients that use them.
type world struct {
	t   *testing.T
	e   *Engine
	dir string
	url string

	mu      sync.Mutex
	now     time.Time
	spec    Spec
	updates []Update
}

const home = "@example.org"

func newWorld(t *testing.T, linked bool) *world {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	w := &world{t: t, dir: t.TempDir(), now: time.Now(), spec: Spec{Name: "proj"}}
	e, err := New(Options{Root: filepath.Join(w.dir, "server"), FileOriginals: true, Logf: t.Logf, Now: func() time.Time {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.now
	}})
	if err != nil {
		t.Fatal(err)
	}
	w.e = e
	srv := httptest.NewServer(w)
	t.Cleanup(srv.Close)
	w.url = srv.URL + "/proj.git"
	if linked {
		w.git(w.dir, "init", "-q", "--bare", "-b", "main", "original.git")
		w.set(func(s *Spec) { s.Upstream = &Upstream{URL: "file://" + filepath.ToSlash(w.original())} })
		w.clone("colleague", w.original())
		w.commit("colleague", "README", "hello\n", "first")
		w.git(w.at("colleague"), "push", "-q", "origin", "main")
	}
	w.do(Op{Kind: OpCreate})
	if linked {
		w.sync()
	}
	return w
}

// repo is the repository's folder on the server.
func (w *world) repo() string {
	dir, err := w.e.dir("proj")
	if err != nil {
		w.t.Fatal(err)
	}
	return dir
}

func (w *world) original() string { return w.at("original.git") }

func (w *world) at(p string) string { return filepath.Join(w.dir, p) }

func (w *world) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			w.t.Error(err)
			return
		}
		body = z
	}
	op := Op{Kind: OpServe, Protocol: r.Header.Get("Git-Protocol"), Service: filepath.Base(r.URL.Path)}
	kind := "result"
	if op.Service == "refs" {
		op.Kind, op.Service, kind = OpAdvertise, r.URL.Query().Get("service"), "advertisement"
	}
	rw.Header().Set("Content-Type", "application/x-"+op.Service+"-"+kind)
	if op.Kind == OpAdvertise && !strings.Contains(op.Protocol, "version=2") {
		_, _ = io.WriteString(rw, map[string]string{UploadPack: "001e# service=git-upload-pack\n0000", ReceivePack: "001f# service=git-receive-pack\n0000"}[op.Service])
	}
	w.mu.Lock()
	op.Spec = w.spec
	w.mu.Unlock()
	res, err := w.e.Do(r.Context(), op, body, rw)
	if err != nil {
		w.t.Logf("%s %s: %v", op.Kind, op.Service, err)
	}
	if op.Service == ReceivePack && op.Kind == OpServe {
		w.mu.Lock()
		w.updates = res.Updates
		w.mu.Unlock()
	}
}

// set changes what the core says about the repository.
func (w *world) set(f func(s *Spec)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f(&w.spec)
}

// pushed is what the last push did.
func (w *world) pushed() []Update {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.updates
}

// later moves the clock on, past what a sync before keeps fresh.
func (w *world) later(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(d)
}

func (w *world) try(op Op) (Result, error) {
	op.Spec = w.spec
	return w.e.Do(context.Background(), op, nil, nil)
}

func (w *world) do(op Op) Result {
	w.t.Helper()
	r, err := w.try(op)
	if err != nil {
		w.t.Fatalf("%s: %v", op.Kind, err)
	}
	return r
}

func (w *world) sync() *SyncResult {
	w.t.Helper()
	return w.do(Op{Kind: OpSync}).Sync
}

func (w *world) tryGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") }),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
		"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a"+home, "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a"+home)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (w *world) git(dir string, args ...string) string {
	w.t.Helper()
	out, err := w.tryGit(dir, args...)
	if err != nil {
		w.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (w *world) clone(name, url string) {
	w.t.Helper()
	w.git(w.dir, "clone", "-q", url, name)
	w.git(w.at(name), "checkout", "-q", "-B", "main")
}

func (w *world) commit(clone, file, content, msg string) string {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.at(clone), file), []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
	w.git(w.at(clone), "add", file)
	w.git(w.at(clone), "commit", "-q", "-m", msg)
	return w.git(w.at(clone), "rev-parse", "HEAD")
}

// here and there are a branch's commit on the server and in the original.
func (w *world) here(branch string) string {
	out, _ := w.tryGit(w.repo(), "rev-parse", "--verify", "-q", "refs/heads/"+branch)
	return out
}

func (w *world) there(branch string) string {
	out, _ := w.tryGit(w.original(), "rev-parse", "--verify", "-q", "refs/heads/"+branch)
	return out
}

func (w *world) both(branch, want string) {
	w.t.Helper()
	if h, o := w.here(branch), w.there(branch); h != want || o != want {
		w.t.Fatalf("%s: here %q, original %q, want %q", branch, h, o, want)
	}
}

// refusedPush pushes args from clone and wants git to fail, saying want.
func (w *world) refusedPush(clone, want string, args ...string) {
	w.t.Helper()
	out, err := w.tryGit(w.at(clone), append([]string{"push"}, args...)...)
	if err == nil || !strings.Contains(out, want) {
		w.t.Fatalf("push %v: %v, want a refusal with %q:\n%s", args, err, want, out)
	}
}

func (w *world) down(f func()) {
	w.t.Helper()
	if err := os.Rename(w.original(), w.original()+".away"); err != nil {
		w.t.Fatal(err)
	}
	w.later(2 * time.Minute)
	f()
	if err := os.Rename(w.original()+".away", w.original()); err != nil {
		w.t.Fatal(err)
	}
	w.later(2 * time.Minute)
}

func TestLocalRepository(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.clone("mine", w.url)
	// Larger than git's buffer for posts, so that it sends it in chunks.
	big := make([]byte, 3<<20)
	_, _ = rand.NewChaCha8([32]byte{}).Read(big)
	if err := os.WriteFile(filepath.Join(w.at("mine"), "big"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	w.git(w.at("mine"), "add", "big")
	w.git(w.at("mine"), "config", "http.postBuffer", "65536")
	c1 := w.commit("mine", "a", "1\n", "one")
	w.git(w.at("mine"), "tag", "-a", "-m", "v1", "v1")
	w.git(w.at("mine"), "push", "-q", "origin", "main", "v1")
	if got := w.here("main"); got != c1 {
		t.Fatalf("main is %q, want %q", got, c1)
	}
	if u := w.pushed(); len(u) != 2 || u[0].Where != Here || u[0].Refused != "" {
		t.Fatalf("updates = %+v", u)
	}
	w.clone("other", w.url)
	if got := w.git(w.at("other"), "rev-parse", "HEAD"); got != c1 {
		t.Fatalf("cloned %q, want %q", got, c1)
	}
	w.refusedPush("mine", "only branches and tags", "origin", "main:refs/pull/1/head")
	w.refusedPush("mine", "it cannot be removed", "origin", ":main")
	w.refusedPush("mine", "", "origin", "main:refs/seen/heads/main")
	w.git(w.at("mine"), "push", "-q", "origin", "main:feature/a")
	w.git(w.at("mine"), "push", "-q", "origin", ":feature/a")
	info := w.do(Op{Kind: OpList}).Repos
	if len(info) != 1 || info[0].Name != "proj" || info[0].Branches != 1 || info[0].Tags != 1 || info[0].Head != "main" || info[0].Bytes < 1<<20 || info[0].Digest == "" || info[0].Last.IsZero() {
		t.Fatalf("list = %+v", info)
	}
	if out := w.git(w.at("mine"), "ls-remote", "origin"); strings.Contains(out, "refs/gone") {
		t.Fatalf("a client sees refs/gone:\n%s", out)
	}
	if _, err := w.try(Op{Kind: OpCreate}); AsError(err).Code != CodeExists {
		t.Fatalf("creating it twice: %v", err)
	}
	w.do(Op{Kind: OpCreate, Replace: true})
	if d, _ := os.ReadDir(w.e.trashDir()); len(d) != 1 || w.here("main") != "" {
		t.Fatalf("creating it in the place of one: trash = %v, main = %q", d, w.here("main"))
	}
}

// A tag that is another one on each side moves on neither, whichever
// commit is the later one, and the conflict can be ended.
func TestATagOnBothSides(t *testing.T) {
	t.Parallel()
	for _, how := range []string{ResolveTheirs, ResolveBranch} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, true)
			w.clone("mine", w.url)
			first := w.here("main")
			later := w.commit("mine", "a", "1\n", "mine")
			w.git(w.at("mine"), "push", "-q", "origin", "main")
			// As in a repository that had them before it was linked.
			w.git(w.repo(), "tag", "-a", "-m", "ours", "v1", later)
			w.git(w.repo(), "tag", "-a", "-m", "ours", "v2", first)
			w.git(w.repo(), "tag", "file", "main:README")
			w.git(w.at("colleague"), "fetch", "-q")
			w.git(w.at("colleague"), "tag", "-a", "-m", "theirs", "v1", first)
			w.git(w.at("colleague"), "tag", "-a", "-m", "theirs", "v2", later)
			w.git(w.at("colleague"), "tag", "file", first)
			w.git(w.at("colleague"), "push", "-q", "origin", "v1", "v2", "file")
			tag := func(dir, name string) string { return w.git(dir, "rev-parse", "refs/tags/"+name) }
			ours, theirs := map[string]string{}, map[string]string{}
			for _, n := range []string{"v1", "v2", "file"} {
				ours[n], theirs[n] = tag(w.repo(), n), tag(w.original(), n)
			}
			if r := w.sync(); len(r.Conflicts) != 3 || len(r.Sent) != 0 || r.Changed != 0 {
				t.Fatalf("sync = %+v", r)
			}
			for n := range ours {
				if tag(w.repo(), n) != ours[n] || tag(w.original(), n) != theirs[n] {
					t.Fatalf("%s moved", n)
				}
			}
			if how == ResolveBranch {
				if _, err := w.try(Op{Kind: OpResolve, Ref: "refs/tags/file", How: how}); err == nil || !strings.Contains(err.Error(), "names no commit") {
					t.Fatalf("a file as a branch: %v", err)
				}
			}
			w.do(Op{Kind: OpResolve, Ref: "refs/tags/file", How: ResolveTheirs})
			w.do(Op{Kind: OpResolve, Ref: "refs/tags/v2", How: how})
			after := w.do(Op{Kind: OpResolve, Ref: "refs/tags/v1", How: how}).Sync
			if after.Say() != "" {
				t.Fatalf("after: %+v", after)
			}
			for n := range ours {
				if tag(w.repo(), n) != theirs[n] || tag(w.original(), n) != theirs[n] {
					t.Errorf("%s is not theirs on both sides", n)
				}
				w.git(w.repo(), "cat-file", "-e", ours[n])
			}
			if how == ResolveTheirs {
				if b := "kept/v1-" + short(ours["v1"]); w.here(b) != later || w.there(b) != "" {
					t.Error("the commit from here is not kept, or not only here")
				}
			} else {
				w.both("v1-fridolin-"+short(ours["v1"]), later)
			}
		})
	}
}

// A look at the original that took too long is not tried again by the next
// request.
func TestAStalledLook(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.later(time.Hour)
	w.e.serveSync = 20 * time.Millisecond
	release, err := w.e.hold(context.Background(), "proj") // as an exchange that hangs does
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	w.e.freshen(context.Background(), w.spec)
	w.e.serveSync = time.Hour
	w.later(syncDown / 2)
	done := make(chan struct{})
	go func() { defer close(done); w.e.freshen(context.Background(), w.spec) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the next request waits again")
	}
}

func TestThePushGoesToTheOriginalFirst(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.clone("mine", w.url)
	c := w.commit("mine", "a", "1\n", "mine")
	out := w.git(w.at("mine"), "push", "origin", "main", "main:feature/x")
	if !strings.Contains(out, "Sent on to") {
		t.Errorf("the push does not say it was sent on:\n%s", out)
	}
	w.both("main", c)
	w.both("feature/x", c)
	if u := w.pushed(); len(u) != 2 || u[0].Where != SentOn {
		t.Fatalf("updates = %+v", u)
	}

	// The original says no: nothing is kept here.
	hook := filepath.Join(w.original(), "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho main is protected >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	w.commit("mine", "a", "2\n", "more")
	w.refusedPush("mine", "main is protected", "origin", "main")
	w.both("main", c)
	if u := w.pushed(); len(u) != 1 || u[0].Refused == "" || u[0].Where != "" {
		t.Fatalf("updates = %+v", u)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}

	// A branch removed here goes there too.
	w.git(w.at("mine"), "push", "-q", "origin", ":feature/x")
	w.both("feature/x", "")
	if r := w.sync(); r.Changed != 0 || r.Say() != "" {
		t.Fatalf("after all that: %+v", r)
	}
}

func TestWhatOthersPushComesBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.clone("mine", w.url)
	theirs := w.commit("colleague", "b", "1\n", "theirs")
	w.git(w.at("colleague"), "push", "-q", "origin", "main", "main:shared")

	// Within the moment the last look stays fresh, a push does not know.
	w.later(-time.Second)
	st, now := w.e.state("proj"), w.e.now()
	w.e.mu.Lock()
	st.syncedAt = now
	w.e.mu.Unlock()
	w.commit("mine", "a", "1\n", "mine")
	w.refusedPush("mine", "it has commits there that you do not have", "origin", "main")
	if w.there("main") != theirs {
		t.Fatal("the colleague's commit is gone")
	}
	// The refusal made the next fetch look.
	w.git(w.at("mine"), "pull", "-q", "--rebase", "origin", "main")
	w.git(w.at("mine"), "push", "-q", "origin", "main")
	w.both("main", w.git(w.at("mine"), "rev-parse", "HEAD"))
	w.both("shared", theirs)

	// They remove a branch, and rewrite another.
	w.git(w.at("colleague"), "push", "-q", "origin", ":shared", "main:draft")
	w.sync()
	w.both("shared", "")
	w.both("draft", theirs)
	w.git(w.at("colleague"), "commit", "-q", "--amend", "-m", "again")
	w.git(w.at("colleague"), "push", "-q", "-f", "origin", "main:draft")
	if r := w.sync(); r.Changed != 1 || len(r.Conflicts) != 0 {
		t.Fatalf("sync = %+v", r)
	}
	w.both("draft", w.git(w.at("colleague"), "rev-parse", "HEAD"))
}

func TestTheOriginalIsAway(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.clone("mine", w.url)
	first := w.here("main")
	w.git(w.at("mine"), "push", "-q", "origin", "main:old")
	c := w.commit("mine", "a", "1\n", "mine")
	w.down(func() {
		w.refusedPush("mine", "does not answer", "origin", "main")
		if out := w.git(w.at("mine"), "push", "origin", "main:feature/x"); !strings.Contains(out, "goes on once it does") {
			t.Errorf("the push does not say it waits:\n%s", out)
		}
		w.refusedPush("mine", "does not answer", "origin", ":old")
		// One that never got there can go.
		w.git(w.at("mine"), "push", "-q", "origin", "main:typo")
		w.git(w.at("mine"), "push", "-q", "origin", ":typo")
		if r := w.sync(); r.Unreachable == "" || len(r.Waiting) != 1 || r.Waiting[0].Ref != "refs/heads/feature/x" {
			t.Errorf("sync = %+v", r)
		}
		w.clone("offline", w.url)
	})
	if w.here("feature/x") != c || w.here("main") != first {
		t.Fatal("the wrong things are kept")
	}
	if r := w.sync(); len(r.Sent) != 1 || r.Unreachable != "" || len(r.Waiting) != 0 {
		t.Fatalf("sync = %+v", r)
	}
	w.both("feature/x", c)
}

func TestBothSidesChanged(t *testing.T) {
	t.Parallel()
	for _, how := range []string{ResolveTheirs, ResolveBranch} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, true)
			w.clone("mine", w.url)
			w.git(w.at("mine"), "push", "-q", "origin", "main:feature")
			mine := w.commit("mine", "a", "1\n", "mine")
			w.down(func() { w.git(w.at("mine"), "push", "-q", "origin", "main:feature") })
			theirs := w.commit("colleague", "b", "1\n", "theirs")
			w.git(w.at("colleague"), "push", "-q", "origin", "main:feature")

			r := w.sync()
			if len(r.Conflicts) != 1 || r.Conflicts[0] != (Conflict{Ref: "refs/heads/feature", Here: mine, There: theirs}) {
				t.Fatalf("sync = %+v", r)
			}
			if w.here("feature") != mine || w.there("feature") != theirs {
				t.Fatal("a side moved by itself")
			}
			w.commit("mine", "a", "2\n", "mine too")
			w.refusedPush("mine", "has changed on the original too", "origin", "main:feature", "main:other")
			w.refusedPush("mine", "has changed on the original too", "origin", ":feature")
			if w.here("other") != "" || w.there("feature") != theirs {
				t.Fatal("a push went past the conflict")
			}
			// However often it looks, and whether or not it can.
			for range 2 {
				w.later(time.Minute)
				if r := w.sync(); len(r.Conflicts) != 1 || w.here("feature") != mine || w.there("feature") != theirs {
					t.Fatalf("looking again: %+v", r)
				}
			}
			w.down(func() {
				if r := w.sync(); len(r.Conflicts) != 1 || r.Unreachable == "" {
					t.Fatalf("while it is away: %+v", r)
				}
			})
			after := w.do(Op{Kind: OpResolve, Ref: "refs/heads/feature", How: how}).Sync
			if after.Say() != "" {
				t.Fatalf("after: %+v", after)
			}
			w.both("feature", theirs)
			kept, sent := "kept/feature-"+short(mine), "feature-fridolin-"+short(mine)
			if how == ResolveTheirs {
				if w.here(kept) != mine || w.there(kept) != "" {
					t.Fatal("the commits from here are not kept, or not only here")
				}
			} else {
				w.both(sent, mine)
			}
			if _, err := w.try(Op{Kind: OpResolve, Ref: "refs/heads/feature", How: how}); AsError(err).Code != CodeNotFound {
				t.Fatalf("resolving it twice: %v", err)
			}
		})
	}
}

func TestAnotherOriginal(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.clone("mine", w.url)
	c := w.commit("mine", "a", "1\n", "mine")
	w.git(w.at("mine"), "push", "-q", "origin", "main", "main:feature")
	// The next one is empty: it gets everything, and nothing goes here.
	w.git(w.dir, "init", "-q", "--bare", "-b", "main", "second.git")
	first := *w.spec.Upstream
	w.set(func(s *Spec) { s.Upstream = &Upstream{URL: "file://" + filepath.ToSlash(w.at("second.git"))} })
	if r := w.sync(); len(r.Sent) != 2 || r.Changed != 0 {
		t.Fatalf("sync = %+v", r)
	}
	if got := w.git(w.at("second.git"), "rev-parse", "feature"); got != c || w.here("feature") != c {
		t.Fatalf("feature: %q there, %q here, want %q", got, w.here("feature"), c)
	}
	// Back at the first one, no token to be had: a branch waits.
	first.Down = "no token"
	w.set(func(s *Spec) { s.Upstream = &first })
	w.later(time.Hour)
	w.commit("mine", "a", "2\n", "more")
	w.git(w.at("mine"), "push", "-q", "origin", "main:feature")
	w.refusedPush("mine", "now (no token)", "origin", "main")
	if r := w.sync(); r.Unreachable != "no token" || len(r.Waiting) != 1 {
		t.Fatalf("sync = %+v", r)
	}
}

func TestBranchesThatStay(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.set(func(s *Spec) { s.Keep, s.Checks = []string{"wip/*", "scratch"}, Checks{Words: []string{"hush"}} })
	w.clone("mine", w.url)
	c := w.commit("mine", "a", "hush\n", "mine")
	w.git(w.at("mine"), "push", "-q", "origin", "main:wip/a/b", "main:scratch")
	w.sync()
	for _, b := range []string{"wip/a/b", "scratch"} {
		if w.here(b) != c || w.there(b) != "" {
			t.Fatalf("%s: here %q, original %q", b, w.here(b), w.there(b))
		}
	}
	// What a branch that stays brought is still checked when it goes.
	w.refusedPush("mine", `a has the word "hush"`, "origin", "main:feature")
}

func TestChecks(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.set(func(s *Spec) {
		s.Checks = Checks{Emails: []string{"*@example.com"}, AllowEmails: []string{"bot@example.com"}, Words: []string{"Acme Corp"}, Secrets: true}
	})
	w.clone("mine", w.url)
	mine := w.at("mine")
	start := w.here("main")
	reset := func() { w.git(mine, "reset", "-q", "--hard", start) }

	w.git(mine, "commit", "-q", "--allow-empty", "--author", "Me <me@example.com>", "-m", "x")
	w.refusedPush("mine", "its author is me@example.com", "origin", "main")
	reset()
	w.git(mine, "commit", "-q", "--allow-empty", "--author", "Bot <bot@example.com>", "-m", "x")
	w.git(mine, "push", "-q", "origin", "main")
	start = w.here("main")
	w.git(mine, "commit", "-q", "--allow-empty", "-m", "x\n\nCo-Authored-By: Me <ME@Example.com>") // personal-data:ignore (a made-up address)
	w.refusedPush("mine", "its message names ME@Example.com", "origin", "main")                    // personal-data:ignore (a made-up address)
	reset()
	w.commit("mine", "notes", "for ACME corp\n", "x")
	w.refusedPush("mine", `notes has the word "Acme Corp"`, "origin", "main")
	w.git(mine, "rm", "-q", "notes")
	w.git(mine, "commit", "-q", "-m", "gone again")
	w.refusedPush("mine", `notes has the word "Acme Corp"`, "origin", "main") // still in the history
	reset()
	w.commit("mine", "Acme Corp.txt", "x\n", "x")
	w.refusedPush("mine", "the name of", "origin", "main")
	reset()
	key := "ghp_" + strings.Repeat("a1B2", 9)
	w.commit("mine", "env", "x\nGITHUB="+key+"\n", "x")
	out, err := w.tryGit(mine, "push", "origin", "main")
	if err == nil || !strings.Contains(out, "looks like a secret") || strings.Contains(out, key) {
		t.Fatalf("a push with a key: %v\n%s", err, out)
	}
	reset()

	// A tag of its own, and one of a file.
	w.git(mine, "-c", "user.name=x", "tag", "-a", "-m", "for Acme Corp", "t1")
	w.refusedPush("mine", "its message has the word", "origin", "t1")
	w.git(mine, "tag", "t2", "HEAD:README")
	w.refusedPush("mine", "names no commit", "origin", "t2")

	// A merge that brings in something neither side had.
	w.git(mine, "checkout", "-q", "-b", "side")
	w.commit("mine", "side", "1\n", "side")
	w.git(mine, "checkout", "-q", "main")
	w.commit("mine", "main", "1\n", "main")
	w.git(mine, "merge", "-q", "--no-commit", "side")
	if err := os.WriteFile(filepath.Join(mine, "README"), []byte("hello\nacme corp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.git(mine, "commit", "-q", "-a", "-m", "merge")
	w.refusedPush("mine", "README has the word", "origin", "main")
	if w.here("main") != start || w.there("main") != start {
		t.Fatal("a refused push left something")
	}
	// Nothing of a refused push stays in the repository.
	if out := w.git(w.repo(), "count-objects", "-v"); strings.Contains(out, "garbage: 1") {
		t.Fatal(out)
	}

	// Commits the original has already are its own business.
	w.commit("colleague", "c", "acme corp\n", "theirs")
	w.git(w.at("colleague"), "pull", "-q", "--rebase", "origin", "main")
	w.git(w.at("colleague"), "push", "-q", "origin", "main")
	w.later(time.Minute)
	reset()
	w.git(mine, "pull", "-q", "origin", "main")
	c := w.commit("mine", "d", "1\n", "fine")
	w.git(mine, "push", "-q", "origin", "main")
	w.both("main", c)
}

func TestScanPatchesTakesLongLinesInPieces(t *testing.T) {
	t.Parallel()
	c := Checks{Words: []string{"needle"}}
	for _, at := range []int{10, linePiece - 3, linePiece - 40, 3*linePiece + 5} {
		for _, sign := range []string{"+", "-", " "} {
			line := strings.Repeat("x", at) + "needle" + strings.Repeat("y", linePiece)
			var f findings
			err := scanPatches(strings.NewReader("commit "+strings.Repeat("a", 40)+"\n\ndiff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1 +1 @@\n"+sign+line+"\n"), c, &f)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(f.list) == 1; got != (sign == "+") {
				t.Errorf("at %d, %q: %v", at, sign, f.list)
			}
		}
	}
}

func FuzzScanPatches(f *testing.F) {
	f.Add("commit abc\n\ndiff --git a/f b/f\n@@ -1 +1 @@\n+needle\n")
	f.Add("commit abc\ndiff --cc f\n@@@ -1,1 -1,1 +1,2 @@@\n++needle\n +x\n")
	f.Fuzz(func(t *testing.T, s string) {
		var fs findings
		if err := scanPatches(strings.NewReader(s), Checks{Words: []string{"needle"}, Secrets: true}, &fs); err != nil {
			t.Fatal(err)
		}
		if len(fs.list) > 0 && !strings.Contains(strings.ToLower(s), "needle") && !strings.Contains(fs.list[0], "secret") {
			t.Fatalf("found %q in %q", fs.list, s)
		}
	})
}

func TestCopies(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.clone("mine", w.url)
	w.commit("mine", "a", "1\n", "mine")
	w.git(w.at("mine"), "push", "-q", "origin", "main", "main:feature", "main:old")
	var copyFile bytes.Buffer
	r, err := w.e.Do(context.Background(), Op{Kind: OpBundle, Spec: w.spec}, nil, &copyFile)
	if err != nil || r.Digest == "" || r.Digest != w.do(Op{Kind: OpList}).Repos[0].Digest {
		t.Fatalf("bundle: %v, %+v", err, r)
	}
	bundle := copyFile.Bytes()
	if _, err := w.try(Op{Kind: OpRestore}); AsError(err).Code != CodeExists {
		t.Fatalf("restoring over one that is there: %v", err)
	}
	// Meanwhile the original loses a branch.
	w.git(w.at("colleague"), "push", "-q", "origin", ":old")
	w.do(Op{Kind: OpRemove})
	if _, err := w.try(Op{Kind: OpSync}); AsError(err).Code != CodeNotFound {
		t.Fatalf("a removed repository: %v", err)
	}
	back, err := w.e.Do(context.Background(), Op{Kind: OpRestore, Spec: w.spec}, bytes.NewReader(bundle), nil)
	if err != nil || back.Digest != r.Digest {
		t.Fatalf("restore: %v, %+v, want %s", err, back, r.Digest)
	}
	if s := w.sync(); len(s.Sent) != 0 {
		t.Fatalf("a branch the original removed was sent back: %+v", s)
	}
	w.both("old", "")
	if _, err := w.e.Do(context.Background(), Op{Kind: OpRestore, Spec: w.spec, Replace: true}, bytes.NewReader(bundle[:len(bundle)/2]), nil); err == nil {
		t.Fatal("half a copy was restored")
	}
	if w.here("feature") == "" {
		t.Fatal("a failed restore took the repository away")
	}

	// An empty one has no copy, and is made from none.
	empty := newWorld(t, false)
	if r := empty.do(Op{Kind: OpBundle}); r.Digest != "" {
		t.Fatalf("an empty repository's bundle: %+v", r)
	}
	empty.do(Op{Kind: OpRemove})
	empty.do(Op{Kind: OpRestore})
	empty.clone("e", empty.url)
}

func TestMaintain(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.clone("mine", w.url)
	w.commit("mine", "a", "1\n", "one")
	w.git(w.at("mine"), "push", "-q", "origin", "main", "main:x/y")
	w.git(w.at("mine"), "push", "-q", "origin", ":x/y")
	gones := func() int {
		refs, err := w.e.refs(context.Background(), w.repo(), "refs/gone")
		if err != nil {
			t.Fatal(err)
		}
		return len(refs)
	}
	w.do(Op{Kind: OpMaintain})
	if gones() != 1 {
		t.Fatal("the removed branch's commit is not kept")
	}
	w.later(31 * 24 * time.Hour)
	w.do(Op{Kind: OpMaintain})
	if gones() != 0 {
		t.Fatal("the removed branch's commit is kept forever")
	}
	w.do(Op{Kind: OpRemove})
	if d, _ := os.ReadDir(w.e.trashDir()); len(d) != 1 {
		t.Fatalf("trash = %v", d)
	}
	w.do(Op{Kind: OpMaintain})
	w.later(31 * 24 * time.Hour)
	w.do(Op{Kind: OpMaintain})
	if d, _ := os.ReadDir(w.e.trashDir()); len(d) != 0 {
		t.Fatalf("trash = %v", d)
	}
}

func TestMerged(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.clone("mine", w.url)
	mine := w.at("mine")
	w.commit("mine", "a", "1\n", "one")
	w.git(mine, "push", "-q", "origin", "main")
	since := time.Now().Add(-time.Minute)
	const none, open, merged = "none", "open", "merged"
	is := func(branch, want string) {
		t.Helper()
		got, r := none, w.do(Op{Kind: OpMerged, Ref: branch, Since: since})
		switch {
		case r.Merged:
			got = merged
		case r.Open:
			got = open
		}
		if got != want {
			t.Fatalf("%s: %s, want %s", branch, got, want)
		}
	}
	is("nowhere", none)
	is("main", none)
	w.git(mine, "checkout", "-q", "-b", "task")
	w.commit("mine", "b", "1\n", "b")
	w.commit("mine", "b", "1\n2\n", "b2")
	w.git(mine, "push", "-q", "origin", "task")
	is("task", open)
	w.git(mine, "checkout", "-q", "main")
	w.commit("mine", "c", "1\n", "c")
	w.git(mine, "merge", "-q", "--squash", "task")
	w.git(mine, "commit", "-q", "-m", "task, squashed")
	w.git(mine, "push", "-q", "origin", "main")
	is("task", merged)
	w.git(mine, "push", "-q", "origin", ":task")
	is("task", merged)
	w.git(mine, "checkout", "-q", "-b", "two")
	w.commit("mine", "d", "1\n", "d")
	w.git(mine, "push", "-q", "origin", "two")
	is("two", open)
	w.git(mine, "checkout", "-q", "main")
	w.git(mine, "merge", "-q", "--no-ff", "-m", "merge", "two")
	w.git(mine, "push", "-q", "origin", "main")
	is("two", merged)
	// A branch that is only a copy of a newer commit of main is no work
	// (#1169), and stays so when main moves on.
	w.commit("mine", "e", "1\n", "e, on main")
	w.git(mine, "push", "-q", "origin", "main")
	w.git(mine, "push", "-q", "origin", "main:copy")
	is("copy", none)
	w.commit("mine", "e", "1\n2\n", "e2, on main")
	w.git(mine, "push", "-q", "origin", "main")
	is("copy", none)
	// One with a commit of its own, fast-forwarded into main, is merged.
	w.git(mine, "checkout", "-q", "-b", "ff")
	w.commit("mine", "f", "1\n", "f")
	w.git(mine, "push", "-q", "origin", "ff")
	is("ff", open)
	// In the same second as the branch, too (#1180).
	w.git(mine, "checkout", "-q", "main")
	w.git(mine, "merge", "-q", "--ff-only", "ff")
	w.git(mine, "push", "-q", "origin", "main")
	is("ff", merged)
	// And when the branch goes in the push that fast-forwards main (#1180).
	w.git(mine, "checkout", "-q", "-b", "gone")
	w.commit("mine", "g", "1\n", "g")
	w.git(mine, "push", "-q", "origin", "gone")
	w.git(mine, "checkout", "-q", "main")
	w.git(mine, "merge", "-q", "--ff-only", "gone")
	w.git(mine, "push", "-q", "origin", "main", ":gone")
	is("gone", merged)
	is("copy", none)
	since = time.Now().Add(time.Hour)
	is("two", none)
}

// A branch and main fast-forwarded onto it, both new in one fetch from
// the original, are merged work (#1180).
func TestMergedInOneFetch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	col := w.at("colleague")
	since := time.Now().Add(-time.Minute)
	w.git(col, "checkout", "-q", "-b", "ff")
	w.commit("colleague", "f", "1\n", "f")
	w.git(col, "push", "-q", "origin", "ff")
	w.git(col, "checkout", "-q", "main")
	w.git(col, "merge", "-q", "--ff-only", "ff")
	w.git(col, "push", "-q", "origin", "main")
	w.sync()
	if r := w.do(Op{Kind: OpMerged, Ref: "ff", Since: since}); !r.Merged {
		t.Fatalf("ff: %+v, want merged", r)
	}
}

func TestNames(t *testing.T) {
	t.Parallel()
	for name, ok := range map[string]bool{"a": true, "my-repo.v2_x": true, "": false, "A": false, "a.git": false, "../a": false, "a/b": false, ".a": false, "a..b": false, "a.lock": false, strings.Repeat("a", 65): false} {
		if (CheckName(name) == nil) != ok {
			t.Errorf("CheckName(%q) = %v", name, CheckName(name))
		}
	}
	e := &Engine{root: "/r"}
	for _, name := range []string{"../a", "/etc", "", "a/../../b"} {
		if d, err := e.dir(name); err == nil {
			t.Errorf("%q has the folder %s", name, d)
		}
	}
	for name, ok := range map[string]bool{"con": false, "nul": false, "nul.git": false, "con.x": false, "com1": false, "lpt9.y": false, "aux": false, "prn": false,
		"com0": true, "console": true, "nully": true, "lpt": true, "auxx.a": true, "my-con": true} {
		if (CheckNewName(name) == nil) != ok {
			t.Errorf("CheckNewName(%q) = %v", name, CheckNewName(name))
		}
	}
	for u, ok := range map[string]bool{"https://github.com/you/project.git": true, "https://git.example:8443/a/b/c.git": true, "http://github.com/a/b": false,
		"https://git@github.com/a/b": false, "file:///tmp/x": false, "https://github.com": false, "https://github.com/a/../b": false, "ext::sh -c id": false, "https://github.com/a/b?x=1": false} {
		if (CheckUpstreamURL(u) == nil) != ok {
			t.Errorf("CheckUpstreamURL(%q) = %v", u, CheckUpstreamURL(u))
		}
	}
}

func TestUpstreamErrors(t *testing.T) {
	t.Parallel()
	u := &Upstream{URL: "https://github.com/you/project.git", Token: "tok-123"}
	for stderr, code := range map[string]string{
		"fatal: unable to access 'https://github.com/': Could not resolve host: github.com":                                                                       CodeUnreachable,
		"error: RPC failed; HTTP 502 curl 22 The requested URL returned error: 502":                                                                               CodeUnreachable,
		"error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403\nsend-pack: unexpected disconnect\nfatal: the remote end hung up unexpectedly": CodeFailed,
		"fatal: unable to access 'x': The requested URL returned error: 429":                                                                                      CodeUnreachable,
		"fatal: unable to access 'x': Operation too slow. Less than 1 bytes/sec transferred the last 120 seconds":                                                 CodeUnreachable,
		"remote: Repository not found.\nfatal: repository 'x' not found":                                                                                          CodeFailed,
		"something new": CodeFailed,
	} {
		if e := u.upstreamError(context.Background(), &gitError{what: "push", stderr: stderr, err: errors.New("exit status 1")}); e.Code != code {
			t.Errorf("%q: %+v, want %s", stderr, e, code)
		}
	}
	e := u.upstreamError(context.Background(), &gitError{what: "push", stderr: "fatal: odd: tok-123 " + strings.Fields(upstreamEnv(u)[2])[2], err: errors.New("x")})
	if strings.Contains(e.Msg, "tok-123") || strings.Contains(e.Msg, strings.Fields(upstreamEnv(u)[2])[2]) {
		t.Errorf("the token is in %q", e.Msg)
	}
}

func TestAPushOfMalformedObjectsIsRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	w.clone("mine", w.url)
	mine := w.at("mine")
	w.commit("mine", "a", "1\n", "one")
	blob := w.git(mine, "rev-parse", "HEAD:a")
	// A tree with an entry named .git, which git refuses to check out.
	cmd := exec.Command("git", "mktree")
	cmd.Dir, cmd.Stdin = mine, strings.NewReader("100644 blob "+blob+"\t.git\n")
	tree, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	bad := w.git(mine, "commit-tree", "-m", "bad", "-p", "HEAD", strings.TrimSpace(string(tree)))
	w.refusedPush("mine", "fsck", "origin", bad+":refs/heads/bad")
	if w.here("bad") != "" {
		t.Fatal("the malformed commit is on the server")
	}
}

func TestWindowsDeviceNames(t *testing.T) {
	t.Parallel()
	w := newWorld(t, false)
	for _, name := range []string{"nul", "CON", "con.x", "com1"} {
		if _, err := w.e.Do(context.Background(), Op{Kind: OpCreate, Spec: Spec{Name: name}}, nil, nil); err == nil {
			t.Errorf("%s was made", name)
		}
	}
	// One made under such a name before, on a system that has no such
	// devices, stays listed and served.
	if !filepath.IsLocal("nul") {
		return
	}
	if err := os.Rename(w.repo(), filepath.Join(w.e.reposDir(), "nul.git")); err != nil {
		t.Fatal(err)
	}
	if r := w.do(Op{Kind: OpList}); len(r.Repos) != 1 || r.Repos[0].Name != "nul" {
		t.Fatalf("listed: %+v", r.Repos)
	}
	if _, err := w.e.Do(context.Background(), Op{Kind: OpAdvertise, Service: UploadPack, Spec: Spec{Name: "nul"}}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
}
