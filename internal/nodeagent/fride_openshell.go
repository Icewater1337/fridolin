package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// FrIDE instances in OpenShell (docs/NODES.md, "FrIDE instances in
// OpenShell"): on a Linux node without virtualization that set up native
// instances, an instance runs in an OpenShell sandbox (its docker
// driver) when OpenShell was installed there at setup, instead of as a
// native FrIDE. openshellDriver answers the sbx calls instanceOps makes
// with the openshell CLI, as nativeDriver does natively: the sandbox is
// made from the core's FrIDE template with the instance's memory and a
// policy (fride_openshell_policy.go) that the gateway enforces; its git
// tokens are OpenShell providers, which the sandbox sees as placeholders.
// The Claude login is inside the sandbox, as with sbx.

// TestedOpenShellVersion is the OpenShell release the driver was written
// against; setup notes another.
const TestedOpenShellVersion = "0.1.13"

// openshellDriver is the sbxDriver of a node whose instances run in
// OpenShell: path is the openshell CLI, dir the node's state dir.
type openshellDriver struct {
	path, dir string
	// env is added to every call's environment (tests: the fake's dir).
	env []string
}

var _ sbxDriver = openshellDriver{}

// openshellEnv is the environment the CLI runs with: the agent's,
// without credentials, and without telemetry (the owner's decision,
// #1061; the gateway's unit sets it too, docs/NODES.md).
func openshellEnv(base []string) []string {
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(sbxDropped, name) && name != "OPENSHELL_TELEMETRY_ENABLED" {
			out = append(out, kv)
		}
	}
	return append(out, "OPENSHELL_TELEMETRY_ENABLED=false")
}

// cmd is the call of openshell with args.
func (d openshellDriver) cmd(ctx context.Context, stdin io.Reader, env []string, args []string) *exec.Cmd {
	var c *exec.Cmd
	if ctx == nil {
		c = exec.Command(d.path, args...)
	} else {
		c = exec.CommandContext(ctx, d.path, args...)
	}
	c.Env = slices.Concat(openshellEnv(c.Environ()), d.env, env)
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	c.Stdin = stdin
	return c
}

// cli runs openshell with args to the end.
func (d openshellDriver) cli(ctx context.Context, stdin io.Reader, env []string, args ...string) ([]byte, []byte, error) {
	c := d.cmd(ctx, stdin, env, args)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	return out.Bytes(), errb.Bytes(), err
}

func (openshellDriver) unavailable() string {
	if runtime.GOOS != "linux" {
		return "FrIDE instances in OpenShell run on Linux only"
	}
	return ""
}

// hostFolder is the node's own folder: 0700.
func (openshellDriver) hostFolder(dir string) error { return os.Chmod(dir, 0o700) }

func (openshellDriver) secretCommand(string) (string, error) {
	return "", errors.New("an OpenShell instance's tokens are providers, not sbx secrets")
}

// run answers the sbx calls instanceOps makes.
func (d openshellDriver) run(ctx context.Context, stdin io.Reader, env []string, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 {
		return nil, nil, errors.New("openshell: no call")
	}
	switch args[0] {
	case "version":
		return d.cli(ctx, nil, nil, "--version")
	case "ls":
		out, stderr, err := d.cli(ctx, nil, nil, "sandbox", "list", "-o", "json")
		if err != nil {
			return out, stderr, err
		}
		rows, err := openshellList(out)
		return rows, stderr, err
	case "create":
		return d.create(ctx, args[1:])
	case "exec":
		sandbox, argv := nativeExecArgs(args[1:])
		return d.cli(ctx, stdin, env, d.execArgs(sandbox, argv)...)
	case "stop":
		return d.cli(ctx, nil, nil, "sandbox", "stop", args[len(args)-1])
	case "rm":
		return d.cli(ctx, nil, nil, "sandbox", "delete", args[len(args)-1])
	case "cp":
		return d.copy(ctx, args[1:])
	}
	// policy is applyRules' (openshellRules), secret the tokens'
	// (openshellTokens); sbx's settings and templates have no match.
	return nil, nil, fmt.Errorf("openshell: %q is not something an OpenShell instance does", args[0])
}

