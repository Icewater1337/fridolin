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
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/platform"
)

// FrIDE instances without a VM (docs/NODES.md, "FrIDE instances without a
// VM"): on a node the owner marked for it (fride-host.json "native", and
// the core's fride.instances.<name>.native_nodes), an instance is a
// native FrIDE of its own, with its own home, repositories, workspaces and
// ports, as the companion on a node is. nativeDriver answers the few sbx
// calls instanceOps makes, so that the same start, stop, history and
// identity code runs on it: a sandbox is a folder (and, when the node runs
// as root, a user of its own), an exec is a process of that user.
//
// It cannot enforce what the VM did: no network allowlist, no memory
// limit (the size is only used to count room), and the instance's user
// can read what its permissions allow on the machine. That is weaker
// isolation, and the owner's explicit choice.

// frideNativeDir is the folder of an instance's home under its state (a
// node that does not run as root; as root, fride-NAME under /home).
const frideNativeDir = "native-home"

// nativeDriver is the sbxDriver of a node with native instances; dir is
// the node's state dir.
type nativeDriver struct {
	dir string
	// fride is the FrIDE binary every instance runs.
	fride string
}

var _ sbxDriver = nativeDriver{}

// noContext marks a command that outlives the call that starts it.
var noContext context.Context

// nativeHome is the home of the instance behind sandbox.
func (n nativeDriver) home(sandbox string) (name, home string, err error) {
	if !frideInstanceSandboxRe.MatchString(sandbox) {
		return "", "", fmt.Errorf("%q is not a sandbox of fridolin's", sandbox)
	}
	name = strings.TrimPrefix(sandbox, frideInstanceSandboxPrefix)
	if acct := nativeAccount(name); acct != "" {
		// The node's state dir is root's alone; the user needs a home it can reach.
		return name, filepath.Join(nativeUserHomes, acct), nil
	}
	return name, filepath.Join(frideInstanceDir(n.dir, name), frideNativeDir), nil
}

// nativeUserHomes holds the homes of the users a root node makes.
const nativeUserHomes = "/home"

// account is the user an instance runs as: its own (fride-NAME) when the
// node runs as root, else the node's own user.
func nativeAccount(name string) string {
	if os.Geteuid() == 0 {
		return "fride-" + name
	}
	return ""
}

func (nativeDriver) unavailable() string {
	if runtime.GOOS != "linux" {
		return "native FrIDE instances run on Linux only"
	}
	return ""
}

// hostFolder is the node's own folder: 0700.
func (nativeDriver) hostFolder(dir string) error { return os.Chmod(dir, 0o700) }

func (nativeDriver) secretCommand(string) (string, error) {
	return "", errors.New("a native instance has no sbx secrets")
}

// ensure makes the instance's home and, as root, its user.
func (n nativeDriver) ensure(ctx context.Context, name, home string) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	acct := nativeAccount(name)
	if acct == "" {
		return nil
	}
	if _, err := user.Lookup(acct); err != nil {
		out, err := exec.CommandContext(ctx, "useradd", "--system", "--home-dir", home, "--no-create-home", "--shell", "/bin/bash", "--user-group", acct).CombinedOutput()
		if err != nil {
			return fmt.Errorf("useradd %s: %s", acct, orUnknownErr(firstLine(out), err))
		}
	}
	u, err := user.Lookup(acct)
	if err != nil {
		return err
	}
	// The node's state above the home stays root's; only the home is the user's.
	return chownTree(home, u)
}

// nativeEnv is the environment of an instance's processes: nothing of the
// node's own (no token, no secret store), only what a shell needs.
func (n nativeDriver) env(name, home string) []string {
	acct := nativeAccount(name)
	if acct == "" {
		acct = platform.Getenv("USER")
	}
	return []string{"HOME=" + home, "USER=" + acct, "LOGNAME=" + acct, "PATH=" + platform.Getenv("PATH"), "LANG=C.UTF-8", "TERM=dumb", "FRIDE_BIN=" + n.fride, "FRIDE_NATIVE=1"}
}

