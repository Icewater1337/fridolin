package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Icewater1337/fridolin/internal/diskclean"
	"github.com/Icewater1337/fridolin/internal/nodeagent"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/platform"
	"github.com/Icewater1337/fridolin/internal/usedfiles"
	"github.com/Icewater1337/fridolin/internal/version"
)

const nodeUsage = `fridolin node — run this machine as a node of a Fridolin core (docs/NODES.md)

Usage:
  fridolin node join CODE --core HOST:PORT [flags]
                       join the core with a code from fridolin nodes join-code, then
                       install and start the service (--no-service: only join)
  fridolin node run    run the agent in the foreground (what the service runs)
  fridolin node health in a box: exit 0 while the agent is connected to the
                       core (the node service's health check)
  fridolin node tailnet [--name NAME | --hostname HOST]
                       in a box: join the tailnet as the box's own device (prints
                       a sign-in link, or uses TS_AUTHKEY), before node join --box
  fridolin node rollback
                       put back the fridolin an update from the core replaced
                       (<binary>.prev); restart the service after
  fridolin node install|start|stop|status|uninstall
                       the service: a launchd user agent on macOS, a systemd user
                       unit on Linux, a Windows Service on Windows
  fridolin node backup on [--root PATH]… | off
                       lend this machine's disks to the core's backups (or stop);
                       restart the service after (fridolin node stop, start)
  fridolin node workstation on --root PATH… [--allow-home] [--no-agent|--no-terminal] | off
                       let the core run Claude Code or Codex sessions and a terminal
                       in these folders (docs/NODES.md, Workstation); restart the
                       service after, then approve it on the core
  fridolin node full-access on | off
                       let the brains the core trusts with full access
                       (nodes.full_access_brains) run any command here and open
                       terminals without the sandbox; needs exec or terminal, a
                       restart of the service, and the owner's approval on the core
  fridolin node core-host show | on | off | trust ID --key KEY | untrust ID
                       this machine as a core host, which the core may move to and
                       which holds host secrets; fridolin node core-host help for more
  fridolin node secrets [list] | set claude.oauth.token [--replace]
                       the Claude token this node's FrIDE instances log in with,
                       from claude setup-token, typed without echo (on Windows in
                       an administrator PowerShell)
  fridolin node fride pair --url http://127.0.0.1:PORT | status
                       FrIDE on this machine, offered to the core while it runs;
                       fridolin node fride help for more
  fridolin node fride host setup|status | instance ls|stop|rm|logs
                       FrIDE instances, each in a Docker Sandbox of its own, which
                       the core starts on this machine

Join flags:
  --name NAME          how the core shows this node (default: the host name)
  --allow PROG[=RE,…]  allow a program: PROG alone with any arguments, PROG= with
                       none, PROG=RE,RE with arguments that each match a pattern;
                       repeat it; replaces the default allowlist (report-only
                       commands). Shells are never allowed.
  --no-exec            allow no commands at all
  --root PATH[:rw]     grant a folder for reading, :rw for writing too; repeat it
  --backup             lend this machine's disks to the core's backups: the owner
                       picks a folder for each backup target on the core
  --backup-root PATH   lend only PATH (a drive or folder) for backups; repeat it
  --workstation        offer agent and terminal (the workstation mode) in the
                       --workstation-root folders, else in the --root folders
  --workstation-root PATH
                       a folder for the workstation mode; repeat it
  --allow-home         let a workstation root be the home folder itself
  --no-host            do not report host facts
  --no-notify          do not show notifications
  --no-service         join only; start the agent yourself (fridolin node run)
  --box                join as a node in a box (docs/NODES.md, Node in a box): reach
                       the core over the box's own tailnet device, forward FrIDE
                       on the box network, install no service; offers host facts
                       and, with /backups there, backups to it, unless flags say more
  --box-hostname NAME  the box's tailnet name (default fridolin-box-<name>)
  --box-no-fride       a box without the fride service
  --box-system NAME    the box is a whole machine with this system (fridolin-os),
                       not a container: no Docker around it, no ports published

Every command takes --state-dir DIR (default: the OS's per-user state folder,
` + "`fridolin node status`" + ` shows it). What the node offers lives in DIR/node.json;
offering more after an edit needs the owner's approval again.
`

