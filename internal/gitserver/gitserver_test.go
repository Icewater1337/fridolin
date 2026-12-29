package gitserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/gitrepo"
	"github.com/Icewater1337/fridolin/internal/nodeagent"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
)

const originURL = "https://github.com/you/Project.git"

// core is a git server behind HTTP, with a folder as GitHub.
type core struct {
	t    *testing.T
	dir  string
	s    *Service
	srv  *httptest.Server
	opts Options

	mu        sync.Mutex
	now       time.Time
	told      []News
	pushes    []Push
	signInErr error
	locked    bool
	instances map[string][]string
	online    map[string]bool
	nodes     *nodes.Service
}

// github is a host whose originals are a folder.
type github struct {
	Host
	url string
}

func (g github) Do(ctx context.Context, op gitrepo.Op, in io.Reader, out io.Writer) (gitrepo.Result, error) {
	if u := op.Spec.Upstream; u != nil {
		c := *u
		c.URL = g.url
		op.Spec.Upstream = &c
	}
	return g.Host.Do(ctx, op, in, out)
}

func newCore(t *testing.T) *core {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	c := &core{t: t, dir: t.TempDir(), now: time.Now(), instances: map[string][]string{}, online: map[string]bool{}}
	c.git(c.dir, "init", "-q", "--bare", "-b", "main", "original.git")
	c.opts = Options{
		Dir: c.at("data/git"), MachineCopies: c.at("data/core/git-copies"), Key: []byte("k"), Logf: t.Logf,
		Now:     func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now },
		Address: func() string { return c.srv.URL + Prefix },
		Local: func() (Host, error) {
			e, err := gitrepo.New(gitrepo.Options{Root: c.at("data/git"), FileOriginals: true, Logf: t.Logf, Now: c.opts.Now})
			return github{e, "file://" + filepath.ToSlash(c.at("original.git"))}, err
		},
		Node: func(id string) Host {
			return NewNodeHost(func(ctx context.Context, m string, p, out any) error {
				return c.nodeService().Call(ctx, id, m, p, out)
			})
		},
		Online:   func(id string) bool { c.mu.Lock(); defer c.mu.Unlock(); return c.online[id] },
		NodeName: func(id string) string { return "node " + id },
		Hosts:    func() []HostChoice { return nil }, MachineTarget: func() bool { return false },
		Approve: func(id string, on bool) error { _, err := c.nodeService().ApproveGitHost(id, on); return err },
		SignIn: func(context.Context, Origin) (string, string, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			return "u", "t", c.signInErr
		},
		Locked: func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.locked },
		InstanceRepos: func(id string) ([]string, bool) {
			c.mu.Lock()
			defer c.mu.Unlock()
			r, ok := c.instances[id]
			return r, ok
		},
		Pushed: func(p Push) { c.mu.Lock(); defer c.mu.Unlock(); c.pushes = append(c.pushes, p) },
		Tell:   func(n News) { c.mu.Lock(); defer c.mu.Unlock(); c.told = append(c.told, n) },
	}
	c.start()
	c.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		s := c.s
		c.mu.Unlock()
		s.ServeHTTP(w, r)
	}))
	c.srv.Config.ReadTimeout = 700 * time.Millisecond
	c.srv.Start()
	t.Cleanup(c.srv.Close)
	if err := c.s.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	return c
}

// set changes what the server is told, between its requests.
func (c *core) set(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

func (c *core) nodeService() *nodes.Service {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes
}

// news is what the owner was told, and pushed what was pushed.
func (c *core) news() []News {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.told)
}

func (c *core) pushed() []Push {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.pushes)
}

// start makes the service from what is on disk, as a restarted core does.
func (c *core) start() {
	c.t.Helper()
	s := New(c.opts)
	c.set(func() { c.s = s }) // the HTTP server may be running
	c.t.Cleanup(s.wg.Wait)
}

func (c *core) at(p string) string { return filepath.Join(c.dir, filepath.FromSlash(p)) }