// start runs an exec held open (serve, tar). Before serve it forwards
// the instance's FrIDE port from the node's loopback into the sandbox
// (sbx did that with create -p); the forward ends with the sandbox.
func (d openshellDriver) start(stdin io.Reader, stdout, stderr io.Writer, env []string, args ...string) (*exec.Cmd, error) {
	if len(args) == 0 || args[0] != "exec" {
		return nil, errors.New("openshell: only exec is held open")
	}
	sandbox, argv := nativeExecArgs(args[1:])
	if len(argv) > 4 && argv[0] == "sh" && strings.HasPrefix(argv[2], frideInstanceScriptPrefix+"serve\n") {
		port := argv[4]
		if _, err := strconv.Atoi(port); err != nil {
			return nil, fmt.Errorf("openshell: serve's port %q", port)
		}
		// A forward left from before would hold the port.
		_, _, _ = d.cli(context.Background(), nil, nil, "forward", "stop", port, sandbox)
		if _, errb, err := d.cli(context.Background(), nil, nil, "forward", "start", "127.0.0.1:"+port, sandbox, "-d"); err != nil {
			return nil, fmt.Errorf("openshell could not forward 127.0.0.1:%s to %s: %w", port, sandbox, sbxError(err, errb))
		}
	}
	// A run ends by itself or through sandbox.stop, never by a context.
	c := d.cmd(nil, stdin, env, d.execArgs(sandbox, argv))
	c.Stdout, c.Stderr = stdout, stderr
	return c, c.Start()
}

// execArgs is argv run in sandbox, without a terminal or a login shell,
// as the image's user (OpenShell has no exec as root; the history the
// sbx driver reads as root is that user's).
func (d openshellDriver) execArgs(sandbox string, argv []string) []string {
	return slices.Concat([]string{"sandbox", "exec", "-n", sandbox, "--no-tty", "--no-login-shell", "--"}, openshellArgv(argv))
}

// create is sbx create: the sandbox from the template (-t) with the
// memory, and the policy's filesystem part, which OpenShell takes only
// now (with the baseline's network rules; applyRules sets the rest).
// sbx's port (-p), its network denies, caches and Docker disk have no
// match: the port is forwarded at serve, nothing is reachable unless the
// policy says so, and no host folder goes in.
func (d openshellDriver) create(ctx context.Context, args []string) ([]byte, []byte, error) {
	var name, memory, tpl string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--name":
			name = args[i+1]
		case "--memory":
			memory = args[i+1]
		case "-t":
			tpl = args[i+1]
		}
	}
	if !frideInstanceSandboxRe.MatchString(name) || tpl == "" {
		return nil, nil, fmt.Errorf("openshell create: %q from %q is not a sandbox of fridolin's", name, tpl)
	}
	mb, err := strconv.Atoi(strings.TrimSuffix(memory, "m"))
	if err != nil || mb <= 0 {
		return nil, nil, fmt.Errorf("openshell create: memory %q", memory)
	}
	file, err := d.writePolicy(name, frideInstanceBaseline, nil)
	if err != nil {
		return nil, nil, err
	}
	return d.cli(ctx, nil, nil, "sandbox", "create", "--name", name, "--from", tpl, "--memory", strconv.Itoa(mb)+"Mi",
		"--policy", file, "--detach")
}

// writePolicy writes sandbox's policy for rules and repos to its
// instance's folder and returns the file.
func (d openshellDriver) writePolicy(sandbox string, rules, repos []string) (string, error) {
	b, err := openshellPolicy(rules, repos)
	if err != nil {
		return "", err
	}
	dir := frideInstanceDir(d.dir, strings.TrimPrefix(sandbox, frideInstanceSandboxPrefix))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file := filepath.Join(dir, "openshell-policy.yaml")
	return file, fsx.WriteFileAtomic(file, append(b, '\n'), 0o600, false)
}

// copy is sbx cp: SANDBOX:PATH to a folder (download), or a path into
// SANDBOX:DIR/ (upload).
func (d openshellDriver) copy(ctx context.Context, args []string) ([]byte, []byte, error) {
	if len(args) != 2 {
		return nil, nil, errors.New("openshell cp: two arguments")
	}
	if sb, p, ok := strings.Cut(args[0], ":"); ok && frideInstanceSandboxRe.MatchString(sb) {
		return d.cli(ctx, nil, nil, "sandbox", "download", sb, p, args[1])
	}
	if sb, p, ok := strings.Cut(args[1], ":"); ok && frideInstanceSandboxRe.MatchString(sb) {
		return d.cli(ctx, nil, nil, "sandbox", "upload", sb, args[0], p, "--no-git-ignore")
	}
	return nil, nil, fmt.Errorf("openshell cp: neither %q nor %q is in a sandbox", args[0], args[1])
}

