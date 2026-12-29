package nodeagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The serve script hands FrIDE the port it serves on as FRIDE_PORT, so
// that its agents' `fride pr` calls that port and not :7777, also with a
// FrIDE that predates serve.port (#815). It runs the script as the VM
// would, with a fake FrIDE that records its environment and fake setsid,
// ip and socat.
func TestInstanceServeGivesFrideItsPort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in the VM's sh")
	}
	home, bin := t.TempDir(), t.TempDir()
	envOut := filepath.Join(t.TempDir(), "env")
	fride := filepath.Join(bin, "fride")
	writeScript(t, fride, `env >"`+envOut+`"; echo "$@" >>"`+envOut+`"`)
	writeScript(t, filepath.Join(bin, "setsid"), `exec "$@"`)
	writeScript(t, filepath.Join(bin, "ip"), `echo "1.1.1.1 via 10.0.0.1 dev eth0 src 10.0.0.2 uid 1000"`)
	writeScript(t, filepath.Join(bin, "socat"), `exit 0`)
	if err := os.MkdirAll(filepath.Join(home, "fride-companion", "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(frideInstanceServe, "f=/opt/fride/bin/fride", "f="+fride, 1)
	if script == frideInstanceServe {
		t.Fatal("the serve script no longer sets f=/opt/fride/bin/fride")
	}
	argv := frideInstanceScript(script, "17850", "17851")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput() // it exits 1 once FrIDE ends, as it should
	b, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("FrIDE never ran: %v\n%s", err, out)
	}
	lines := strings.Split(string(b), "\n")
	for _, want := range []string{"FRIDE_PORT=17850", "FRIDE_HOME=" + filepath.Join(home, "fride-companion", "home"), "serve --under-fridolin --port 17850"} {
		if !slices.Contains(lines, want) {
			t.Errorf("FrIDE ran without %q:\n%s", want, b)
		}
	}
}

// The git-push script sets where each clone pushes to, changes it, takes
// back what it set, and leaves a push address someone else set alone.
func TestInstanceGitPush(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in the VM's sh")
	}
	home := t.TempDir()
	repos := filepath.Join(home, "fride-companion", "repos")
	run := func(argv ...string) string {
		t.Helper()
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "GIT_CONFIG_NOSYSTEM=1"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", argv, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	const from = "https://github.com/you/"
	run(frideInstanceScript(frideInstanceGitPush)...) // with no clones yet
	for _, name := range []string{"app", "lib", "own", "here"} {
		run("git", "init", "-q", filepath.Join(repos, name))
		if name != "here" {
			run("git", "-C", filepath.Join(repos, name), "remote", "add", "origin", from+name)
		}
	}
	if err := os.MkdirAll(filepath.Join(repos, "no repository"), 0o755); err != nil {
		t.Fatal(err)
	}
	run("git", "-C", filepath.Join(repos, "own"), "remote", "set-url", "--push", "origin", "https://example.com/mine")
	push := func(name string) string {
		t.Helper()
		return run("git", "-C", filepath.Join(repos, name), "remote", "get-url", "--push", "origin")
	}
	set := func(want map[string]string, pairs ...string) {
		t.Helper()
		for range 2 { // a second time changes nothing
			run(frideInstanceScript(frideInstanceGitPush, pairs...)...)
			for name, url := range want {
				if got := push(name); got != url {
					t.Errorf("after %q %s pushes to %s, want %s", pairs, name, got, url)
				}
			}
		}
	}
	const core = "https://core.example.ts.net/git/"
	set(map[string]string{"app": core + "app.git", "lib": from + "lib", "own": "https://example.com/mine"},
		from+"app.git", core+"app.git", from+"own", core+"own.git")
	set(map[string]string{"app": core + "app2.git", "lib": core + "lib.git"}, from+"app", core+"app2.git", from+"lib/", core+"lib.git")
	set(map[string]string{"app": from + "app", "lib": core + "lib.git"}, from+"lib.git", core+"lib.git")
	set(map[string]string{"app": from + "app", "lib": from + "lib", "own": "https://example.com/mine"})
	if out := run("git", "-C", filepath.Join(repos, "lib"), "config", "--local", "--list"); strings.Contains(out, "push") {
		t.Errorf("lib's settings still name a push address:\n%s", out)
	}
}