func (c *core) tryGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") }),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
		"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.org", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.org")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (c *core) git(dir string, args ...string) string {
	c.t.Helper()
	out, err := c.tryGit(dir, args...)
	if err != nil {
		c.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (c *core) url(repo, token string) string {
	return strings.Replace(c.srv.URL, "://", "://any:"+token+"@", 1) + Prefix + repo + ".git"
}

func (c *core) add(r Repo) {
	c.t.Helper()
	if err := c.s.AddRepo(context.Background(), r); err != nil {
		c.t.Fatal(err)
	}
	c.s.wg.Wait()
}

func (c *core) token(write bool, repos ...string) string {
	c.t.Helper()
	tok, _, err := c.s.AddToken("laptop", repos, write)
	if err != nil {
		c.t.Fatal(err)
	}
	return tok
}

func (c *core) commit(dir, file, content string) string {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
		c.t.Fatal(err)
	}
	c.git(dir, "add", file)
	c.git(dir, "commit", "-q", "-m", file)
	return c.git(dir, "rev-parse", "HEAD")
}

func (c *core) repo(name string) RepoView {
	c.t.Helper()
	v := c.s.View()
	i := slices.IndexFunc(v.Repos, func(r RepoView) bool { return r.Name == name })
	if i < 0 {
		c.t.Fatalf("no %s in %+v", name, v.Repos)
	}
	return v.Repos[i]
}

