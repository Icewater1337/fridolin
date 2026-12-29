package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/gitident"
	"github.com/Icewater1337/fridolin/internal/gitserver"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// gitIn runs git in dir as a person would, with nothing of this machine's
// settings.
func gitIn(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") }),
		"HOME="+t.TempDir(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=You", "GIT_AUTHOR_EMAIL=you@example.com", "GIT_COMMITTER_NAME=You", "GIT_COMMITTER_EMAIL=you@example.com")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// The git server from the dashboard's API to a git client and back: off
// until turned on, a repository made, a token, a push, its copy for the
// backups, the audit log.
func TestGitServer(t *testing.T) {
	t.Parallel()
	h := newServedHarness(t, "")
	want := func(method, path, body string, status int) string {
		t.Helper()
		w := h.DoRaw(method, path, "application/json", []byte(body))
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	var v gitserver.View
	if err := json.Unmarshal([]byte(want("GET", "/api/git", "", 200)), &v); err != nil || v.Enabled || len(v.Repos) != 0 {
		t.Fatalf("at first: %+v %v", v, err)
	}
	want("PUT", "/api/git", `{"enabled":true,"words":["Contoso"]}`, 200)
	want("POST", "/api/git/repos", `{"name":"notes","description":"My notes"}`, 200)
	want("POST", "/api/git/repos", `{"name":"notes"}`, http.StatusConflict)
	want("POST", "/api/git/repos", `{"name":"../x"}`, http.StatusUnprocessableEntity)
	want("POST", "/api/git/repos", `{"origin":{"kind":"gitlab","project":"group/app"}}`, http.StatusPreconditionFailed)
	want("POST", "/api/git/repos/notes/sync", ``, http.StatusUnprocessableEntity)
	want("POST", "/api/git/move", `{"to":"nowhere"}`, http.StatusPreconditionFailed)
	want("DELETE", "/api/git/repos/nothing", ``, http.StatusNotFound)
	var made struct {
		Token string         `json:"token"`
		Git   gitserver.View `json:"git"`
	}
	if err := json.Unmarshal([]byte(want("POST", "/api/git/tokens", `{"name":"laptop","write":true}`, 200)), &made); err != nil {
		t.Fatal(err)
	}
	if made.Token == "" || len(made.Git.Tokens) != 1 || strings.Contains(want("GET", "/api/git", "", 200), made.Token) {
		t.Fatalf("the token: %+v", made.Git.Tokens)
	}

	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := gitIn(t, dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}
	addr := "http://git:" + made.Token + "@" + h.listen + "/git/notes.git"
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")
	git("push", "-q", addr, "main")
	if out := git("ls-remote", addr, "main"); !strings.HasPrefix(out, git("rev-parse", "HEAD")) {
		t.Errorf("ls-remote: %s", out)
	}
	if out, err := gitIn(t, dir, "ls-remote", "http://"+h.listen+"/git/notes.git"); err == nil {
		t.Errorf("read without a token: %s", out)
	}

	// Linked to a GitLab, its copy leaves the cloud unless one says so.
	base := "https://gitlab.example.com"
	if _, err := h.b.gitIDs.store.SetGitLab(gitident.Update{BaseURL: &base, Token: "made-up-token"}); err != nil {
		t.Fatal(err)
	}
	want("POST", "/api/git/repos", `{"name":"later"}`, 200)
	backup := func(body string) string {
		t.Helper()
		want("PUT", "/api/git/repos/later", body, 200)
		st := h.b.git.State()
		return st.Repos[slices.IndexFunc(st.Repos, func(r gitserver.Repo) bool { return r.Name == "later" })].Backup
	}
	if got := backup(`{"origin":{"kind":"gitlab","project":"group/app"}}`); got != gitserver.BackupMachines {
		t.Errorf("newly on GitLab it is backed up to %s", got)
	}
	if got := backup(`{"origin":{"kind":""},"backup":"everywhere"}`); got != gitserver.BackupEverywhere {
		t.Errorf("unlinked, and set: %s", got)
	}
	if got := backup(`{"origin":{"kind":"gitlab","project":"group/app"},"backup":"everywhere"}`); got != gitserver.BackupEverywhere {
		t.Errorf("newly on GitLab, and set: %s", got)
	}
	want("DELETE", "/api/git/repos/later", ``, 200)

	l := h.b.cfgs.Get().Layout()
	h.b.git.CopyAll(context.Background())
	if _, err := os.Stat(filepath.Join(l.Git(), "copies", "notes.bundle")); err != nil {
		t.Error(err)
	}
	data, err := os.ReadFile(filepath.Join(l.Git(), "server.json"))
	if err != nil || strings.Contains(string(data), made.Token) {
		t.Errorf("server.json holds the token, or: %v", err)
	}
	var kinds []string
	for _, e := range h.auditLines() {
		if e["kind"] == audit.GitPush || e["kind"] == audit.GitServer {
			kinds = append(kinds, fmt.Sprint(e["kind"], " ", e["by"], " ", e["id"], " ", e["outcome"]))
		}
	}
	if !slices.Contains(kinds, "git_push laptop notes ok") || !slices.Contains(kinds, "git_server dashboard notes ok") {
		t.Errorf("the audit log: %q", kinds)
	}
	if out := want("DELETE", "/api/git/repos/notes", ``, 200); strings.Contains(out, `"notes"`) {
		t.Errorf("still there: %s", out)
	}
}

// The originals' sign-ins: GitHub's app gives a token for one repository,
// used again while it lasts, and only where the app may write code;
// GitLab's goes to the connection's host alone.
func TestGitSignIns(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	ctx := context.Background()
	s := &gitSignIns{b: h.b, github: map[string]gitSignIn{}}
	hub := gitserver.Origin{Kind: gitserver.GitHub, Project: "you/fridolin", URL: "https://github.com/you/fridolin.git"}
	if _, _, err := s.get(ctx, hub); err == nil {
		t.Error("GitHub without a connection")
	}
	fake := useFakeGitHub(t, h.b.github)
	connectFakeGitHub(t, h, fake)
	if _, _, err := s.get(ctx, hub); err == nil || !strings.Contains(err.Error(), "may only read code") {
		t.Errorf("an app that may not write: %v", err)
	}
	fake.SetPermissions(map[string]string{"contents": "write", "metadata": "read", "workflows": "write"})
	h.b.github.forgetStatus()
	user, tok, err := s.get(ctx, hub)
	if err != nil || user != "x-access-token" || !slices.Contains(fake.Live(), tok) {
		t.Fatalf("%s %v", user, err)
	}
	if m := fake.LastMinted(); m.Permissions["workflows"] != "write" || m.Permissions["contents"] != "write" || len(m.Permissions) != 3 || len(m.Repos) != 1 {
		t.Errorf("minted %+v", m)
	}
	if _, again, err := s.get(ctx, hub); err != nil || again != tok {
		t.Errorf("a second token within the first's life: %v", err)
	}
	if _, _, err := s.get(ctx, gitserver.Origin{Kind: gitserver.GitHub, Project: "someone/else"}); err == nil || !strings.Contains(err.Error(), "not installed on someone") {
		t.Errorf("a stranger's: %v", err)
	}

	lab := gitserver.Origin{Kind: gitserver.GitLab, Project: "group/app", URL: "https://gitlab.example.com/group/app.git"}
	if _, _, err := s.get(ctx, lab); err == nil {
		t.Error("GitLab without a connection")
	}
	base := "https://gitlab.example.com"
	if _, err := h.b.gitIDs.store.SetGitLab(gitident.Update{BaseURL: &base, Token: "made-up-token"}); err != nil {
		t.Fatal(err)
	}
	if user, tok, err := s.get(ctx, lab); err != nil || user != "oauth2" || tok != "made-up-token" {
		t.Errorf("GitLab: %s %v", user, err)
	}
	lab.URL = "https://gitlab.example.com.evil.example/group/app.git"
	if _, tok, err := s.get(ctx, lab); err == nil || tok != "" {
		t.Error("the token went to another host")
	}
}

// An instance whose repositories are on the git server pushes there.
func TestFrideInstanceUsesTheGitServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t, `{"fride": {"instances": {"site": {"repos": ["https://core.example.ts.net/git/notes.git", "https://github.com/you/other"]}}}}`)
	h.AddBrain(manifest.Manifest{ID: "core", Name: "Core", Role: manifest.RoleCore, Routing: manifest.Routing{HandlesDMs: true}})
	ic := h.b.cfgs.Get().Fride.Instances["site"]
	params := func() nodeproto.FrideInstanceStartParams {
		p, _ := h.b.fride.inst.params(context.Background(), "site", ic, 4096)
		if err := p.Check(); err != nil {
			t.Fatal(err)
		}
		return p
	}
	h.b.core.mu.Lock()
	h.b.core.tailnet = &httpapi.TailnetStatus{URL: "https://core.example.ts.net/"}
	h.b.core.mu.Unlock()
	if p := params(); len(p.GitPush) != 0 || len(p.Identities) != 0 {
		t.Errorf("with the server off: %+v", p)
	}
	if err := h.b.git.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := h.b.git.AddRepo(context.Background(), gitserver.Repo{Name: "notes"}); err != nil {
		t.Fatal(err)
	}
	p := params()
	const url = "https://core.example.ts.net/git/notes.git"
	if len(p.GitPush) != 1 || p.GitPush[0] != (nodeproto.FrideGitPush{URL: url, Push: url}) {
		t.Errorf("push = %+v", p.GitPush)
	}
	if len(p.Identities) != 1 || p.Identities[0].Host != "core.example.ts.net" || !strings.HasPrefix(p.Identities[0].Token, "fgit_i_") {
		t.Errorf("identities = %d", len(p.Identities))
	}
	if startFingerprint(p) != startFingerprint(params()) {
		t.Error("nothing changed, yet the instance would be refreshed")
	}
}

// The git server's repositories go into no snapshot, only their copies,
// and the copies that must stay on the machines go to a node target alone.
func TestGitServerBackups(t *testing.T) {
	t.Parallel()
	l := config.Layout{Root: filepath.Join(t.TempDir(), ".fridolin")}
	work, copies, machines := filepath.Join(l.Git(), "repos"), filepath.Join(l.Git(), "copies"), l.GitMachineCopies()
	node := dataDirExcludes(l.Root, nil)
	cfg := &config.Settings{}
	cfg.DataDir = l.Root
	layout := vaultLayoutOf(cfg, nil, nil)
	vs := &vaultSnapshots{s: &vaultService{}, run: &vaultRun{}, cfg: cfg}
	vs.s.layout.Store(&layout)
	_, cloud := vs.paths(snapshotNightly)
	for name, ex := range map[string][]string{"a node target": node, "the cloud": cloud} {
		if !slices.Contains(ex, work) {
			t.Errorf("%s takes the repositories: %q", name, ex)
		}
		if slices.Contains(ex, copies) || slices.Contains(ex, l.Git()) {
			t.Errorf("%s leaves the copies out: %q", name, ex)
		}
	}
	if slices.Contains(node, machines) || !slices.Contains(cloud, machines) {
		t.Errorf("the copies that stay on the machines: left out of a node target %v, of the cloud %v", slices.Contains(node, machines), slices.Contains(cloud, machines))
	}
}