// openshellList turns `openshell sandbox list -o json` into sbx's ls
// rows: running when the phase is Ready, stopped when Stopped or
// Suspended, else the phase in lower case.
func openshellList(out []byte) ([]byte, error) {
	var l struct {
		Sandboxes []struct {
			Name  string `json:"name"`
			Phase string `json:"phase"`
		} `json:"sandboxes"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("openshell sandbox list printed what this node does not read: %w", err)
	}
	rows := []map[string]string{}
	for _, s := range l.Sandboxes {
		status := strings.ToLower(s.Phase)
		switch status {
		case "ready":
			status = "running"
		case "stopped", "suspended":
			status = "stopped"
		}
		rows = append(rows, map[string]string{"name": s.Name, "status": status})
	}
	return json.Marshal(rows)
}

// frideInstanceServeOpenShell is serve in an OpenShell sandbox: FrIDE on
// the sandbox's loopback, where the node's forward reaches it, and a
// forwarder from the loopback's $2 to the node's webhook, which the
// sandbox reaches as host.openshell.internal (its policy allows that
// port only).
const frideInstanceServeOpenShell = `# fride-instance: serve
set -u
c="$HOME/fride-companion"
h="$c/home"
f=/opt/fride/bin/fride
pidf="$h/fride.pid"
pid=$(cat "$pidf" 2>/dev/null || true)
case "$pid" in '' | *[!0-9]*) pid= ;; esac
if [ -n "$pid" ] && [ "$(cat "/proc/$pid/comm" 2>/dev/null)" = fride ]; then
	echo "FrIDE runs ($pid)."
else
	[ -z "$pid" ] || { kill -TERM -"$pid" 2>/dev/null; sleep 1; }
	[ -x "$f" ] || { echo "the template has no FrIDE" >&2; exit 2; }
	cd "$h"
	FRIDE_HOME="$h" FRIDE_PORT="$1" setsid sh -c 'socat "TCP-LISTEN:$2,bind=127.0.0.1,fork,reuseaddr" "TCP:host.openshell.internal:$2" &
exec "$0" serve --under-fridolin --port "$1"' "$f" "$1" "$2" >>"$h/serve.log" 2>&1 </dev/null &
	pid=$!
	echo "$pid" >"$pidf"
	echo "Started FrIDE ($pid) on 127.0.0.1:$1."
fi
while kill -0 "$pid" 2>/dev/null; do sleep 2; done
echo "FrIDE ($pid) ended; its log is $h/serve.log in the sandbox." >&2
exit 1
`

// openshellArgv swaps serve for its OpenShell version.
func openshellArgv(argv []string) []string {
	if len(argv) < 3 || argv[0] != "sh" || argv[1] != "-c" || !strings.HasPrefix(argv[2], frideInstanceScriptPrefix+"serve\n") {
		return argv
	}
	out := slices.Clone(argv)
	out[2] = frideInstanceServeOpenShell
	return out
}

// openshellRules sets the sandbox's whole policy for want and the
// instance's repos: OpenShell reloads its network part live.
func (o instanceOps) openshellRules(ctx context.Context, d openshellDriver, st *FrideInstanceState, want, repos []string) error {
	file, err := d.writePolicy(st.Sandbox, want, repos)
	if err != nil {
		return err
	}
	if _, stderr, err := d.cli(ctx, nil, nil, "policy", "set", st.Sandbox, "--policy", file, "--wait"); err != nil {
		return fmt.Errorf("openshell could not set the policy of %s: %w", st.Sandbox, sbxError(err, stderr))
	}
	if !slices.Equal(st.Rules, want) {
		o.say("%s may reach %s (OpenShell, enforced).", st.Name, strings.Join(want, ", "))
	}
	st.Rules = slices.Clone(want)
	return nil
}

// openshellProfile is the provider profile of an instance's git host: its
// token in the env var name (and GitHub's own for github.com, so gh
// finds it), resolved only towards the host (and api.github.com), read
// and fetch only; push and writes are the policy's (openshellPolicy).
func openshellProfile(host, envName string) ([]byte, string) {
	name, _ := hostPort(host)
	id := "fridolin-git-" + strings.NewReplacer(".", "-", ":", "-").Replace(host)
	envs := []string{envName}
	type ep = map[string]any
	read := []map[string]any{{"allow": map[string]string{"method": "GET", "path": "**"}}, {"allow": map[string]string{"method": "HEAD", "path": "**"}},
		{"allow": map[string]string{"method": "POST", "path": "/**/git-upload-pack"}}}
	_, rule := hostPort(host)
	port, _ := strconv.Atoi(rule[strings.LastIndexByte(rule, ':')+1:])
	endpoints := []ep{{"host": name, "port": port, "protocol": "rest", "enforcement": "enforce", "rules": read}}
	if host == githubHost {
		envs = append(envs, "GITHUB_TOKEN", "GH_TOKEN")
		endpoints = append(endpoints, ep{"host": "api.github.com", "port": 443, "protocol": "rest", "enforcement": "enforce", "access": "read-only"})
	}
	b, _ := json.MarshalIndent(map[string]any{
		"id": id, "display_name": "fridolin git " + host, "description": "A FrIDE instance's git identity for " + host, "category": "source_control",
		"credentials": []map[string]any{{"name": "token", "env_vars": envs, "required": true, "auth_style": "bearer", "header_name": "authorization"}},
		"endpoints":   endpoints,
		"binaries":    []string{"/**"},
	}, "", "  ")
	return b, id
}

// openshellEnvName is the env var an instance's token for host is in.
func openshellEnvName(host string) string {
	return "FRIDOLIN_GIT_" + strings.ToUpper(strings.NewReplacer(".", "_", "-", "_", ":", "_").Replace(host))
}

// openshellProvider is the provider of sandbox's token for host.
func openshellProvider(sandbox, host string) string {
	return sandbox + "-" + strings.NewReplacer(".", "-", ":", "-").Replace(host)
}

// openshellTokens hands the identities to an OpenShell instance: each
// host's token becomes a provider (made, or updated with the new token)
// attached to the sandbox, whose placeholder
// (openshell:resolve:env:NAME) the sandbox's FrIDE and git's credential
// helper get; OpenShell's proxy puts the token in its place towards the
// host only. The token goes to the CLI in its environment, never as an
// argument, and the node keeps no copy. Hosts no identity has any more
// lose their provider and helper.
func (o instanceOps) openshellTokens(ctx context.Context, d openshellDriver, st *FrideInstanceState, ids []nodeproto.FrideIdentity) (map[string]string, error) {
	phs := map[string]string{}
	have := map[string]bool{}
	for _, id := range ids {
		host := strings.ToLower(id.Host)
		have[host] = true
		if id.Token == "" {
			continue
		}
		tok, err := CheckHostToken(id.Token)
		if err != nil {
			return nil, fmt.Errorf("identity %s: %w", id.ID, err)
		}
		redact := func(err error, stderr []byte) error {
			return errors.New(strings.ReplaceAll(sbxError(err, stderr).Error(), tok, "…"))
		}
		envName := openshellEnvName(host)
		profile, typ := openshellProfile(host, envName)
		file := filepath.Join(frideInstanceDir(o.dir, st.Name), "openshell-profile-"+typ+".yaml")
		if err := fsx.WriteFileAtomic(file, profile, 0o600, false); err != nil {
			return nil, err
		}
		if _, stderr, err := d.cli(ctx, nil, nil, "provider", "profile", "import", "-f", file); err != nil && !openshellExists(stderr) {
			return nil, fmt.Errorf("identity %s: openshell could not import the profile for %s: %w", id.ID, host, sbxError(err, stderr))
		}
		prov := openshellProvider(st.Sandbox, host)
		env := []string{envName + "=" + tok}
		_, stderr, err := d.cli(ctx, nil, env, "provider", "create", "--name", prov, "--type", typ, "--credential", envName)
		if err != nil && openshellExists(stderr) {
			_, stderr, err = d.cli(ctx, nil, env, "provider", "update", prov, "--credential", envName)
		}
		if err != nil {
			return nil, fmt.Errorf("identity %s: openshell's provider for %s: %w", id.ID, host, redact(err, stderr))
		}
		if _, stderr, err := d.cli(ctx, nil, nil, "sandbox", "provider", "attach", st.Sandbox, prov, "--wait"); err != nil && !openshellExists(stderr) {
			return nil, fmt.Errorf("identity %s: attaching the provider for %s: %w", id.ID, host, redact(err, stderr))
		}
		ph := "openshell:resolve:env:" + envName
		if err := o.exec(ctx, st.Sandbox, nil, frideInstanceCredential, "https://"+host, gitUser(host), ph); err != nil {
			return nil, fmt.Errorf("identity %s: git's credential helper: %w", id.ID, err)
		}
		phs[id.ID] = ph
	}
	for _, old := range st.Identities {
		host := strings.ToLower(old.Host)
		if have[host] {
			continue
		}
		_, _, _ = d.cli(ctx, nil, nil, "sandbox", "provider", "detach", st.Sandbox, openshellProvider(st.Sandbox, host))
		if err := d.removeProvider(ctx, st.Sandbox, host); err != nil {
			return nil, err
		}
		if err := o.exec(ctx, st.Sandbox, nil, frideInstanceUncredential, "https://"+host); err != nil {
			return nil, fmt.Errorf("taking the credential helper for %s: %w", host, err)
		}
	}
	return phs, nil
}

// removeProvider deletes the provider of sandbox's token for host from
// the gateway, which keeps the token.
func (d openshellDriver) removeProvider(ctx context.Context, sandbox, host string) error {
	if _, stderr, err := d.cli(ctx, nil, nil, "provider", "delete", openshellProvider(sandbox, host)); err != nil && !openshellMissing(stderr) {
		return fmt.Errorf("taking openshell's provider for %s: %w", host, sbxError(err, stderr))
	}
	return nil
}

// removeProviders deletes the providers of the instance's identities,
// once its sandbox is gone.
func (d openshellDriver) removeProviders(ctx context.Context, st *FrideInstanceState) error {
	var errs []error
	for _, id := range st.Identities {
		errs = append(errs, d.removeProvider(ctx, st.Sandbox, strings.ToLower(id.Host)))
	}
	return errors.Join(errs...)
}

// openshellExists and openshellMissing read OpenShell's answer that
// something is there already, or not at all.
// shortcut: matched on the message, not a code; check against the
// pinned release's wording in the pilot.
func openshellExists(stderr []byte) bool {
	s := strings.ToLower(string(stderr))
	return strings.Contains(s, "already exists") || strings.Contains(s, "already attached")
}

func openshellMissing(stderr []byte) bool {
	s := strings.ToLower(string(stderr))
	return strings.Contains(s, "not found") || strings.Contains(s, "does not exist")
}

// openshellProblem says what keeps the node from running instances in
// OpenShell, "" when nothing: Linux, the CLI, a connected gateway, a
// kernel with Landlock ABI 3 (6.2) and cgroups v2. A version other than
// the tested one is a note (version), not a problem.
func openshellProblem(ctx context.Context, d openshellDriver) (problem, version string) {
	if why := d.unavailable(); why != "" {
		return why, ""
	}
	out, stderr, err := d.cli(ctx, nil, nil, "--version")
	if err != nil {
		return "openshell does not run (" + d.path + "): " + orUnknownErr(firstLine(stderr), err), ""
	}
	version = strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(firstLine(out), "openshell")), "v")
	out, stderr, err = d.cli(ctx, nil, nil, "status", "-o", "json")
	var st struct {
		Status string `json:"status"`
	}
	if err != nil || json.Unmarshal(out, &st) != nil || !strings.HasPrefix(st.Status, "connected") {
		why := orUnknown(st.Status)
		if err != nil {
			why = orUnknownErr(firstLine(stderr), err)
		}
		return "OpenShell's gateway is not connected (openshell status: " + why + "): systemctl --user status openshelld", version
	}
	if rel, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil && !kernelAtLeast(string(rel), 6, 2) {
		return "OpenShell needs Linux 6.2 or later (Landlock ABI 3); this kernel is " + strings.TrimSpace(string(rel)), version
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return "OpenShell needs cgroups v2, which this machine does not mount at /sys/fs/cgroup", version
	}
	return "", version
}

// kernelAtLeast reports whether the kernel release rel (6.8.0-45-generic)
// is major.minor or later.
func kernelAtLeast(rel string, major, minor int) bool {
	parts := strings.SplitN(strings.TrimSpace(rel), ".", 3)
	if len(parts) < 2 {
		return false
	}
	ma, err1 := strconv.Atoi(parts[0])
	mis := parts[1]
	if i := strings.IndexFunc(mis, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		mis = mis[:i]
	}
	mi, err2 := strconv.Atoi(mis)
	if err1 != nil || err2 != nil {
		return false
	}
	return ma > major || ma == major && mi >= minor
}
