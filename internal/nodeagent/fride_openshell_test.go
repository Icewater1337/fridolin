package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// fakeOpenshell is a fake openshell CLI in a folder of its own: it logs
// each call (the telemetry setting, whether a token came in its
// environment, the arguments, split by US and ended by RS, since a
// script argument has line breaks) to calls.log, answers --version, status
// and sandbox list, and says a provider exists when the file exists does.
const fakeOpenshell = `#!/bin/sh
d=$(dirname "$0")
{ printf 'TEL=%s TOK=%s' "$OPENSHELL_TELEMETRY_ENABLED" "${FRIDOLIN_GIT_GITHUB_COM:+set}"; for a; do printf '\037%s' "$a"; done; printf '\036'; } >>"$d/calls.log"
case "$1 $2" in
"--version "*) echo "openshell 0.1.13" ;;
"status -o") cat "$d/status.json" 2>/dev/null || echo '{"status":"connected","gateway":"openshell"}' ;;
"sandbox list") echo '{"sandboxes":[{"name":"fride-a","phase":"Ready"},{"name":"fride-b","phase":"Stopped"},{"name":"fride-c","phase":"Provisioning"}],"next_page_token":""}' ;;
"provider create") if [ -f "$d/exists" ]; then echo "error: provider already exists" >&2; exit 1; fi ;;
esac
exit 0
`

type openshellCall struct {
	env  string
	args []string
}

func openshellFixture(t *testing.T) (openshellDriver, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake is a shell script")
	}
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "openshell"), []byte(fakeOpenshell), 0o755); err != nil {
		t.Fatal(err)
	}
	return openshellDriver{path: filepath.Join(fake, "openshell"), dir: t.TempDir()}, fake
}

func openshellCalls(t *testing.T, fake string) []openshellCall {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fake, "calls.log"))
	if err != nil {
		t.Fatal(err)
	}
	var out []openshellCall
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\x1e"), "\x1e") {
		parts := strings.Split(line, "\x1f")
		out = append(out, openshellCall{env: parts[0], args: parts[1:]})
	}
	return out
}

func openshellCalled(calls []openshellCall, args ...string) *openshellCall {
	for i := range calls {
		if len(calls[i].args) >= len(args) && slices.Equal(calls[i].args[:len(args)], args) {
			return &calls[i]
		}
	}
	return nil
}

// fride-host.json decides the driver: OpenShell's on a native node set up
// with it, native without, sbx's (nil here) on a sandbox host; and only
// sandboxes (sbx's or OpenShell's) need the core's template.
func TestOpenshellDriverSelection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, c := range []struct {
		h         FrideHostState
		want      string
		template  bool
		templated string
	}{
		{FrideHostState{Native: true, FrideBin: "/usr/local/bin/fride", Companion: json.RawMessage(`{}`), OpenShell: "/usr/bin/openshell"}, "openshell", true, "ghcr.io/o/t:v1"},
		{FrideHostState{Native: true, FrideBin: "/usr/local/bin/fride", Companion: json.RawMessage(`{}`)}, "native", false, "native"},
		{FrideHostState{FromCore: true}, "sbx", true, "ghcr.io/o/t:v1"},
	} {
		if err := saveFrideHost(dir, c.h); err != nil {
			t.Fatal(err)
		}
		h, err := LoadFrideHost(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := "sbx"
		switch d := h.driver(dir, nil).(type) {
		case openshellDriver:
			got = "openshell"
			if d.path != c.h.OpenShell || d.dir != dir {
				t.Errorf("openshell driver %+v", d)
			}
		case nativeDriver:
			got = "native"
		}
		tpl, _, err := h.templateFor("ghcr.io/o/t:v1")
		if got != c.want || h.needsTemplate() != c.template || err != nil || tpl != c.templated {
			t.Errorf("%+v: driver %s, needs template %v, template %q (%v); want %s, %v, %q", c.h, got, h.needsTemplate(), tpl, err, c.want, c.template, c.templated)
		}
	}
	if (*FrideHostState)(nil).driver(dir, nil) != nil {
		t.Error("no setup has a driver")
	}
	a := &Agent{Dir: dir}
	_ = saveFrideHost(dir, FrideHostState{Native: true, FrideBin: "/usr/local/bin/fride", Companion: json.RawMessage(`{}`), OpenShell: "/usr/bin/openshell"})
	if _, ok := a.sbx().(openshellDriver); !ok || !a.nativeHost() {
		t.Errorf("the agent's driver is %T", a.sbx())
	}
	if _, ok := (FrideInstanceOptions{Dir: dir}).ops().d.(openshellDriver); !ok {
		t.Error("the CLI's instance ops do not use OpenShell")
	}
}