// command is argv in the instance's home, as its user.
// A nil ctx is for a process that outlives the call (start).
func (n nativeDriver) command(ctx context.Context, sandbox string, argv []string) (*exec.Cmd, error) {
	name, home, err := n.home(sandbox)
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 {
		return nil, errors.New("nothing to run")
	}
	if _, err := os.Stat(home); err != nil {
		return nil, fmt.Errorf("the instance %s has no home: %w", name, err)
	}
	// Only what instanceOps runs: one of its own scripts under sh -c (the
	// script is the constant that matched, the rest are its positional
	// arguments, which the shell never runs), or tar of the history.
	// What runs is always one of the node's own scripts (a constant); the
	// caller's arguments reach it as environment variables, which the
	// prefix turns into positional parameters: they are data, never part
	// of the command line.
	var script string
	var args []string
	switch {
	case len(argv) >= 4 && argv[0] == "sh" && argv[1] == "-c":
		k, ok := knownNativeScript(argv[2])
		if !ok {
			return nil, errors.New("native: not one of the node's own scripts")
		}
		script, args = k, argv[4:] // argv[3] is the script's $0
	case argv[0] == "tar":
		script, args = nativeTarScript, argv[1:]
	default:
		return nil, fmt.Errorf("native: %q is not something a native instance runs", argv[0])
	}
	var c *exec.Cmd
	if ctx != nil {
		c = exec.CommandContext(ctx, "sh", "-c", nativeArgsPrefix+script, "fride-instance")
		// When ctx ends, the whole script goes, also a git clone that holds
		// the output pipes after sh is killed, and Run returns (#1156).
		platform.IsolateProcessGroup(c)
	} else {
		c = exec.Command("sh", "-c", nativeArgsPrefix+script, "fride-instance")
	}
	c.Env = append(c.Env, "FRIDE_ARGC="+strconv.Itoa(len(args)))
	for i, a := range args {
		c.Env = append(c.Env, "FRIDE_ARG"+strconv.Itoa(i+1)+"="+a)
	}
	return n.asUser(c, name, home)
}

