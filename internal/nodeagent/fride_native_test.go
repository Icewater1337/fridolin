package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// nativeFixture is a node dir with a fake FrIDE and an instance a.
func nativeFixture(t *testing.T) (nativeDriver, string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("native instances run on Linux")
	}
	if os.Geteuid() == 0 {
		t.Skip("as root the driver makes users")
	}
	for _, tool := range []string{"sh", "setsid", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "fride")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveFrideInstance(dir, &FrideInstanceState{Name: "a", Sandbox: "fride-a", Port: 17999, WebhookPort: 17998}); err != nil {
		t.Fatal(err)
	}
	n := nativeDriver{dir: dir, fride: bin}
	if _, _, err := n.run(context.Background(), nil, nil, "create", "--name", "fride-a", "--memory", "3072m"); err != nil {
		t.Fatal(err)
	}
	return n, dir
}

func (n nativeDriver) sh(t *testing.T, script string, args ...string) string {
	t.Helper()
	out, stderr, err := n.run(context.Background(), nil, nil, append([]string{"exec", "fride-a"}, frideInstanceScript(script, args...)...)...)
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	return string(out)
}

// A native instance has a home of its own and a clean environment, runs
// FrIDE through the serve script, shows as running, and stops.
func TestNativeInstanceLifecycle(t *testing.T) {
	// Serial: sets an environment variable the node's processes must not pass on.
	n, _ := nativeFixture(t)
	t.Setenv("FRIDOLIN_NODE_SECRET_FOR_TEST", "hunter2")
	n.sh(t, frideInstanceMkdirs, "fride-companion/home")
	out := n.sh(t, frideInstanceList)
	_, home, _ := n.home("fride-a")
	if !strings.Contains(out, "home="+home) {
		t.Fatalf("the instance's home is not its own: %q (want %s)", out, home)
	}
	if env, _ := n.output(t, "env"); strings.Contains(string(env), "hunter2") || !strings.Contains(string(env), "FRIDE_BIN="+n.fride) {
		t.Fatalf("the node's environment reaches the instance, or FRIDE_BIN is missing:\n%s", env)
	}
	if list, _ := parseSbxList(n.list()); len(list) != 1 || list[0].Name != "fride-a" || list[0].Status != "stopped" {
		t.Fatalf("before serve: %+v", list)
	}
	var stderr bytes.Buffer
	c, err := n.start(nil, &bytes.Buffer{}, &stderr, nil, append([]string{"exec", "fride-a"}, frideInstanceScript(frideInstanceServe, "17999", "17998")...)...)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	defer func() { _ = c.Process.Kill() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		list, _ := parseSbxList(n.list())
		if len(list) == 1 && list[0].Status == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("FrIDE never ran: %+v %s", list, stderr.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, _, err := n.run(context.Background(), nil, nil, "stop", "fride-a"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the held serve did not end after the stop")
	}
	if list, _ := parseSbxList(n.list()); list[0].Status != "stopped" {
		t.Fatalf("after the stop: %+v", list)
	}
	if _, _, err := n.run(context.Background(), nil, nil, "rm", "-f", "fride-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("rm left the home: %v", err)
	}
}

// The token goes to FrIDE, never into an argument or git's config; git's
// helper reads the file FrIDE keeps it in.
func TestNativeTokensStayWhereFrideKeepsThem(t *testing.T) {
	// Serial: shares the fixture's helpers with the lifecycle test, which sets the environment.
	n, _ := nativeFixture(t)
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	st, _ := loadFrideInstance(n.dir, "a")
	o := instanceOps{dir: n.dir, d: n}
	const tok = "example-native-token-value"
	phs, err := o.nativeTokens(context.Background(), st, []nodeproto.FrideIdentity{{ID: "github", Kind: "github", Host: "github.com", Token: tok}})
	if err != nil || phs["github"] != tok {
		t.Fatalf("tokens: %v %v", phs, err)
	}
	_, home, _ := n.home("fride-a")
	cfg, err := os.ReadFile(filepath.Join(home, ".gitconfig"))
	if err != nil || strings.Contains(string(cfg), tok) || !strings.Contains(string(cfg), "secrets/git/github.token") {
		t.Fatalf("git's config: %v\n%s", err, cfg)
	}
	// The helper reads the token from where FrIDE keeps it.
	dir := filepath.Join(home, "fride-companion", "home", "secrets", "git")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "github.token"), []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := n.output(t, "printf 'protocol=https\\nhost=github.com\\n\\n' | git credential fill")
	if err != nil || !strings.Contains(string(got), "password="+tok) || !strings.Contains(string(got), "username=x-access-token") {
		t.Fatalf("git credential fill: %v\n%s", err, got)
	}
}

func TestNativeSetupAndState(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("native instances run on Linux")
	}
	dir := t.TempDir()
	if err := SaveConfig(dir, Config{Core: "127.0.0.1:8766", Name: "node-a"}); err != nil {
		t.Skipf("no config to set up on: %v", err)
	}
	o := FrideHostSetupOptions{Dir: dir, Native: true, FrideBin: "relative/fride", Companion: filepath.Join(dir, "none.json"), Out: &bytes.Buffer{}}
	if err := FrideHostSetup(context.Background(), o); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("a relative binary: %v", err)
	}
	if NativeNode(dir) {
		t.Fatal("a failed setup made the node native")
	}
	if err := saveFrideHost(dir, FrideHostState{Native: true, FrideBin: "fride", Companion: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if h, err := LoadFrideHost(dir); err == nil && h != nil {
		t.Fatalf("a native state with a relative binary loaded: %+v", h)
	}
}

func TestNativeScriptsAreSwapped(t *testing.T) {
	t.Parallel()
	for _, script := range []string{frideInstanceServe, frideInstancePairCode} {
		got := nativeArgv(frideInstanceScript(script))
		if got[2] == script || strings.Contains(got[2], "/opt/fride") || strings.Contains(got[2], "docker.internal") {
			t.Errorf("a script keeps the VM's way:\n%s", got[2])
		}
	}
	if got := nativeArgv(frideInstanceScript(frideInstanceStop)); got[2] != frideInstanceStop {
		t.Error("the stop script changed")
	}
	if got := nativeArgv(frideInstanceScript(frideInstancePrepare)); strings.Contains(got[2], "t=/opt/fride") {
		t.Error("prepare still reads the template's config")
	}
}

// output runs script as the instance's user, which command allows only
// for the node's own scripts.
func (n nativeDriver) output(t *testing.T, script string) ([]byte, error) {
	t.Helper()
	_, home, _ := n.home("fride-a")
	c, err := n.asUser(exec.Command("sh", "-c", script), "a", home)
	if err != nil {
		t.Fatal(err)
	}
	return c.Output()
}

// A script's arguments arrive as data, whatever they hold.
func TestNativeArgumentsAreData(t *testing.T) {
	n, _ := nativeFixture(t)
	odd := "a b'\"$(touch pwned);`x`"
	n.sh(t, frideInstanceMkdirs, odd, "plain")
	_, home, _ := n.home("fride-a")
	for _, p := range []string{odd, "plain"} {
		if _, err := os.Stat(filepath.Join(home, p)); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "pwned")); err == nil {
		t.Fatal("an argument ran as a command")
	}
}