func TestTokens(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	c.add(Repo{Name: "notes"})
	c.add(Repo{Name: "other"})
	all, notes, read := c.token(true), c.token(true, "notes"), c.token(false)
	w := c.at("w")
	c.git(c.dir, "clone", "-q", c.url("notes", all), "w")
	head := c.commit(w, "a", "1\n")
	c.git(w, "push", "-q", "origin", "HEAD:main")
	c.git(c.dir, "ls-remote", c.url("other", all))

	for _, x := range []struct{ what, url, want string }{
		{"no token", c.srv.URL + Prefix + "notes.git", "could not read Username"},
		{"a wrong token", c.url("notes", "fgit_nope"), "Authentication failed"},
		{"another repository", c.url("other", notes), "not found"},
		{"no repository", c.url("nope", all), "not found"},
	} {
		if out, err := c.tryGit(c.dir, "ls-remote", x.url); err == nil || !strings.Contains(out, x.want) {
			t.Errorf("%s: %v %s", x.what, err, out)
		}
	}
	if out, err := c.tryGit(w, "push", c.url("notes", read), "HEAD:x"); err == nil || !strings.Contains(out, "403") {
		t.Errorf("a push with a token that may only read: %v %s", err, out)
	}
	if out := c.git(c.dir, "ls-remote", c.url("notes", read), "refs/heads/main"); !strings.HasPrefix(out, head) {
		t.Errorf("reading: %s", out)
	}

	// An instance's opens what its settings name, whatever they are now.
	c.set(func() {
		c.instances["work"] = []string{c.srv.URL + Prefix + "notes.git", "https://github.com/git/other"}
	})
	inst := c.s.InstanceToken("work")
	c.git(w, "push", "-q", c.url("notes", inst), "HEAD:x")
	if out, err := c.tryGit(c.dir, "ls-remote", c.url("other", inst)); err == nil {
		t.Errorf("an instance reads what it has no part in: %s", out)
	}
	c.set(func() { c.instances["work"] = nil })
	if _, err := c.tryGit(c.dir, "ls-remote", c.url("notes", inst)); err == nil {
		t.Error("an instance's token outlives its repository")
	}
	forged := strings.Replace(inst, "_i_"+hexOf("work"), "_i_"+hexOf("play"), 1)
	c.set(func() { c.instances["play"] = []string{c.srv.URL + Prefix + "notes.git"} })
	if _, err := c.tryGit(c.dir, "ls-remote", c.url("notes", forged)); err == nil || forged == inst {
		t.Error("one instance's token serves for another")
	}

	if p := c.pushed(); len(p) != 2 || p[0].Who != "laptop" || p[1].Who != "the FrIDE instance work" || p[0].Repo != "notes" {
		t.Errorf("pushes = %+v", p)
	}
	data, err := os.ReadFile(filepath.Join(c.opts.Dir, stateFile))
	if err != nil || bytes.Contains(data, []byte(all)) {
		t.Errorf("%v, or the state holds a token", err)
	}
	if js, _ := json.Marshal(c.s.View()); bytes.Contains(js, []byte(tokenHash(all))) {
		t.Error("the view holds a token's hash")
	}

	// Removing a repository takes the tokens that open nothing else.
	if err := c.s.RemoveRepo(context.Background(), "notes"); err != nil {
		t.Fatal(err)
	}
	if out, err := c.tryGit(c.dir, "ls-remote", c.url("other", notes)); err == nil {
		t.Errorf("a token for a repository that is gone opens another: %s", out)
	}
	for _, tk := range c.s.View().Tokens {
		if err := c.s.RemoveToken(tk.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.tryGit(c.dir, "ls-remote", c.url("other", all)); err == nil {
		t.Error("a removed token still opens")
	}
	if err := c.s.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if out, err := c.tryGit(c.dir, "ls-remote", c.url("other", c.token(true))); err == nil || !strings.Contains(out, "not found") {
		t.Errorf("a server that is off: %v %s", err, out)
	}
}

func hexOf(s string) string {
	const d = "0123456789abcdef"
	var b strings.Builder
	for _, c := range []byte(s) {
		b.WriteByte(d[c>>4])
		b.WriteByte(d[c&15])
	}
	return b.String()
}

func TestLinkedRepository(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	seed := c.at("seed")
	c.git(c.dir, "clone", "-q", "original.git", "seed")
	first := c.commit(seed, "a", "1\n")
	c.git(seed, "push", "-q", "origin", "HEAD:main")

	c.add(Repo{Origin: &Origin{Kind: GitHub, Project: "you/Project", URL: originURL}})
	r := c.repo("project")
	if r.Branches != 1 || r.Backup != BackupEverywhere || r.Sync == nil || r.Error != "" || r.Busy != "" {
		t.Fatalf("after linking: %+v", r)
	}
	tok := c.token(true)
	c.git(c.dir, "clone", "-q", c.url("project", tok), "w")
	if got := c.git(c.at("w"), "rev-parse", "HEAD"); got != first {
		t.Fatalf("cloned %s, want %s", got, first)
	}
	if err := c.s.SetChecks([]string{"*@example.com", " "}, []string{"Acme Corp"}); err != nil {
		t.Fatal(err)
	}
	c.commit(c.at("w"), "b", "acme corp\n")
	if out, err := c.tryGit(c.at("w"), "push", "origin", "HEAD:main"); err == nil || !strings.Contains(out, "Acme Corp") {
		t.Fatalf("a push with a refused word: %v %s", err, out)
	}
	c.git(c.at("w"), "reset", "-q", "--hard", first)
	mine := c.commit(c.at("w"), "b", "fine\n")

	// No sign-in to be had is an original that does not answer, but one
	// the owner hears of, and the client gets the reason.
	c.set(func() { c.signInErr = apperr.New(apperr.Unavailable, "the app is gone") })
	if out := c.git(c.at("w"), "push", "origin", "HEAD:feature"); !strings.Contains(out, "the app is gone") {
		t.Errorf("the push does not say why it waits: %s", out)
	}
	c.s.wg.Wait()
	for range failuresToTell + 1 {
		if err := c.s.Sync(context.Background(), "project"); err != nil {
			t.Fatal(err)
		}
	}
	if r, n := c.repo("project"), c.news(); !strings.Contains(r.Error, "the app is gone") || len(n) != 1 || !strings.Contains(n[0].Failing, "the app is gone") {
		t.Fatalf("told = %+v, error = %q", n, r.Error)
	}
	c.set(func() { c.told = nil })
	theirs := c.commit(seed, "c", "1\n")
	c.git(seed, "push", "-q", "origin", "HEAD:feature")
	if err := c.s.Sync(context.Background(), "project"); err != nil {
		t.Fatal(err)
	}
	if r := c.repo("project"); r.Sync.Unreachable == "" || len(r.Sync.Waiting) != 1 {
		t.Fatalf("while there is no sign-in: %+v", r.Sync)
	}
	c.set(func() { c.signInErr = nil })
	for range 2 {
		if err := c.s.Sync(context.Background(), "project"); err != nil {
			t.Fatal(err)
		}
	}
	if n := c.news(); len(n) != 1 || n[0] != (News{Repo: "project", Branch: "feature"}) {
		t.Fatalf("told = %+v", n)
	}
	if err := c.s.Resolve(context.Background(), "project", "refs/heads/feature", gitrepo.ResolveBranch); err != nil {
		t.Fatal(err)
	}
	refs := c.git(c.at("original.git"), "for-each-ref", "--format=%(objectname) %(refname:short)")
	if !strings.Contains(refs, theirs+" feature\n") || !strings.Contains(refs, mine+" feature-fridolin-") {
		t.Fatalf("the original has\n%s", refs)
	}

	// Unlinked, it is one that lives here.
	if err := c.s.UpdateRepo("project", func(r *Repo) { r.Origin = nil }); err != nil {
		t.Fatal(err)
	}
	c.s.wg.Wait()
	c.git(c.at("w"), "push", "-q", "origin", "HEAD:only-here")
	if out := c.git(c.at("original.git"), "branch", "--list", "only-here"); out != "" {
		t.Fatal("an unlinked repository still sends")
	}
}

func TestASlowClient(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	c.add(Repo{Name: "notes"})
	post := func(body io.Reader) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodPost, c.srv.URL+Prefix+"notes.git/git-receive-pack", body)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("x", c.token(true))
		req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
		return http.DefaultClient.Do(req)
	}
	// Longer than the server gives a request (ReadTimeout), but coming.
	pr, pw := io.Pipe()
	go func() {
		for range 4 {
			time.Sleep(400 * time.Millisecond)
			_, _ = pw.Write([]byte("0"))
		}
		_ = pw.Close()
	}()
	resp, err := post(pr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("a push of nothing, slowly: %s: %s, %v", resp.Status, body, err)
	}
	// One that breaks off is no push.
	pr, pw = io.Pipe()
	go func() { _, _ = pw.Write([]byte("00")); _ = pw.CloseWithError(io.ErrUnexpectedEOF) }()
	if resp, err := post(pr); err == nil {
		resp.Body.Close()
		t.Fatalf("a push that breaks off: %s", resp.Status)
	}
}