// asUser has c run in the instance's home, with its environment, as its user.
func (n nativeDriver) asUser(c *exec.Cmd, name, home string) (*exec.Cmd, error) {
	c.Dir, c.Env = home, append(n.env(name, home), c.Env...)
	if acct := nativeAccount(name); acct != "" {
		u, err := user.Lookup(acct)
		if err != nil {
			return nil, err
		}
		if err := runAs(c, u); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// run answers the sbx calls instanceOps makes.
func (n nativeDriver) run(ctx context.Context, stdin io.Reader, _ []string, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 {
		return nil, nil, errors.New("native: no call")
	}
	switch args[0] {
	case "version":
		return []byte("native\n"), nil, nil
	case "ls":
		return n.list(), nil, nil
	case "create":
		name := ""
		for i, a := range args {
			if a == "--name" && i+1 < len(args) {
				name = args[i+1]
			}
		}
		_, home, err := n.home(name)
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, n.ensure(ctx, strings.TrimPrefix(name, frideInstanceSandboxPrefix), home)
	case "exec":
		sandbox, argv := nativeExecArgs(args[1:])
		c, err := n.command(ctx, sandbox, nativeArgv(argv))
		if err != nil {
			return nil, nil, err
		}
		var out, stderr bytes.Buffer
		c.Stdin, c.Stdout, c.Stderr = stdin, &out, &stderr
		err = c.Run()
		return out.Bytes(), stderr.Bytes(), err
	case "stop":
		return n.stopFride(ctx, args[len(args)-1])
	case "rm":
		sandbox := args[len(args)-1]
		_, _, _ = n.stopFride(ctx, sandbox)
		name, home, err := n.home(sandbox)
		if err != nil {
			return nil, nil, err
		}
		_ = name
		return nil, nil, os.RemoveAll(home)
	case "cp":
		return nil, nil, n.copy(args[1:])
	case "policy":
		// Nothing to enforce: a native instance has the machine's network.
		return nil, nil, nil
	}
	return nil, nil, fmt.Errorf("native: %q is not something a native instance does", args[0])
}

// start runs an exec held open (serve, tar).
func (n nativeDriver) start(stdin io.Reader, stdout, stderr io.Writer, _ []string, args ...string) (*exec.Cmd, error) {
	if len(args) == 0 || args[0] != "exec" {
		return nil, errors.New("native: only exec is held open")
	}
	sandbox, argv := nativeExecArgs(args[1:])
	c, err := n.command(noContext, sandbox, nativeArgv(argv))
	if err != nil {
		return nil, err
	}
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	return c, c.Start()
}

// nativeExecArgs splits `exec [-i] [-u USER] SANDBOX CMD…`; -u root is
// the VM's way to read every file, which a native instance's user needs
// no more of.
func nativeExecArgs(args []string) (sandbox string, argv []string) {
	for len(args) > 0 && (args[0] == "-i" || args[0] == "-u") {
		if args[0] == "-u" && len(args) > 1 {
			args = args[1:]
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return "", nil
	}
	return args[0], args[1:]
}

// list is `sbx ls --json` for the instances' homes: running while FrIDE's
// pid file names a live fride.
func (n nativeDriver) list() []byte {
	rows := []map[string]string{}
	for _, st := range listFrideInstances(n.dir) {
		_, home, err := n.home(st.Sandbox)
		if err != nil {
			continue
		}
		if _, err := os.Stat(home); err != nil {
			continue
		}
		status := "stopped"
		if nativeRuns(home, n.fride) {
			status = "running"
		}
		rows = append(rows, map[string]string{"name": st.Sandbox, "status": status})
	}
	b, _ := json.Marshal(rows)
	return b
}

// stopFride ends FrIDE of the instance (the stop script).
func (n nativeDriver) stopFride(ctx context.Context, sandbox string) ([]byte, []byte, error) {
	c, err := n.command(ctx, sandbox, frideInstanceScript(frideInstanceStop))
	if err != nil {
		return nil, nil, nil // no home: nothing runs
	}
	var out, stderr bytes.Buffer
	c.Stdout, c.Stderr = &out, &stderr
	err = c.Run()
	return out.Bytes(), stderr.Bytes(), err
}

// copy is sbx cp: SANDBOX:PATH to a folder, or a path into SANDBOX:DIR/.
func (n nativeDriver) copy(args []string) error {
	if len(args) != 2 {
		return errors.New("native cp: two arguments")
	}
	src, dst := args[0], args[1]
	var acct string
	for i, p := range []*string{&src, &dst} {
		if sb, path, ok := strings.Cut(*p, ":"); ok && strings.HasPrefix(sb, frideInstanceSandboxPrefix) {
			name, home, err := n.home(sb)
			if err != nil {
				return err
			}
			rel := filepath.Clean("/" + strings.TrimPrefix(path, home))
			*p = filepath.Join(home, rel)
			if !strings.HasPrefix(*p, home+string(filepath.Separator)) && *p != home {
				return fmt.Errorf("native cp: %q leaves the instance's home", path)
			}
			if i == 1 {
				acct = nativeAccount(name)
			}
		}
	}
	if out, err := exec.Command("cp", "-a", "--", src, dst).CombinedOutput(); err != nil {
		return fmt.Errorf("cp: %s", orUnknownErr(firstLine(out), err))
	}
	if acct != "" {
		u, err := user.Lookup(acct)
		if err != nil {
			return err
		}
		return chownTree(dst, u)
	}
	return nil
}

// nativeRuns reports whether the FrIDE of home runs: its pid file names a
// process whose command is the FrIDE binary's.
func nativeRuns(home, fride string) bool {
	b, err := os.ReadFile(filepath.Join(home, "fride-companion", "home", "fride.pid"))
	if err != nil {
		return false
	}
	pid := strings.TrimSpace(string(b))
	comm, err := os.ReadFile("/proc/" + pid + "/comm")
	want := filepath.Base(fride)
	if len(want) > 15 {
		want = want[:15]
	}
	return err == nil && strings.TrimSpace(string(comm)) == want && pid != "" && !strings.ContainsAny(pid, "/.")
}

// Native versions of the scripts that name the VM's FrIDE or reach the
// host through a forwarder. The first line says which they replace.
const frideInstanceServeNative = `# fride-instance: serve
set -u
c="$HOME/fride-companion"
h="$c/home"
f="$FRIDE_BIN"
pidf="$h/fride.pid"
pid=$(cat "$pidf" 2>/dev/null || true)
case "$pid" in '' | *[!0-9]*) pid= ;; esac
if [ -n "$pid" ] && [ "$(cat "/proc/$pid/comm" 2>/dev/null)" = "$(basename "$f" | cut -c1-15)" ]; then
	echo "FrIDE runs ($pid)."
else
	[ -z "$pid" ] || { kill -TERM -"$pid" 2>/dev/null; sleep 1; }
	[ -x "$f" ] || { echo "no FrIDE binary ($f): fridolin node fride host setup --native" >&2; exit 2; }
	cd "$h"
	FRIDE_HOME="$h" FRIDE_PORT="$1" setsid "$f" serve --under-fridolin --port "$1" >>"$h/serve.log" 2>&1 </dev/null &
	pid=$!
	echo "$pid" >"$pidf"
	echo "Started FrIDE ($pid) on 127.0.0.1:$1."
fi
while kill -0 "$pid" 2>/dev/null; do sleep 2; done
echo "FrIDE ($pid) ended; its log is $h/serve.log." >&2
exit 1
`

const frideInstancePairCodeNative = `# fride-instance: pair-code
FRIDE_HOME="$HOME/fride-companion/home" exec "$FRIDE_BIN" pair-companion --json
`

// frideInstanceCredentialNative sets git's credential helper for the URL
// $1 to answer user $2 and the token FrIDE keeps for the identity $3
// (secrets/git/$3.token in FRIDE_HOME, 0600): the token is on disk only
// where a native FrIDE keeps it, and in no argument.
const frideInstanceCredentialNative = `# fride-instance: credential
set -eu
d=fride-companion/home
git config --global --replace-all "credential.$1.helper" "!f() { test \"\$1\" = get || exit 0; echo username=$2; echo password=\$(cat \"\$HOME/$d/secrets/git/$3.token\" 2>/dev/null); }; f"
`

// nativeArgv swaps the scripts that differ natively for their native
// versions; anything else runs as it is.
func nativeArgv(argv []string) []string {
	if len(argv) < 3 || argv[0] != "sh" || argv[1] != "-c" {
		return argv
	}
	out := append([]string(nil), argv...)
	switch {
	case strings.HasPrefix(argv[2], frideInstanceScriptPrefix+"serve\n"):
		out[2] = frideInstanceServeNative
	case strings.HasPrefix(argv[2], frideInstanceScriptPrefix+"pair-code\n"):
		out[2] = frideInstancePairCodeNative
	case strings.HasPrefix(argv[2], frideInstanceScriptPrefix+"prepare\n"):
		// The node always sends the config; there is no template's.
		out[2] = frideInstancePrepareNative
	}
	return out
}

// nativeProblem says what a native node lacks to run an instance, "" when
// nothing: Linux, the FrIDE binary, the tools the scripts use, and, as
// root, useradd (the instance runs as a user of its own, never as root).
func nativeProblem(n nativeDriver) string {
	if why := n.unavailable(); why != "" {
		return why
	}
	if fi, err := os.Stat(n.fride); err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return "the FrIDE binary " + n.fride + " is missing or not executable: fridolin node fride host setup --native"
	}
	var missing []string
	for _, tool := range []string{"sh", "git", "jq", "tar", "setsid", "claude"} {
		if _, err := platform.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if os.Geteuid() == 0 {
		if _, err := platform.LookPath("useradd"); err != nil {
			missing = append(missing, "useradd (the node runs as root, and an instance must not)")
		}
	}
	if len(missing) > 0 {
		return "native instances need " + strings.Join(missing, ", ") + " on the node's PATH"
	}
	return ""
}

// nativeTokens hands the identities to a native instance: the token goes
// to its FrIDE over the loopback (phs, the "placeholder" FrIDE is given is
// the token itself: no proxy swaps one) and is kept where a native FrIDE
// keeps it, <FRIDE_HOME>/secrets/git/<id>.token (0600); git's credential
// helper reads it from there. The node keeps no copy, and no token is an
// argument or in a log.
func (o instanceOps) nativeTokens(ctx context.Context, st *FrideInstanceState, ids []nodeproto.FrideIdentity) (map[string]string, error) {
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
		if err := o.exec(ctx, st.Sandbox, nil, frideInstanceCredentialNative, "https://"+host, gitUser(host), id.ID); err != nil {
			return nil, fmt.Errorf("identity %s: git's credential helper: %w", id.ID, err)
		}
		phs[id.ID] = tok
	}
	for _, old := range st.Identities {
		if !have[strings.ToLower(old.Host)] {
			if err := o.exec(ctx, st.Sandbox, nil, frideInstanceUncredential, "https://"+strings.ToLower(old.Host)); err != nil {
				return nil, fmt.Errorf("taking the credential helper for %s: %w", old.Host, err)
			}
		}
	}
	return phs, nil
}

// knownNativeScript is the node's own script equal to s.
func knownNativeScript(s string) (string, bool) {
	for _, k := range frideInstanceScripts {
		if s == k {
			return k, true
		}
	}
	for _, k := range []string{frideInstanceServeNative, frideInstancePairCodeNative, frideInstanceCredentialNative} {
		if s == k {
			return k, true
		}
	}
	if s == frideInstancePrepareNative {
		return frideInstancePrepareNative, true
	}
	return "", false
}

// frideInstancePrepareNative is prepare without the template's config,
// which a native node has none of: it always sends its own.
var frideInstancePrepareNative = strings.Replace(frideInstancePrepare, "t=/opt/fride/companion.json", "t=/nonexistent", 1)

// nativeArgsPrefix turns FRIDE_ARGC and FRIDE_ARG1… into the positional
// parameters a script reads.
const nativeArgsPrefix = `set --; i=1; while [ "$i" -le "${FRIDE_ARGC:-0}" ]; do eval "set -- \"\$@\" \"\${FRIDE_ARG$i}\""; i=$((i + 1)); done
`

// nativeTarScript is tar with the arguments the history gives it.
const nativeTarScript = `# fride-instance: tar
exec tar "$@"
`