// The sbx calls instanceOps makes become openshell's, always with
// telemetry off: create from the template with the memory and the
// policy, exec without a terminal, ls in sbx's form, cp both ways, rm.
func TestOpenshellDriverCalls(t *testing.T) {
	t.Parallel()
	d, fake := openshellFixture(t)
	ctx := context.Background()
	if _, _, err := d.run(ctx, nil, nil, "create", "--name", "fride-a", "--memory", "3072m", "-t", "ghcr.io/o/t:v1", "--pull", "missing",
		"-p", "127.0.0.1:47000:47000", "--deny-network", "downloads.claude.ai", "claude"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.run(ctx, strings.NewReader("x"), nil, "exec", "-u", "root", "fride-a", "tar", "-cz", "-C", "/home/agent", ".claude"); err != nil { // personal-data:ignore (the image's sandbox user)
		t.Fatal(err)
	}
	out, _, err := d.run(ctx, nil, nil, "ls", "--json")
	if err != nil {
		t.Fatal(err)
	}
	list, ok := parseSbxList(out)
	if !ok || len(list) != 3 || list[0].Status != "running" || list[1].Status != "stopped" || list[2].Status != "provisioning" {
		t.Errorf("ls: %s", out)
	}
	for _, args := range [][]string{{"cp", "fride-a:/srv/x/.claude", "/tmp/h/"}, {"cp", "/tmp/h/.claude", "fride-a:/srv/x/"}, {"stop", "fride-a"}, {"rm", "-f", "fride-a"}} {
		if _, _, err := d.run(ctx, nil, nil, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, bad := range [][]string{{"policy", "allow", "network"}, {"secret", "ls"}, {"cp", "/a", "/b"}, {"create", "--name", "other", "-t", "x", "--memory", "1m"}} {
		if _, _, err := d.run(ctx, nil, nil, bad...); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
	calls := openshellCalls(t, fake)
	for _, c := range calls {
		if !strings.HasPrefix(c.env, "TEL=false ") {
			t.Errorf("%v ran with %s, want telemetry off", c.args, c.env)
		}
	}
	policy := filepath.Join(frideInstanceDir(d.dir, "a"), "openshell-policy.yaml")
	for _, want := range [][]string{
		{"sandbox", "create", "--name", "fride-a", "--from", "ghcr.io/o/t:v1", "--memory", "3072Mi", "--policy", policy, "--detach"},
		{"sandbox", "exec", "-n", "fride-a", "--no-tty", "--no-login-shell", "--", "tar", "-cz"},
		{"sandbox", "list", "-o", "json"},
		{"sandbox", "download", "fride-a", "/srv/x/.claude", "/tmp/h/"},
		{"sandbox", "upload", "fride-a", "/tmp/h/.claude", "/srv/x/", "--no-git-ignore"},
		{"sandbox", "stop", "fride-a"},
		{"sandbox", "delete", "fride-a"},
	} {
		if openshellCalled(calls, want...) == nil {
			t.Errorf("no call %v in %v", want, calls)
		}
	}
	if c := openshellCalled(calls, "sandbox", "create"); c != nil && len(c.args) != 11 {
		t.Errorf("create passes more than its own flags: %v", c.args)
	}
	b, err := os.ReadFile(policy)
	if err != nil || !bytes.Contains(b, []byte(`"enforcement": "enforce"`)) || bytes.Contains(b, []byte(`"audit"`)) {
		t.Errorf("the create policy: %v\n%s", err, b)
	}
}

// serve gets the OpenShell script and the forward of FrIDE's port first.
func TestOpenshellServeForwardsThePort(t *testing.T) {
	t.Parallel()
	d, fake := openshellFixture(t)
	c, err := d.start(nil, nil, nil, nil, append([]string{"exec", "fride-a"}, frideInstanceScript(frideInstanceServe, "47000", "47001")...)...)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Wait()
	calls := openshellCalls(t, fake)
	fwd := slices.IndexFunc(calls, func(c openshellCall) bool {
		return slices.Equal(c.args, []string{"forward", "start", "127.0.0.1:47000", "fride-a", "-d"})
	})
	exec := slices.IndexFunc(calls, func(c openshellCall) bool { return len(c.args) > 1 && c.args[1] == "exec" })
	if fwd < 0 || exec < fwd {
		t.Fatalf("forward then exec: %v", calls)
	}
	script := calls[exec].args[slices.Index(calls[exec].args, "-c")+1]
	if script != frideInstanceServeOpenShell || !strings.Contains(script, "host.openshell.internal:$2") || strings.Contains(script, "host.docker.internal") {
		t.Errorf("serve ran %q", script)
	}
	if _, err := d.start(nil, nil, nil, nil, "create", "--name", "fride-a"); err == nil {
		t.Error("start held something other than exec")
	}
}

// A token becomes a provider whose value only the CLI's environment
// carries; the sandbox gets OpenShell's placeholder, git's helper hands
// it out, a provider there already is updated, and a host no identity
// has any more loses its provider.
func TestOpenshellTokens(t *testing.T) {
	t.Parallel()
	d, fake := openshellFixture(t)
	o := instanceOps{dir: d.dir, d: d}
	st := &FrideInstanceState{Name: "a", Sandbox: "fride-a", Identities: []FrideInstanceIdentity{{ID: "old", Host: "git.example.com"}}}
	const tok = "ghs_madeUpToken123" // personal-data:ignore (a made-up token)
	ids := []nodeproto.FrideIdentity{{ID: "gh", Kind: "github", Host: "github.com", Token: tok}}
	phs, err := o.openshellTokens(context.Background(), d, st, ids)
	if err != nil {
		t.Fatal(err)
	}
	if phs["gh"] != "openshell:resolve:env:FRIDOLIN_GIT_GITHUB_COM" {
		t.Errorf("placeholders %v", phs)
	}
	if err := os.WriteFile(filepath.Join(fake, "exists"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := o.openshellTokens(context.Background(), d, st, ids); err != nil {
		t.Fatal(err)
	}
	calls := openshellCalls(t, fake)
	for _, c := range calls {
		if slices.ContainsFunc(c.args, func(a string) bool { return strings.Contains(a, tok) }) {
			t.Fatalf("the token is an argument: %v", c.args)
		}
	}
	for _, want := range [][]string{
		{"provider", "profile", "import", "-f"},
		{"provider", "create", "--name", "fride-a-github-com", "--type", "fridolin-git-github-com", "--credential", "FRIDOLIN_GIT_GITHUB_COM"},
		{"provider", "update", "fride-a-github-com", "--credential", "FRIDOLIN_GIT_GITHUB_COM"},
		{"sandbox", "provider", "attach", "fride-a", "fride-a-github-com", "--wait"},
		{"provider", "delete", "fride-a-git-example-com"},
	} {
		c := openshellCalled(calls, want...)
		if c == nil {
			t.Errorf("no call %v", want)
			continue
		}
		if want[1] == "create" || want[1] == "update" {
			if !strings.Contains(c.env, "TOK=set") {
				t.Errorf("%v without the token in its environment", want)
			}
		}
	}
	st.Identities = []FrideInstanceIdentity{{ID: "gh", Host: "github.com"}}
	if err := d.removeProviders(context.Background(), st); err != nil || openshellCalled(openshellCalls(t, fake), "provider", "delete", "fride-a-github-com") == nil {
		t.Errorf("removing the instance leaves its provider: %v", err)
	}
	helper := openshellCalled(calls, "sandbox", "exec", "-n", "fride-a")
	if helper == nil || !slices.Contains(helper.args, "openshell:resolve:env:FRIDOLIN_GIT_GITHUB_COM") || !slices.Contains(helper.args, "x-access-token") {
		t.Errorf("git's credential helper: %+v", helper)
	}
	profile, err := os.ReadFile(filepath.Join(frideInstanceDir(d.dir, "a"), "openshell-profile-fridolin-git-github-com.yaml"))
	if err != nil || bytes.Contains(profile, []byte("receive-pack")) || !bytes.Contains(profile, []byte(`"GH_TOKEN"`)) {
		t.Errorf("the profile grants push or misses gh's variable: %v\n%s", err, profile)
	}
}

// The checks that decide whether setup uses OpenShell.
func TestOpenshellProblem(t *testing.T) {
	t.Parallel()
	for rel, want := range map[string]bool{"6.8.0-45-generic": true, "6.2.0": true, "6.1.112": false, "5.15.0-1": false, "7.0.14": true, "6.2-rc1": true, "x": false} {
		if got := kernelAtLeast(rel, 6, 2); got != want {
			t.Errorf("kernel %s: %v, want %v", rel, got, want)
		}
	}
	d, fake := openshellFixture(t)
	if err := os.WriteFile(filepath.Join(fake, "status.json"), []byte(`{"status":"disconnected"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if problem, version := openshellProblem(context.Background(), d); !strings.Contains(problem, "not connected") || version != "0.1.13" {
		t.Errorf("a disconnected gateway: %q, version %q", problem, version)
	}
	if problem, _ := openshellProblem(context.Background(), openshellDriver{path: filepath.Join(fake, "none")}); !strings.Contains(problem, "does not run") && runtime.GOOS == "linux" {
		t.Errorf("no CLI: %q", problem)
	}
}

// setup --native records OpenShell when it is ready (and needs no native
// tools then); a FrIDE binary that is not there does not matter.
func TestOpenshellSetup(t *testing.T) {
	t.Parallel()
	d, _ := openshellFixture(t)
	if problem, _ := openshellProblem(context.Background(), d); problem != "" {
		t.Skipf("this machine cannot run OpenShell: %s", problem)
	}
	dir := t.TempDir()
	if err := SaveConfig(dir, Config{Core: "127.0.0.1:8766", Name: "node-a"}); err != nil {
		t.Skipf("no config to set up on: %v", err)
	}
	companion := filepath.Join(dir, "companion.json")
	if err := os.WriteFile(companion, []byte(`{"companion":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o := FrideHostSetupOptions{Dir: dir, Native: true, FrideBin: "/nonexistent/fride", Companion: companion, OpenShell: d.path, Out: &out}
	if err := FrideHostSetup(context.Background(), o); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	h, err := LoadFrideHost(dir)
	if err != nil || h == nil || h.OpenShell != d.path || !h.Native {
		t.Fatalf("fride-host.json: %+v %v", h, err)
	}
	if !strings.Contains(out.String(), "OpenShell") {
		t.Errorf("setup said %q", out.String())
	}
	if err := saveFrideInstance(dir, &FrideInstanceState{Name: "a", Sandbox: "fride-a", Port: 17999, WebhookPort: 17998}); err != nil {
		t.Fatal(err)
	}
	o.NoOpenShell = true
	if err := FrideHostSetup(context.Background(), o); err == nil || !strings.Contains(err.Error(), "other kind") {
		t.Errorf("switching to native under an OpenShell instance: %v", err)
	}
}