// nodeCmd runs `fridolin node` and returns its exit status.
func nodeCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, nodeUsage)
		return 0
	}
	sub, args := args[0], args[1:]
	if sub == "fride" {
		return nodeFrideCmd(args, stdout, stderr)
	}
	fs := flag.NewFlagSet("node "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, nodeUsage) }
	stateDir := fs.String("state-dir", "", "the node's state folder")
	var o joinFlags
	var backupRoots multiFlag
	var ws workstationFlags
	var ch coreHostFlags
	var replace bool
	switch sub {
	case "core-host":
		fs.StringVar(&ch.key, "key", "", "trust: the target's device key, hex")
		fs.StringVar(&ch.name, "name", "", "trust: a name for the target")
	case "workstation":
		fs.Var(&ws.roots, "root", "a folder for agent and terminal (repeatable)")
		fs.BoolVar(&ws.allowHome, "allow-home", false, "let a root be the home folder itself")
		fs.BoolVar(&ws.noAgent, "no-agent", false, "offer the terminal only")
		fs.BoolVar(&ws.noTerminal, "no-terminal", false, "offer agent sessions only")
	case "join":
		o.register(fs)
	case "tailnet":
		fs.StringVar(&o.boxHostname, "hostname", "", "the box's tailnet name (default fridolin-box-<name>)")
		fs.StringVar(&o.name, "name", "", "the node's name, which the default tailnet name is made of (default: the host name)")
	case "backup":
		fs.Var(&backupRoots, "root", "lend only this drive or folder (repeatable)")
	case "secrets":
		fs.BoolVar(&replace, "replace", false, "replace a secret that is already stored")
	}
	pos, err := parseInterspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}
	dir := *stateDir
	if dir == "" {
		if dir, err = platform.NodeStateDir(); err != nil {
			fmt.Fprintf(stderr, "fridolin node: %v; pass --state-dir\n", err)
			return 1
		}
	}
	if dir, err = filepath.Abs(dir); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch sub {
	case "join":
		if len(pos) != 1 {
			fmt.Fprintf(stderr, "fridolin node join takes the join code\n\n%s", nodeUsage)
			return 2
		}
		return nodeJoin(pos[0], dir, o, thisAppPackage(), stdout, stderr)
	case "health":
		if len(pos) != 0 {
			fmt.Fprintln(stderr, "fridolin node health takes no arguments")
			return 2
		}
		if err := nodeagent.BoxHealthy(dir, boxHealthMaxAge, time.Now()); err != nil {
			fmt.Fprintf(stderr, "fridolin node health: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "connected")
		return 0
	case "tailnet":
		if len(pos) != 0 {
			fmt.Fprintln(stderr, "fridolin node tailnet takes no arguments")
			return 2
		}
		return nodeTailnet(dir, o.name, o.boxHostname, stdout, stderr)
	case "backup":
		return nodeBackup(pos, backupRoots, dir, thisAppPackage(), stdout, stderr)
	case "workstation":
		return nodeWorkstation(pos, ws, dir, thisAppPackage(), stdout, stderr)
	case "full-access":
		return nodeFullAccess(pos, dir, thisAppPackage(), stdout, stderr)
	case "core-host":
		if run := map[string]func(string, coreEnv) error{"adopt": nodeAdopt, "export": nodeCoreExport}[strings.Join(pos, " ")]; run != nil {
			if err := run(dir, processEnv(stdout, stderr)); err != nil {
				fmt.Fprintf(stderr, "fridolin node core-host %s: %v\n", pos[0], err)
				return 1
			}
			return 0
		}
		return nodeCoreHost(pos, ch, dir, thisAppPackage(), stdout, stderr)
	case "secrets":
		// A whole machine keeps the host secrets of the core it may run.
		env := processEnv(stdout, stderr)
		if d, ok, err := machineSecrets(dir, env); err != nil {
			fmt.Fprintf(stderr, "fridolin node secrets: %v\n", err)
			return 1
		} else if ok {
			if replace {
				pos = append(pos, "--replace")
			}
			return hostSecrets("fridolin node secrets", pos, env, d)
		}
		return nodeSecrets(pos, replace, dir, systemNodeSecrets, thisAppPackage(), stdinTerminal(), os.Stdin, stdout, stderr)
	case "run", "install", "start", "stop", "status", "uninstall", "rollback":
		if len(pos) != 0 {
			fmt.Fprintf(stderr, "fridolin node %s takes no arguments\n", sub)
			return 2
		}
	default:
		fmt.Fprintf(stderr, "unknown node command %q\n\n%s", sub, nodeUsage)
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	svc := nodeagent.NodeServiceConfig(runtime.GOOS, exe, dir)
	switch sub {
	case "run":
		a, err := nodeagent.Load(dir, version.String())
		if err != nil {
			fmt.Fprintf(stderr, "fridolin node run: %v\n", err)
			return 1
		}
		// What updates from the core replace, and restart with.
		a.Executable, a.Args, a.Environ = exe, os.Args[1:], os.Environ()
		if a.Config.Box == nil {
			// core-host keeps host secrets where fridolin core does.
			home, _ := os.UserHomeDir()
			a.CoreSecrets, a.CoreSecretsPlace = nodeagent.HostSecretStore(runtime.GOOS, os.Getenv, home)
			// FrIDE's Claude token: the same store, or on Windows the
			// node's own (fridolin node secrets).
			if s, _, err := nodeagent.FrideSecretStore(runtime.GOOS, os.Getenv, home, dir); err == nil {
				a.FrideSecrets = s
			} else {
				fmt.Fprintf(stderr, "fridolin node run: FrIDE's secret store: %v\n", err)
			}
			// Docker Sandboxes, where sbx is installed (and not turned off).
			a.SandboxSbx = findSbx()
			// On Windows the service is LocalSystem, whose caches are not
			// the user's.
			if cache, err := os.UserCacheDir(); err == nil && home != "" && runtime.GOOS != "windows" {
				m := diskclean.This(home, cache, os.Environ())
				a.DiskMachine = &m
				a.OwnerSessions = func(ctx context.Context, since time.Time) (map[string]bool, error) {
					return usedfiles.InOwnerSessions(ctx, since, home, os.Getenv)
				}
			}
			// The machine's Tailscale, which the agent switches on when it
			// finds it off while the core is out of reach.
			if p := findTailscale(); p != "" {
				a.Tailscale = nodeagent.TailscaleCLI(p, nodeagent.TailscaleCLIEnv(os.Environ()))
			}
		}
		if a.Config.Box != nil {
			if err := boxCoreRunner(a, exe, dir); err != nil {
				fmt.Fprintf(stderr, "fridolin node run: %v\n", err)
				return 1
			}
			tn, err := boxTailnet(dir, a.Config.Box.Hostname, stderr)
			if err != nil {
				fmt.Fprintf(stderr, "fridolin node run: %v\n", err)
				return 1
			}
			defer tn.Close()
			a.Dial = tn.Dial
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if err := nodeagent.RunForeground(ctx, a); err != nil {
				fmt.Fprintf(stderr, "fridolin node run: %v\n", err)
				return 1
			}
			return 0
		}
		repairNodeBootTarget(stderr)
		if err := nodeagent.RunService(a, svc); err != nil {
			fmt.Fprintf(stderr, "fridolin node run: %v\n", err)
			return 1
		}
	case "status":
		fmt.Fprintf(stdout, "State dir: %s\n", dir)
		cfg, err := nodeagent.LoadConfig(dir)
		if err != nil {
			fmt.Fprintf(stdout, "Not joined: %v\n", err)
		} else {
			id := "?"
			if key, err := nodeagent.LoadKey(dir); err == nil {
				id = nodeagent.DeviceID(key)
			}
			fmt.Fprintf(stdout, "Node: %s (%s), core %s\nOffers: %s\n", cfg.Name, id, cfg.Core, cfg.Capabilities.Summary())
			updates := "offered to the core"
			if cfg.Update != nil && !*cfg.Update {
				updates = "off (\"update\": false in node.json)"
			}
			if fp := nodeagent.CoreKeyFingerprint(dir); fp != "" {
				updates += ", signed by the core's key " + fp
			} else {
				updates += ", the core's key is trusted at the first update"
			}
			fmt.Fprintf(stdout, "Updates: %s\nThis binary: %s (%s)\n", updates, exe, version.String())
		}
		if cfg.Box != nil {
			// A box has no service of its own: docker compose runs it, or
			// the system of a box that is a whole machine.
			if cfg.Box.Machine() {
				fmt.Fprintf(stdout, "Service: one of %s, this machine's system\n", cfg.Box.System)
			} else {
				fmt.Fprintln(stdout, "Service: none, a node in a box (docker compose ps on the host)")
			}
			fmt.Fprintf(stdout, "Core: %s\n", boxCoreState(dir))
			return 0
		}
		st, err := nodeagent.ServiceStatus(svc)
		if err != nil {
			st = "unknown: " + err.Error()
		}
		fmt.Fprintf(stdout, "Service %s: %s\n", svc.Name, st)
		if sd, _ := nodeagent.ServiceStateDir(svc); sd != "" {
			if !samePath(sd, dir) {
				fmt.Fprintf(stdout, "The service runs with --state-dir %s\n", sd)
			}
			if st != "running" {
				if detail, fix := thisAppPackage().serviceDirProblem(sd); detail != "" {
					fmt.Fprintf(stdout, "Problem: %s\nFix: %s\n", detail, fix)
				}
			}
		}
	case "rollback":
		if err := nodeagent.Rollback(exe); err != nil {
			fmt.Fprintf(stderr, "fridolin node rollback: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Put %s.prev back in place of %s. Restart the agent: fridolin node stop, then fridolin node start.\n", exe, exe)
	default:
		if sub == "install" {
			if _, err := nodeagent.LoadConfig(dir); err != nil {
				fmt.Fprintf(stderr, "fridolin node install: %v\n", err)
				return 1
			}
			if err := thisAppPackage().serviceError(dir); err != nil {
				fmt.Fprintf(stderr, "fridolin node install: %v\n", err)
				return 1
			}
		}
		if sub == "install" || sub == "start" {
			repairNodeBootTarget(stdout)
		}
		if err := nodeagent.ControlService(svc, sub); err != nil {
			fmt.Fprintf(stderr, "fridolin node %s: %v\n", sub, err)
			if sub == "start" {
				sd, _ := nodeagent.ServiceStateDir(svc)
				whyNotStarted(stderr, sd)
			}
			return 1
		}
		fmt.Fprintf(stdout, "fridolin node %s: done (service %s)\n", sub, svc.Name)
	}
	return 0
}

// joinFlags are join's flags.
type joinFlags struct {
	core, name                      string
	allow, roots, backupRoots       multiFlag
	noExec, noHost, noNotify, noSvc bool
	backup                          bool
	workstation, allowHome          bool
	workRoots                       multiFlag
	box, boxNoFride                 bool
	boxHostname, boxSystem          string
}

func (o *joinFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&o.core, "core", "", "the core's node port, host:port")
	fs.StringVar(&o.name, "name", "", "how the core shows this node")
	fs.Var(&o.allow, "allow", "allow a program (repeatable)")
	fs.Var(&o.roots, "root", "grant a folder, PATH or PATH:rw (repeatable)")
	fs.BoolVar(&o.noExec, "no-exec", false, "allow no commands")
	fs.BoolVar(&o.backup, "backup", false, "lend this machine's disks to the core's backups")
	fs.Var(&o.backupRoots, "backup-root", "lend only this drive or folder for backups (repeatable)")
	fs.BoolVar(&o.workstation, "workstation", false, "offer agent and terminal in the workstation roots")
	fs.Var(&o.workRoots, "workstation-root", "a folder for the workstation mode (repeatable)")
	fs.BoolVar(&o.allowHome, "allow-home", false, "let a workstation root be the home folder itself")
	fs.BoolVar(&o.noHost, "no-host", false, "do not report host facts")
	fs.BoolVar(&o.noNotify, "no-notify", false, "do not show notifications")
	fs.BoolVar(&o.noSvc, "no-service", false, "join only, without installing the service")
	fs.BoolVar(&o.box, "box", false, "join as a node in a box")
	fs.StringVar(&o.boxHostname, "box-hostname", "", "the box's tailnet name (default fridolin-box-<name>)")
	fs.BoolVar(&o.boxNoFride, "box-no-fride", false, "a box without the fride service")
	fs.StringVar(&o.boxSystem, "box-system", "", "the box is a whole machine with this system, not a container")
}

// boxBackups is where a box's backups go: the node service's volume or
// the host folder the owner named, mounted there (container/box.yaml).
const boxBackups = "/backups"

// capabilities builds what the node declares from the flags. A box offers
// no commands and no notifications by default (its container has neither
// the host's programs nor a desktop), and backups to boxBackups when it
// is there.
func (o joinFlags) capabilities(goos string) (nodeproto.Capabilities, error) {
	c := nodeagent.DefaultCapabilities(goos)
	c.Host, c.Notify = !o.noHost, !o.noNotify
	if o.box {
		c.Notify = false
		if len(o.allow) == 0 {
			c.Exec = nil
		}
		if !o.backup && len(o.backupRoots) == 0 && pathKindOf(boxBackups) == "dir" {
			o.backupRoots = multiFlag{boxBackups}
		}
	}
	switch {
	case o.noExec:
		c.Exec = nil
	case len(o.allow) > 0:
		c.Exec = &nodeproto.ExecCap{}
		for _, a := range o.allow {
			c.Exec.Allow = append(c.Exec.Allow, parseAllow(a))
		}
	}
	for _, r := range o.roots {
		root := nodeproto.FSRoot{Path: r}
		if p, ok := strings.CutSuffix(r, ":rw"); ok {
			root = nodeproto.FSRoot{Path: p, Write: true}
		} else if p, ok := strings.CutSuffix(r, ":ro"); ok {
			root.Path = p
		}
		abs, err := filepath.Abs(root.Path)
		if err != nil {
			return c, err
		}
		if st, err := os.Stat(abs); err != nil || !st.IsDir() {
			return c, fmt.Errorf("--root %s: not a folder", r)
		}
		root.Path = abs
		if c.FS == nil {
			c.FS = &nodeproto.FSCap{}
		}
		c.FS.Roots = append(c.FS.Roots, root)
	}
	if o.backup || len(o.backupRoots) > 0 {
		b, err := backupCap(o.backupRoots)
		if err != nil {
			return c, err
		}
		c.Backup = b
	}
	if o.workstation || len(o.workRoots) > 0 {
		roots := o.workRoots
		if len(roots) == 0 {
			for _, r := range o.roots {
				r, _ = strings.CutSuffix(r, ":rw")
				r, _ = strings.CutSuffix(r, ":ro")
				roots = append(roots, r)
			}
		}
		w, err := workstationCap(roots, o.allowHome)
		if err != nil {
			return c, err
		}
		c.Agent, c.Terminal = w, w
	}
	return c, c.Check()
}

// backupCap is the backup capability lending roots, every drive for none.
func backupCap(roots []string) (*nodeproto.BackupCap, error) {
	b := &nodeproto.BackupCap{}
	for _, r := range roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return nil, err
		}
		if st, err := os.Stat(abs); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("--backup-root %s: not a folder", r)
		}
		b.Roots = append(b.Roots, abs)
	}
	return b, nil
}