func TestCopiesAndRestore(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	ctx := context.Background()
	c.add(Repo{Name: "notes", Description: "my notes"})
	c.add(Repo{Name: "work", Backup: BackupMachines})
	c.add(Repo{Name: "scrap", Backup: BackupOff})
	c.add(Repo{Name: "empty"})
	tok := c.token(true)
	c.git(c.dir, "init", "-q", "-b", "trunk", "w")
	c.commit(c.at("w"), "a", "1\n")
	for _, r := range []string{"notes", "work", "scrap"} {
		c.git(c.at("w"), "push", "-q", c.url(r, tok), "HEAD:main")
	}
	everywhere, machines := c.at("data/git/copies/notes.bundle"), c.at("data/core/git-copies/work.bundle")
	c.s.CopyAll(ctx)
	for _, f := range []string{everywhere, machines} {
		if _, err := os.Stat(f); err != nil {
			t.Error(err)
		}
	}
	for _, d := range []string{"data/git/copies", "data/core/git-copies"} {
		if e, _ := os.ReadDir(c.at(d)); len(e) != 1 {
			t.Errorf("%s holds %v", d, e)
		}
	}
	if r := c.repo("notes"); r.Copy == nil || r.Copy.Bytes == 0 || r.CopyError != "" {
		t.Errorf("notes: %+v", r)
	}
	// Nothing changed, so nothing is written again.
	before, _ := os.Stat(everywhere)
	c.s.CopyAll(ctx)
	if after, _ := os.Stat(everywhere); !os.SameFile(before, after) {
		t.Error("a copy was made again without a change")
	}
	// A core that moves leaves behind what is not in its export; what was
	// pushed since the last round is copied as it stops.
	if got := c.s.StaysBehind(); !slices.Equal(got, []string{"scrap", "work"}) {
		t.Errorf("stays behind: %q", got)
	}
	head := c.commit(c.at("w"), "b", "2\n")
	c.git(c.at("w"), "push", "-q", c.url("notes", tok), "HEAD:main")
	c.s.Stop()
	if out := c.git(c.dir, "bundle", "list-heads", everywhere); !strings.Contains(out, head) {
		t.Errorf("the copy after a stop: %s", out)
	}
	c.git(c.at("w"), "push", "-q", c.url("work", tok), "HEAD:main")
	// Set to stay on the machines, it leaves the cloud's folder at once.
	if err := c.s.UpdateRepo("notes", func(r *Repo) { r.Backup = BackupMachines }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(everywhere); !os.IsNotExist(err) {
		t.Errorf("the copy for the cloud is still there: %v", err)
	}
	c.s.CopyAll(ctx)

	// A new core has the state and the copies, not the repositories.
	if err := os.RemoveAll(c.at("data/git/repos")); err != nil {
		t.Fatal(err)
	}
	c.start()
	c.s.round(ctx)
	for _, r := range []string{"notes", "work"} {
		if out := c.git(c.dir, "ls-remote", c.url(r, tok), "refs/heads/main"); !strings.HasPrefix(out, head) {
			t.Errorf("%s after a restore: %s", r, out)
		}
	}
	if r := c.repo("empty"); r.Missing != "" {
		t.Errorf("empty: %+v", r)
	}
	if r := c.repo("scrap"); !strings.Contains(r.Missing, "no backup copy") {
		t.Errorf("scrap: %+v", r)
	}
}

// In a lockdown only reading goes ahead, also of what waits to be sent.
func TestLockdown(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	ctx := context.Background()
	c.add(Repo{Origin: &Origin{Kind: GitHub, Project: "you/Project", URL: originURL}})
	tok := c.token(true)
	c.git(c.dir, "clone", "-q", c.url("project", tok), "w")
	head := c.commit(c.at("w"), "a", "1\n")
	c.set(func() { c.signInErr = apperr.New(apperr.Unavailable, "away") })
	c.git(c.at("w"), "push", "-q", "origin", "HEAD:waits")
	c.s.wg.Wait()
	lock := func(on bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.locked, c.signInErr = on, nil
		c.now = c.now.Add(time.Hour)
	}
	lock(true)
	if out, err := c.tryGit(c.at("w"), "push", "origin", "HEAD:more"); err == nil || !strings.Contains(out, "503") {
		t.Errorf("a push: %v %s", err, out)
	}
	if out := c.git(c.dir, "ls-remote", c.url("project", tok), "waits"); !strings.HasPrefix(out, head) {
		t.Errorf("reading: %s", out)
	}
	c.s.round(ctx)
	for what, err := range map[string]error{"sync": c.s.Sync(ctx, "project"), "sync soon": c.s.SyncSoon("project"), "move": c.s.Move("n1", false)} {
		if apperr.KindOf(err) != apperr.Forbidden {
			t.Errorf("%s: %v", what, err)
		}
	}
	there := func() string { return c.git(c.at("original.git"), "for-each-ref", "refs/heads/waits") }
	if out := there(); out != "" {
		t.Fatalf("sent on in a lockdown: %s", out)
	}
	lock(false)
	if err := c.s.Sync(ctx, "project"); err != nil || there() == "" {
		t.Fatalf("after the lockdown: %v, %q", err, there())
	}
}

// bundling holds back the copies until it may go on.
type bundling struct {
	Host
	began, goOn chan struct{}
}

func (b bundling) Do(ctx context.Context, op gitrepo.Op, in io.Reader, out io.Writer) (gitrepo.Result, error) {
	if op.Kind == gitrepo.OpBundle {
		res, err := b.Host.Do(ctx, op, in, out)
		b.began <- struct{}{}
		<-b.goOn
		return res, err
	}
	return b.Host.Do(ctx, op, in, out)
}

func TestNothingIsLeftOver(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	ctx := context.Background()
	c.add(Repo{Name: "notes"})
	c.git(c.dir, "init", "-q", "-b", "main", "w")
	c.commit(c.at("w"), "a", "1\n")
	c.git(c.at("w"), "push", "-q", c.url("notes", c.token(true)), "HEAD:main")
	c.s.wg.Wait()
	c.s.CopyAll(ctx)
	c.commit(c.at("w"), "b", "1\n")
	c.git(c.at("w"), "push", "-q", c.url("notes", c.token(true)), "HEAD:main")
	c.s.wg.Wait()

	// A copy under way as its repository goes.
	local, err := c.s.host()
	if err != nil {
		t.Fatal(err)
	}
	b := bundling{local, make(chan struct{}), make(chan struct{})}
	c.s.mu.Lock()
	c.s.local = b
	c.s.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); c.s.CopyAll(ctx) }()
	<-b.began
	if err := c.s.RemoveRepo(ctx, "notes"); err != nil {
		t.Fatal(err)
	}
	close(b.goOn)
	<-done
	if e, _ := os.ReadDir(c.at("data/git/copies")); len(e) != 0 {
		t.Errorf("the copies hold %v", e)
	}

	// A repository on the machine that no list has: a try to add it whose
	// answer got lost.
	if _, err := local.Do(ctx, gitrepo.Op{Kind: gitrepo.OpCreate, Spec: gitrepo.Spec{Name: "again"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	c.add(Repo{Name: "again"})

	// Old trash goes also from a core that holds nothing any more.
	old := c.at("data/git/trash/20200101-000000-x.git")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.s.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := c.s.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old trash is still there: %v", err)
	}
}

func TestSettingsAreChecked(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	ctx := context.Background()
	c.add(Repo{Name: "notes"})
	for _, r := range []Repo{
		{Name: "Notes"}, {Name: ""}, {Name: "x", Backup: "cloud"}, {Name: "x", Description: "a\nb"}, {Name: "x", Keep: []string{"["}}, {Name: "x", AllowEmails: []string{"nobody"}},
		{Name: "x", Origin: &Origin{Kind: "gitea", Project: "a/b", URL: originURL}}, {Name: "x", Origin: &Origin{Kind: GitHub, Project: "b", URL: originURL}},
		{Name: "x", Origin: &Origin{Kind: GitHub, Project: "a/b", URL: "file:///etc"}},
	} {
		if err := c.s.AddRepo(ctx, r); apperr.KindOf(err) != apperr.Invalid {
			t.Errorf("%+v: %v", r, err)
		}
	}
	if err := c.s.AddRepo(ctx, Repo{Name: "notes"}); apperr.KindOf(err) != apperr.Conflict {
		t.Errorf("twice: %v", err)
	}
	if err := c.s.SetChecks([]string{"x"}, nil); apperr.KindOf(err) != apperr.Invalid {
		t.Errorf("an email pattern without @: %v", err)
	}
	if err := c.s.SetChecks(nil, []string{"a"}); apperr.KindOf(err) != apperr.Invalid {
		t.Errorf("a word of one letter: %v", err)
	}
	if _, _, err := c.s.AddToken("x", []string{"nope"}, true); apperr.KindOf(err) != apperr.Invalid {
		t.Errorf("a token for no repository: %v", err)
	}
	if err := c.s.Resolve(ctx, "notes", "refs/heads/x", gitrepo.ResolveTheirs); apperr.KindOf(err) != apperr.Invalid {
		t.Errorf("resolving without an original: %v", err)
	}
	if err := c.s.Move("", false); apperr.KindOf(err) != apperr.Invalid {
		t.Errorf("moving to where they are: %v", err)
	}
}

func TestAStateThatCannotBeRead(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	file := filepath.Join(c.opts.Dir, stateFile)
	if err := os.WriteFile(file, []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.start()
	if v := c.s.View(); v.Enabled || !strings.Contains(v.HostError, stateFile) {
		t.Errorf("view = %+v", v)
	}
	if err := c.s.SetEnabled(true); apperr.KindOf(err) != apperr.Unavailable {
		t.Errorf("turning it on: %v", err)
	}
	if data, _ := os.ReadFile(file); string(data) != "{oops" {
		t.Errorf("the file is %q now", data)
	}
}

func TestAddresses(t *testing.T) {
	t.Parallel()
	const base = "https://core.example.ts.net/git/"
	st := State{Repos: []Repo{{Name: "notes"}, {Name: "project", Origin: &Origin{URL: originURL}}}}
	for u, want := range map[string]string{
		base + "notes.git": "notes", base + "notes": "notes", "https://CORE.example.ts.net/git/notes.git/": "notes",
		"https://github.com/git/notes": "", "https://github.com/you/project": "project", "git@github.com:you/project.git": "project",
		"ssh://git@github.com/you/project.git": "project", "https://github.com/you/other": "", base + "nope": "", "": "",
	} {
		got := ""
		if r := st.repoFor(base, u); r != nil {
			got = r.Name
		}
		if got != want {
			t.Errorf("%q names %q, want %q", u, got, want)
		}
	}
	if r := st.repoFor("", "notes"); r != nil {
		t.Errorf("without an address: %+v", r)
	}
	for p, want := range map[string]string{"you/My Project": "my-project", "a/b/C.git": "c", "a/_x_": "x", "a/___": ""} {
		if got := NameFor(p); got != want {
			t.Errorf("NameFor(%q) = %q, want %q", p, got, want)
		}
	}
}

// slowLine is a listener whose connections send only so many bytes a
// second, with little of it buffered on the way.
type slowLine struct {
	net.Listener
	perSecond int
}

func (l slowLine) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &slowConn{Conn: c, perSecond: l.perSecond}, nil
}

type slowConn struct {
	net.Conn
	perSecond int
}

func (c *slowConn) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k, err := c.Conn.Write(p[:min(len(p), 16<<10)])
		n, p = n+k, p[k:]
		if err != nil {
			return n, err
		}
		time.Sleep(time.Duration(k) * time.Second / time.Duration(c.perSecond))
	}
	return n, nil
}