// Natively a size change only records the size: the home keeps what is
// outside the carry, such as ~/.ssh (#1157).
func TestNativeSizeChangeKeepsTheHome(t *testing.T) {
	n, dir := nativeFixture(t)
	if err := saveFrideInstance(dir, &FrideInstanceState{Name: "a", Sandbox: "fride-a", MemoryMB: 3072, Template: "native", Port: 17999, WebhookPort: 17998}); err != nil {
		t.Fatal(err)
	}
	_, home, _ := n.home("fride-a")
	kept := filepath.Join(home, ".ssh", "known_hosts")
	writeTestFile(t, kept, "github.com ssh-ed25519 AAAA")
	a := &Agent{Dir: dir, Logf: func(string, ...any) {}}
	o := instanceOps{dir: dir, d: n, out: &bytes.Buffer{}}
	st, err := a.ensureInstance(context.Background(), o, &FrideHostState{Native: true, FrideBin: n.fride}, nodeproto.FrideInstanceStartParams{Name: "a", MemoryMB: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != "github.com ssh-ed25519 AAAA" {
		t.Fatalf("the size change took ~/.ssh: %v %q", err, got)
	}
	if saved, _ := loadFrideInstance(dir, "a"); st.MemoryMB != 4096 || saved.MemoryMB != 4096 {
		t.Fatalf("size not recorded: %d, saved %+v", st.MemoryMB, saved)
	}
}

// A clone that stalls ends with its context, git and all, though git
// holds the script's output once sh is killed (#1156).
func TestNativeScriptEndsWithItsContext(t *testing.T) {
	n, _ := nativeFixture(t)
	// A server that takes the connection and never answers.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := n.run(ctx, nil, nil, append([]string{"exec", "fride-a"}, frideInstanceScript(frideInstanceClone, "http://"+l.Addr().String()+"/x.git", "x")...)...)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the stalled clone succeeded")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the clone outlived its context by 14 s")
	}
}