// nodeBackup turns the backup capability on or off in node.json.
func nodeBackup(pos []string, roots multiFlag, dir string, pkg appPackage, stdout, stderr io.Writer) int {
	if len(pos) != 1 || pos[0] != "on" && pos[0] != "off" {
		fmt.Fprintln(stderr, "fridolin node backup takes on or off")
		return 2
	}
	cfg, err := nodeagent.LoadConfig(dir)
	if err != nil {
		fmt.Fprintf(stderr, "fridolin node backup: %v\n", err)
		return 1
	}
	if pos[0] == "off" {
		cfg.Capabilities.Backup = nil
	} else {
		if cfg.Capabilities.Backup, err = backupCap(roots); err != nil {
			fmt.Fprintf(stderr, "fridolin node backup: %v\n", err)
			return 2
		}
	}
	if err := pkg.writeError(dir); err != nil {
		fmt.Fprintf(stderr, "fridolin node backup: %v\n", err)
		return 1
	}
	if err := nodeagent.SaveConfig(dir, cfg); err != nil {
		fmt.Fprintf(stderr, "fridolin node backup: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "This node offers: %s\nRestart the agent (fridolin node stop, then fridolin node start) so the core hears it", cfg.Capabilities.Summary())
	if pos[0] == "on" {
		fmt.Fprint(stdout, "; then approve it on the core: fridolin nodes approve <id> --commands")
	}
	fmt.Fprintln(stdout, ".")
	return 0
}

// parseAllow reads PROG, PROG= or PROG=RE,RE.
func parseAllow(s string) nodeproto.ExecRule {
	name, pats, ok := strings.Cut(s, "=")
	if !ok {
		return nodeproto.ExecRule{Name: name}
	}
	r := nodeproto.ExecRule{Name: name, Args: []string{}}
	for p := range strings.SplitSeq(pats, ",") {
		if p != "" {
			r.Args = append(r.Args, p)
		}
	}
	return r
}

func nodeJoin(code, dir string, o joinFlags, pkg appPackage, stdout, stderr io.Writer) int {
	if o.core == "" {
		fmt.Fprintln(stderr, "fridolin node join: --core HOST:PORT is missing (the line fridolin nodes join-code printed has it)")
		return 2
	}
	caps, err := o.capabilities(runtime.GOOS)
	if err != nil {
		fmt.Fprintf(stderr, "fridolin node join: %v\n", err)
		return 2
	}
	name := o.name
	if name == "" {
		name, _ = os.Hostname()
		if i := strings.IndexByte(name, '.'); i > 0 {
			name = name[:i]
		}
	}
	// Before the code is spent: a join the service cannot use needs a new one.
	if err := pkg.writeError(dir); err != nil {
		fmt.Fprintf(stderr, "fridolin node join: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	jo := nodeagent.JoinOptions{Dir: dir, Core: o.core, Code: code, Name: name, Capabilities: caps, Version: version.String()}
	if o.box {
		box := &nodeagent.BoxConfig{Hostname: o.boxHostname, Fride: nodeagent.BoxFride, System: o.boxSystem}
		if box.Hostname == "" {
			box.Hostname = nodeagent.BoxHostname(name)
		}
		if o.boxNoFride {
			box.Fride = ""
		}
		if err := box.Check(); err != nil {
			fmt.Fprintf(stderr, "fridolin node join: %v\n", err)
			return 2
		}
		tn, err := boxTailnet(dir, box.Hostname, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "fridolin node join: %v\n", err)
			return 1
		}
		defer tn.Close()
		uctx, cancel := context.WithTimeout(ctx, boxTailnetWait)
		_, err = tn.Up(uctx)
		cancel()
		if err != nil {
			fmt.Fprintf(stderr, "fridolin node join: joining the tailnet as %s: %v\n", box.Hostname, err)
			return 1
		}
		jo.Box, jo.Dial, o.noSvc = box, tn.Dial, true
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	j, err := nodeagent.Join(ctx, jo)
	if err != nil {
		fmt.Fprintf(stderr, "fridolin node join: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Joined the core at %s as %s (%s); this node waits for approval.\nIt offers: %s\nState dir: %s\nOn the core, approve it:\n\n  fridolin nodes approve %s\n  fridolin nodes approve %s --commands\n\n", o.core, name, j.ID, caps.Summary(), dir, j.ID, j.ID)
	if o.box && o.boxSystem != "" {
		fmt.Fprintln(stdout, "Start the node: fridolin node run, as a service of this system")
	} else if o.box {
		fmt.Fprintln(stdout, "Start the box's node service: docker compose up -d")
		return 0
	}
	if o.noSvc {
		fmt.Fprintf(stdout, "Start the agent with: fridolin node run --state-dir %q\n", dir)
		return 0
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	svc := nodeagent.NodeServiceConfig(runtime.GOOS, exe, dir)
	repairNodeBootTarget(stdout)
	for _, action := range []string{"install", "start"} {
		if err := nodeagent.ControlService(svc, action); err != nil {
			fmt.Fprintf(stderr, "fridolin node join: %s the service: %v\n", action, err)
			if action == "start" {
				sd, _ := nodeagent.ServiceStateDir(svc)
				whyNotStarted(stderr, sd)
			}
			fmt.Fprintf(stderr, "Run the agent yourself with: fridolin node run --state-dir %q\n", dir)
			return 1
		}
	}
	fmt.Fprintf(stdout, "The service %s runs the agent from %s.\n", svc.Name, svc.Executable)
	return 0
}

// workstationFlags are `node workstation on`'s flags.
type workstationFlags struct {
	roots                          multiFlag
	allowHome, noAgent, noTerminal bool
}

// workstationCap is the workstation capability in roots, each an existing
// folder a node may grant (nodeagent.CheckWorkRoot).
func workstationCap(roots []string, allowHome bool) (*nodeproto.WorkstationCap, error) {
	if len(roots) == 0 {
		return nil, errors.New("the workstation mode needs at least one folder: --workstation-root PATH (or --root PATH)")
	}
	w := &nodeproto.WorkstationCap{AllowHome: allowHome}
	for _, r := range roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return nil, err
		}
		if st, err := os.Stat(abs); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("workstation root %s: not a folder", r)
		}
		if err := nodeagent.CheckWorkRoot(abs, allowHome, ""); err != nil {
			return nil, fmt.Errorf("workstation root %w", err)
		}
		w.Roots = append(w.Roots, abs)
	}
	return w, nil
}

// nodeWorkstation turns the workstation mode on or off in node.json.
func nodeWorkstation(pos []string, o workstationFlags, dir string, pkg appPackage, stdout, stderr io.Writer) int {
	if len(pos) != 1 || pos[0] != "on" && pos[0] != "off" {
		fmt.Fprintln(stderr, "fridolin node workstation takes on or off")
		return 2
	}
	cfg, err := nodeagent.LoadConfig(dir)
	if err != nil {
		fmt.Fprintf(stderr, "fridolin node workstation: %v\n", err)
		return 1
	}
	cfg.Capabilities.Agent, cfg.Capabilities.Terminal = nil, nil
	if pos[0] == "on" {
		if o.noAgent && o.noTerminal {
			fmt.Fprintln(stderr, "fridolin node workstation: --no-agent and --no-terminal leave nothing to offer; use off")
			return 2
		}
		w, err := workstationCap(o.roots, o.allowHome)
		if err != nil {
			fmt.Fprintf(stderr, "fridolin node workstation: %v\n", err)
			return 2
		}
		if !o.noAgent {
			cfg.Capabilities.Agent = w
		}
		if !o.noTerminal {
			cfg.Capabilities.Terminal = w
		}
	}
	if err := pkg.writeError(dir); err != nil {
		fmt.Fprintf(stderr, "fridolin node workstation: %v\n", err)
		return 1
	}
	if err := nodeagent.SaveConfig(dir, cfg); err != nil {
		fmt.Fprintf(stderr, "fridolin node workstation: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "This node offers: %s\nRestart the agent (fridolin node stop, then fridolin node start) so the core hears it", cfg.Capabilities.Summary())
	if pos[0] == "on" {
		fmt.Fprint(stdout, "; then approve it on the core: fridolin nodes approve <id> --commands")
	}
	fmt.Fprintln(stdout, ".")
	return 0
}

// nodeFullAccess turns full-access on or off in node.json.
func nodeFullAccess(pos []string, dir string, pkg appPackage, stdout, stderr io.Writer) int {
	if len(pos) != 1 || pos[0] != "on" && pos[0] != "off" {
		fmt.Fprintln(stderr, "fridolin node full-access takes on or off")
		return 2
	}
	cfg, err := nodeagent.LoadConfig(dir)
	if err != nil {
		fmt.Fprintf(stderr, "fridolin node full-access: %v\n", err)
		return 1
	}
	cfg.Capabilities.FullAccess = pos[0] == "on"
	if cfg.Capabilities.FullAccess && cfg.Capabilities.Exec == nil && cfg.Capabilities.Terminal == nil {
		fmt.Fprintln(stderr, "fridolin node full-access: it widens exec and the terminal, and this node offers neither (fridolin node workstation on, or join with exec rules)")
		return 2
	}
	if err := pkg.writeError(dir); err != nil {
		fmt.Fprintf(stderr, "fridolin node full-access: %v\n", err)
		return 1
	}
	if err := nodeagent.SaveConfig(dir, cfg); err != nil {
		fmt.Fprintf(stderr, "fridolin node full-access: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "This node offers: %s\nRestart the agent (fridolin node stop, then fridolin node start) so the core hears it", cfg.Capabilities.Summary())
	if cfg.Capabilities.FullAccess {
		fmt.Fprint(stdout, "; then approve it on the core (fridolin nodes approve <id> --commands) and list the trusted brains in its nodes.full_access_brains")
	}
	fmt.Fprintln(stdout, ".")
	return 0
}

// whyNotStarted says what keeps the service from the state dir it runs
// with (nodeagent.ServiceStateDir), if that is why Windows could not start
// it, which says only error 1053 then.
func whyNotStarted(w io.Writer, serviceDir string) {
	if detail, fix := thisAppPackage().serviceDirProblem(serviceDir); detail != "" {
		fmt.Fprintf(w, "Why: %s\nFix: %s\n", detail, fix)
	}
}

// repairNodeBootTarget moves a Linux node's systemd user unit written
// before issue #171 was fixed to default.target, so that it starts after a
// reboot, and says so in w.
//
// compat: see nodeagent.RepairBootTarget.
func repairNodeBootTarget(w io.Writer) {
	if runtime.GOOS != "linux" {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	moved, err := nodeagent.RepairBootTarget(home, func(args ...string) error {
		out, err := exec.Command("systemctl", args...).CombinedOutput()
		if err != nil && len(bytes.TrimSpace(out)) > 0 {
			return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
		}
		return err
	})
	switch {
	case err != nil:
		fmt.Fprintf(w, "fridolin node: the service still starts with multi-user.target, which a user's systemd never reaches after a reboot: %v\n", err)
	case moved:
		fmt.Fprintf(w, "fridolin node: the service now starts with %s, so it comes back after a reboot (it was linked to multi-user.target)\n", nodeagent.LinuxBootTarget)
	}
}

// boxCoreRunner gives a box's agent the core it may run (docs/NODES.md,
// "The core in a box") when the box has the core's settings
// (container/box-core.yaml sets FRIDOLIN_BOX_CORE): the image's binary on
// the box's data volume, with the host secrets of its sealed store.
func boxCoreRunner(a *nodeagent.Agent, exe, dir string) error {
	if os.Getenv(nodeagent.BoxCoreEnv) != "1" {
		return nil
	}
	k, err := nodeagent.CoreSecretsKey(a.Key)
	if err != nil {
		return err
	}
	dataDir := os.Getenv("FRIDOLIN_HOME")
	if dataDir == "" {
		dataDir = "/data"
	}
	entry := "/opt/fridolin/entrypoint.sh"
	if pathKindOf(entry) != "file" {
		entry = ""
	}
	runner := &nodeagent.BoxCore{Exe: exe, Entrypoint: entry, StateDir: dir, DataDir: dataDir,
		Secrets: nodeagent.BoxSecretStore(dir, k), Environ: os.Environ(), Fride: a.Config.Box.Fride, Logf: log.Printf}
	if !a.Config.Box.Machine() {
		// A container's ports are published on its host's loopback. A
		// machine's own addresses are the network's: there the core stays
		// on the loopback, and the tailnet is the way in.
		runner.Ports = nodeagent.BoxCorePorts
	}
	a.CoreRunner = runner
	return nil
}

// boxCoreState says what of the core runs in the box in dir.
func boxCoreState(dir string) string {
	role, err := nodeagent.LoadCoreRole(dir)
	switch {
	case err != nil:
		return err.Error()
	case role == nodeagent.RoleCore:
		return "this box is the core (it runs in the node container, on the box's data volume)"
	case os.Getenv(nodeagent.BoxCoreEnv) == "1":
		return "standby: a core move can hand the core to this box"
	}
	return "standby, without the core's settings (box-core.yaml): box.sh --update writes them"
}