// node connects a node agent of this process to the core.
func (c *core) node() (*nodeagent.Agent, context.CancelFunc) {
	return c.nodeOver(nodes.Options{}, func(ln net.Listener) net.Listener { return ln })
}

// nodeOver is node with a core of opts, over a line made of its listener.
func (c *core) nodeOver(opts nodes.Options, line func(net.Listener) net.Listener) (*nodeagent.Agent, context.CancelFunc) {
	t := c.t
	t.Helper()
	opts.Dir, opts.Logf = c.at("nodes"), t.Logf
	svc, err := nodes.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Serve(line(ln)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	c.set(func() { c.nodes = svc })
	code, _, err := svc.NewJoinCode()
	if err != nil {
		t.Fatal(err)
	}
	dir := c.at("node")
	if _, err := nodeagent.Join(context.Background(), nodeagent.JoinOptions{Dir: dir, Core: svc.Addr(), Code: code, Name: "nas", Capabilities: nodeproto.Capabilities{Host: true}, Version: "test", Logf: t.Logf}); err != nil {
		t.Fatal(err)
	}
	a, err := nodeagent.Load(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	a.Logf, a.MinBackoff, a.MaxBackoff = t.Logf, 10*time.Millisecond, 100*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	for deadline := time.Now().Add(20 * time.Second); !a.Connected(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the node does not connect")
		}
	}
	if _, err := svc.ApproveDevice(a.ID()); err != nil {
		t.Fatal(err)
	}
	c.set(func() { c.online[a.ID()] = true })
	return a, stop
}

func TestANodeHoldsTheRepositories(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	ctx := context.Background()
	a, stop := c.node()
	c.add(Repo{Name: "notes"})
	c.add(Repo{Name: "empty"})
	c.add(Repo{Name: "scrap", Backup: BackupOff})
	tok := c.token(true)
	w := c.at("w")
	c.git(c.dir, "clone", "-q", c.url("notes", tok), "w")
	c.git(w, "config", "http.postBuffer", "65536")
	c.commit(w, "a", "1\n")
	c.git(w, "push", "-q", "origin", "HEAD:main")

	if err := c.s.Move(a.ID(), false); err != nil {
		t.Fatal(err)
	}
	c.s.wg.Wait()
	v := c.s.View()
	if v.Host != a.ID() || v.Moving != nil || !strings.Contains(v.MoveEnd, "node "+a.ID()+" now") || v.HostError != "" {
		t.Fatalf("after the move: %+v", v)
	}
	if left, _ := os.ReadDir(c.at("data/git/repos")); len(left) != 0 {
		t.Errorf("the core still has %v", left)
	}

	// More than one piece each way.
	big := make([]byte, 2*nodeproto.GitPiece+12345)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(big)
	head := c.commit(w, "big", string(big))
	c.git(w, "push", "-q", "origin", "HEAD:main")
	c.git(c.dir, "clone", "-q", c.url("notes", tok), "w2")
	got, err := os.ReadFile(c.at("w2/big"))
	if err != nil || !bytes.Equal(got, big) || c.git(c.at("w2"), "rev-parse", "HEAD") != head {
		t.Fatalf("what comes back from the node is not what went there (%v)", err)
	}
	if out, err := c.tryGit(w, "push", "origin", "HEAD:refs/x/y"); err == nil || !strings.Contains(out, "only branches and tags") {
		t.Errorf("a refused push through the node: %v %s", err, out)
	}
	c.s.CopyAll(ctx)
	if r := c.repo("notes"); r.Copy == nil || r.CopyError != "" || r.Copy.Bytes < int64(len(big)) {
		t.Fatalf("the copy from the node: %+v", r)
	}
	if n, err := c.nodes.Registry().Get(a.ID()); err != nil || n.Approved.GitHost == nil || !n.Approved.Asked().Empty() {
		t.Errorf("the node's approval: %v %+v", err, n)
	}

	// The node does not come back.
	stop()
	c.set(func() { c.online[a.ID()] = false })
	if out, err := c.tryGit(c.dir, "ls-remote", c.url("notes", tok)); err == nil || !strings.Contains(out, "503") {
		t.Errorf("while the node is away: %v %s", err, out)
	}
	if err := c.s.Move("", false); err != nil {
		t.Fatal(err)
	}
	c.s.wg.Wait()
	if v := c.s.View(); v.Host != a.ID() || !strings.Contains(v.MoveEnd, "offline") {
		t.Fatalf("a move from a node that is away: %+v", v)
	}
	if err := c.s.Move("", true); err != nil {
		t.Fatal(err)
	}
	c.s.wg.Wait()
	if v := c.s.View(); v.Host != "" || v.HostError != "" || !strings.Contains(v.MoveEnd, "so not there: scrap.") {
		t.Fatalf("after taking the copies: %+v", v)
	}
	if err := c.s.RemoveRepo(ctx, "scrap"); err != nil {
		t.Errorf("removing one that did not come: %v", err)
	}
	if out := c.git(c.dir, "ls-remote", c.url("notes", tok), "refs/heads/main"); !strings.HasPrefix(out, head) {
		t.Fatalf("from the copies: %s", out)
	}
	if n, _ := c.nodes.Registry().Get(a.ID()); n.Approved.GitHost != nil {
		t.Error("the node may still hold the repositories")
	}
}

// As many pushes as a node takes at once go through a slow line, none of
// them so long in the way of the others that the node loses its
// connection. The line is one of 2 Mbit/s, where the real time limit of
// 15 seconds holds, with both five times as fast.
func TestPushesOverASlowLine(t *testing.T) {
	t.Parallel()
	c := newCore(t)
	const faster = 5
	a, _ := c.nodeOver(nodes.Options{WriteTimeout: 15 * time.Second / faster}, func(ln net.Listener) net.Listener {
		return slowLine{Listener: ln, perSecond: faster * 2_000_000 / 8}
	})
	c.add(Repo{Name: "notes"})
	tok := c.token(true)
	if err := c.s.Move(a.ID(), false); err != nil {
		t.Fatal(err)
	}
	c.s.wg.Wait()
	heads := make([]string, nodeproto.GitSessions)
	for i := range heads {
		w := fmt.Sprintf("w%d", i)
		c.git(c.dir, "clone", "-q", c.url("notes", tok), w)
		data := make([]byte, 1_500_000)
		_, _ = rand.NewChaCha8([32]byte{byte(i)}).Read(data)
		heads[i] = c.commit(c.at(w), "data", string(data))
	}
	var wg sync.WaitGroup
	for i := range heads {
		wg.Go(func() {
			if out, err := c.tryGit(c.at(fmt.Sprintf("w%d", i)), "push", "-q", "origin", fmt.Sprintf("HEAD:b%d", i)); err != nil {
				t.Errorf("push %d: %v %s", i, err, out)
			}
		})
	}
	wg.Wait()
	refs := c.git(c.dir, "ls-remote", c.url("notes", tok))
	for i, h := range heads {
		if !strings.Contains(refs, fmt.Sprintf("%s\trefs/heads/b%d", h, i)) {
			t.Errorf("branch b%d is not at %s:\n%s", i, h, refs)
		}
	}
}

func FuzzRoute(f *testing.F) {
	f.Add("GET", "/git/a.git/info/refs", "git-upload-pack", "")
	f.Add("POST", "/git/a/git-receive-pack", "", "application/x-git-receive-pack-request")
	f.Add("GET", "/git/../x/info/refs", "git-upload-pack", "")
	f.Fuzz(func(t *testing.T, method, path, service, typ string) {
		r := &http.Request{Method: method, Header: http.Header{"Content-Type": {typ}}, URL: mustURL(path, service)}
		name, op, ok := route(r)
		if ok && (gitrepo.CheckName(name) != nil || op.Service != gitrepo.UploadPack && op.Service != gitrepo.ReceivePack) {
			t.Fatalf("%s %q %q: %q %+v", method, path, service, name, op)
		}
	})
}

func mustURL(path, service string) *url.URL {
	return &url.URL{Path: path, RawQuery: url.Values{"service": {service}}.Encode()}
}
