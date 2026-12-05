package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/platform"
	plaudpkg "github.com/Icewater1337/fridolin/internal/plaud"

	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/sandbox"
)

// SandboxProfiler generates a macOS sandbox-exec profile per brain.
//
// Writing is denied by default: a brain may write only its own folder, its
// own media inbox, and its own state the bridge keeps for it (a Claude
// Code config dir, TMPDIR and caches; see brainState). Everything else
// your user may write stays closed, so a prompt-injected brain cannot plant
// code that runs outside its sandbox: in ~/.claude, which your own sessions
// load, in a LaunchAgent, a shell startup file, your apps' preferences, a
// program on PATH or the bridge's own install. Reading is allowed by
// default, with an explicit denylist: the other brains' folders, the
// bridge's own files, your Claude Code setup and instructions, the
// keychains, and the usual home-directory hotspots (keys, mail, browser
// data). That is a containment measure, not a jail: "What the sandbox does
// not cover" in docs/CONFIGURATION.md lists what it leaves open. Add
// anything else that must stay unreadable to sandbox.deny_paths in
// config.json.
type SandboxProfiler struct {
	mu sync.RWMutex

	enabled bool

	// workDirs maps brain id → its folder, by the real path the bridge runs
	// the brain in and by the path as configured where that differs (see
	// BrainSpec.Path), so that each profile allows its own folder and
	// denies the others' both ways.
	workDirs map[string][]string

	sandboxConfig

	// configFile is the config.json the bridge runs with; see SetConfigFile.
	configFile string
	home       string // captured at startup; retained across runtime policy updates
	// hostHome is ContainerHostHome: in the container, the home folder of
	// the machine whose folders are bound at their own paths, which brain
	// runs get as an empty HOME of their own; "" elsewhere.
	hostHome string

	// execPath is sandboxExecPath; tests point it at a missing file.
	execPath string

	// bridgeExe is the running bridge binary; tests point it elsewhere.
	bridgeExe string

	// backend is what sandboxes runs here: sandboxExec on macOS, bwrap
	// in the fridolin-core container, "" where there is none.
	backend string
	// bwrapPath is bubblewrap; probe says whether it can make the
	// namespaces it needs here (the container's seccomp profile and
	// /proc decide), asked once.
	bwrapPath string
	probe     func() error
	// kind says what a path is ("dir", "file" or ""), for the masks.
	kind func(string) string
	// unlinked reports a file the container sees through a bind of its
	// own whose file on the host is gone (pathUnlinked, when nil); tests
	// fake it.
	unlinked func(string) bool
	// onReplaced hears, apart from the run, of the files runs go without
	// for that reason, each once while the bridge runs (the brain hook
	// HostFileReplaced); nil only logs them.
	onReplaced func(paths []string)
	// replaced is what has been reported; replacedMu guards it.
	replacedMu sync.Mutex
	replaced   map[string]bool
	// programs finds the bridge's programs (bridgeProgramsOf); tests fix
	// them.
	programs func(p sandboxConfig, home string) sandbox.Programs
}

// The sandbox backends.
const (
	backendSandboxExec = "sandbox-exec"
	backendBwrap       = "bwrap"
)

// sandboxBackend is the backend for the platform configs are resolved
// for (ConfigGOOS).
func sandboxBackend(goos string) string {
	switch goos {
	case "darwin":
		return backendSandboxExec
	case config.ContainerGOOS:
		return backendBwrap
	}
	return ""
}

// sandboxPolicyOf takes the profiles' settings from cfg.
func sandboxPolicyOf(cfg *config.Settings) sandboxConfig {
	// These may be relative, and the bridge opens them relative to its
	// working directory; the comparisons need them absolute.
	p := sandboxConfig{Settings: sandbox.Settings{
		DataDir:     AbsPath(cfg.DataDir),
		DBPath:      AbsPath(cfg.DBPath),
		MediaDir:    AbsPath(cfg.MediaDir),
		CredsDir:    cfg.Sandbox.CredentialsDir,
		GitConfig:   cfg.Sandbox.GitConfig,
		PlaudShared: cfg.Plaud.BrainAccess,
		InheritUser: cfg.InheritClaudeUserConfig,
		ExtraDeny:   append([]string(nil), cfg.Sandbox.DenyPaths...),
		ExtraAllow:  append([]string(nil), cfg.Sandbox.AllowPaths...),
		BrainsRoot:  containerBrainsRoot(cfg.Boot),
	}, claudePath: cfg.ClaudePath, codexPath: cfg.CodexPath, antigravityPath: cfg.AntigravityPath, rclonePath: cfg.Backup.RclonePath, plaudCLIPath: cfg.Plaud.CLIPath, viewer: cfg.Viewer}
	if p.MediaDir == "" && p.DataDir != "" {
		p.MediaDir = filepath.Join(p.DataDir, "media")
	}
	if media := p.MediaDir; media != "" {
		p.Inbox = func(id string) string { return mediaInboxAt(media).Path(id) }
	}
	if data := p.DataDir; data != "" {
		p.State = func(id string) sandbox.StatePaths {
			s := brainStateOf(data, id)
			return sandbox.StatePaths{Dir: s.dir, Folders: s.folders()}
		}
		p.Tokens = func(id string) string { return runTokenDir(data, id) }
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); filepath.IsAbs(dir) {
		p.ClaudeDir = filepath.Clean(dir)
	}
	for _, o := range PathOwners(cfg) {
		p.brainDirs = append(p.brainDirs, o.Dirs...)
	}
	return p
}

// NewSandboxProfiler builds a profiler for the configured brains.
func NewSandboxProfiler(workDirs map[string][]string, cfg *config.Settings) *SandboxProfiler {
	sp := &SandboxProfiler{execPath: sandbox.ExecPath, home: cfg.Home, backend: sandboxBackend(ConfigGOOS()),
		bwrapPath: sandbox.BwrapPath, kind: pathKind, hostHome: ContainerHostHome()}
	sp.probe = sync.OnceValue(func() error { return probeBwrap(sp.bwrapPath) })
	if exe, err := os.Executable(); err == nil {
		sp.bridgeExe = exe
	}
	sp.Update(workDirs, cfg)
	return sp
}

// Update replaces the brain set and settings. Profiles are built per run,
// so the next run of every brain picks the change up.
func (sp *SandboxProfiler) Update(workDirs map[string][]string, cfg *config.Settings) {
	wd := make(map[string][]string, len(workDirs))
	for k, v := range workDirs {
		// Made absolute, "" would be the bridge's working directory.
		wd[k] = slices.DeleteFunc(slices.Clone(v), func(d string) bool { return d == "" })
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.enabled = cfg.Sandbox.Enabled
	sp.workDirs = wd
	sp.sandboxConfig = sandboxPolicyOf(cfg)
	for _, dirs := range wd {
		sp.brainDirs = append(sp.brainDirs, dirs...)
	}
}

// SetConfigFile names the config.json the bridge runs with. It lives in the
// data dir by default, but --config or FRIDOLIN_CONFIG can put it anywhere,
// so the profile denies it, its .bak, the temp file each save writes, and
// the .env files older versions read: the one next to it and the one in the
// working directory.
func (sp *SandboxProfiler) SetConfigFile(path string) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.configFile = AbsPath(path)
}

// Enabled reports whether brain spawns should be sandboxed.
func (sp *SandboxProfiler) Enabled() bool {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return sp.enabled
}

// sitePaths returns what the site's sandbox keeps from module code as well
// (site_sandbox.go), beyond the data dir and the usual secrets: deny, the
// DB, the config file and its companions, the credentials dir and the
// sandbox.deny_paths entries; noWrite, the bridge binary and its install
// folder or checkout.
func (sp *SandboxProfiler) sitePaths() (deny, noWrite []string) {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	if sp.DataDir != "" {
		deny = append(deny, sp.DataDir)
	}
	if sp.DBPath != "" {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			deny = append(deny, sp.DBPath+suffix)
		}
	}
	if sp.configFile != "" {
		deny = append(deny, sp.configFile, sp.configFile+".bak", config.DotEnvPath(sp.configFile))
	}
	if sp.CredsDir != "" {
		deny = append(deny, AbsPath(sp.CredsDir))
	}
	for _, p := range sp.ExtraDeny {
		deny = append(deny, AbsPath(p))
	}
	if sp.bridgeExe != "" {
		noWrite = append(noWrite, sp.bridgeExe)
		l := platform.LayoutOf(sp.bridgeExe)
		for _, dir := range []string{l.Dir, l.Source} {
			if dir != "" {
				noWrite = append(noWrite, dir)
			}
		}
	}
	return deny, noWrite
}

// bridgeProgramsOf finds the bridge's programs as it would find them now.
func (p sandboxConfig) bridgeProgramsOf(home string) sandbox.Programs {
	var found []string
	if c, err := exec.LookPath(cmp.Or(p.claudePath, "claude")); err == nil {
		found = append(found, c)
	}
	if c, err := exec.LookPath(cmp.Or(p.codexPath, "codex")); err == nil {
		found = append(found, c)
	}
	if c, err := exec.LookPath(agyPath(p.antigravityPath, home)); err == nil {
		found = append(found, c)
	}
	if r, err := findRclone(p.rclonePath); err == nil {
		found = append(found, r)
	}
	plaud, plaudErr := findPlaudCLI(p.plaudCLIPath)
	if plaudErr == nil {
		found = append(found, plaud)
	}
	if p.viewer {
		if t := findTmux(); t != "" {
			found = append(found, t)
		}
	}
	var out sandbox.Programs
	var path []string
	path = append(path, filepath.SplitList(os.Getenv("PATH"))...)
	if plaudErr == nil {
		path = append(path, filepath.SplitList(plaudPATH(plaud))...)
	}
	// A folder of the bridge's PATH inside a brain folder is one it runs
	// nothing from: setBridgePATH takes it out, and only that brain's runs
	// get it. Before it has (the brain is being added, say), it still
	// counts as out. The folders the bridge falls back on, and those of
	// the programs it found, count wherever they are.
	fromPATH := map[string]bool{}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		fromPATH[filepath.Clean(d)] = true
	}
	path = slices.DeleteFunc(path, func(d string) bool {
		d = filepath.Clean(d)
		return fromPATH[d] && filepath.IsAbs(d) && (withinAny(d, p.brainDirs) || withinAny(fsx.Resolve(d), p.brainDirs))
	})
	path = append(path, toolFallbackDirs()...)
	if n, err := findNode(); err == nil {
		// The site's processes run with node's folder first on PATH.
		found = append(found, n)
		path = append(path, filepath.Dir(n))
	}
	for _, f := range found {
		abs := AbsPath(f)
		out.Files = append(out.Files, abs, fsx.Resolve(abs))
		if pkg := nodePackage(fsx.Resolve(abs)); pkg != "" {
			out.Dirs = append(out.Dirs, pkg)
			// #!/usr/bin/env node: the bridge runs the Plaud CLI with its
			// own folder first on PATH, everything else with its own PATH.
			for _, pp := range []string{plaudPATH(abs), os.Getenv("PATH")} {
				if node := lookPathIn("node", pp); node != "" {
					out.Files = append(out.Files, node, fsx.Resolve(node))
				}
			}
		}
	}
	out.Files = append(out.Files, rcloneFallbacks()...)
	out.Dirs = append(out.Dirs, filepath.Join(home, nvmNodeVersions))
	for _, d := range path {
		// exec.LookPath skips relative entries.
		if d = filepath.Clean(d); filepath.IsAbs(d) {
			out.Path = append(out.Path, d)
		}
	}
	for _, s := range []*[]string{&out.Files, &out.Dirs, &out.Path} {
		slices.Sort(*s)
		*s = slices.Compact(*s)
	}
	return out
}

// lookPathIn is exec.LookPath for name in the list of folders path.
func lookPathIn(name, path string) string {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// absPath is p made absolute against the working directory, or p itself
// when it is empty or that fails.
func AbsPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// Available reports why brain runs cannot be sandboxed on this machine, or
// nil when they can.
func (sp *SandboxProfiler) Available() error {
	switch sp.backend {
	case backendSandboxExec:
		if _, err := os.Stat(sp.execPath); err != nil {
			return fmt.Errorf("%s not available: %w", sp.execPath, err)
		}
		return nil
	case backendBwrap:
		if _, err := os.Stat(sp.bwrapPath); err != nil {
			return fmt.Errorf("%s not available: %w", sp.bwrapPath, err)
		}
		return sp.probe()
	}
	return fmt.Errorf("brains are sandboxed with sandbox-exec on macOS or bubblewrap in the fridolin-core container, and this is %s outside it", runtime.GOOS)
}

// probeBwrap runs bubblewrap once with the namespaces a brain's run gets.
// Docker's default seccomp profile refuses them, and its masked /proc
// keeps a new one from being mounted: compose.yaml's security_opt allows
// both (docs/CORE.md).
func probeBwrap(bwrap string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bwrap, "--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc",
		"--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--die-with-parent", "--", "/bin/true")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("bubblewrap cannot make a brain's namespaces here (%v: %s); the container needs compose.yaml's security_opt (docs/CORE.md)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// pathKind is what path is, following symlinks: "dir", "file", or "" when
// it does not exist.
func pathKind(path string) string {
	fi, err := os.Stat(path)
	switch {
	case err != nil:
		return ""
	case fi.IsDir():
		return "dir"
	}
	return "file"
}

// bwrapPolicy is brain id's bubblewrap policy; the caller holds sp.mu.
func (sp *SandboxProfiler) bwrapPolicy(id string) (sandbox.BwrapPolicy, error) {
	if sp.DataDir == "" || sp.State == nil {
		return sandbox.BwrapPolicy{}, errors.New("the sandbox needs the data folder, which holds each brain's own state")
	}
	own, ok := sp.workDirs[id]
	if !ok || len(own) == 0 {
		return sandbox.BwrapPolicy{}, fmt.Errorf("brain %q has no folder", id)
	}
	ctx := sandboxContextNow(sp.home)
	state := sp.State(id)
	files := filepath.Join(config.Layout{Root: sp.DataDir}.Core(), "sandbox", id)
	p := sandbox.BwrapPolicy{
		Brain: id, Home: state.Dir,
		Passwd: filepath.Join(files, "passwd"), Group: filepath.Join(files, "group"),
		System: []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc"},
		Kind:   sp.kind,
	}
	if sp.bridgeExe != "" {
		if dir := platform.LayoutOf(sp.bridgeExe).Dir; dir != "" {
			p.System = append(p.System, dir)
		} else {
			p.System = append(p.System, filepath.Dir(sp.bridgeExe))
		}
	}
	programs := sandboxConfig.bridgeProgramsOf
	if sp.programs != nil {
		programs = sp.programs
	}
	for _, f := range programs(sp.sandboxConfig, ctx.Home).Files {
		// The folders of the programs there are; the bridge also lists
		// places it would look (Homebrew, ~/.local/bin) that may not exist.
		if d := filepath.Dir(f); sp.kind(f) != "" && !fsx.Within(d, sp.DataDir) && !withinAny(d, sp.brainDirs) {
			p.System = append(p.System, d)
		}
	}
	p.Write = append(p.Write, own...)
	p.Write = append(p.Write, state.Dir)
	if sp.Inbox != nil {
		p.Write = append(p.Write, sp.Inbox(id))
	}
	if sp.Tokens != nil {
		p.Read = append(p.Read, sp.Tokens(id))
	}
	for _, a := range sp.ExtraAllow {
		p.Read = append(p.Read, AbsPath(a))
	}
	if sp.hostHome != "" {
		p.HostHome = sp.hostHome
		// What a brain read in your home folder on the Mac and needs here:
		// your git identity (unless sandbox.git_config is "deny"), never
		// git's stored credentials.
		if sp.GitConfig != "deny" {
			p.Read = append(p.Read, filepath.Join(sp.hostHome, ".gitconfig"), filepath.Join(sp.hostHome, ".config", "git"))
		}
		p.Mask = append(p.Mask, filepath.Join(sp.hostHome, ".git-credentials"), filepath.Join(sp.hostHome, ".config", "git", "credentials"))
		// ~/.local/bin in the container's own HOME, which the image's entry
		// point fills with links to its tools for the scripts that name
		// ~/.local/bin/gh and the like (container/entrypoint.sh); nothing
		// of the Mac's.
		p.Read = append(p.Read, filepath.Join(sp.hostHome, ".local", "bin"))
	}
	if sp.PlaudShared {
		// plaud.brain_access: the login in ~/.plaud, read-only but for
		// tokens.json, which a brain's plaud rewrites in place when it
		// refreshes the login (as on macOS: it cannot replace the file).
		plaudDir := filepath.Join(ctx.Home, ".plaud")
		p.Read = append(p.Read, plaudDir)
		for _, f := range plaudpkg.LoginFiles {
			if login := filepath.Join(plaudDir, f); sp.kind(login) == "file" {
				p.Write = append(p.Write, login)
			}
		}
	}
	// The data dir is not bound, but a folder bound above it would show
	// its secrets: they are masked then.
	l := config.Layout{Root: sp.DataDir}
	p.Mask = append(p.Mask, l.Secrets(), l.Tsnet(), l.Core(), l.DashboardToken(), l.DashboardSessions(),
		l.ScriptsToken(), filepath.Dir(l.RcloneConf()), filepath.Dir(l.GoogleClient()), l.Nodes(), l.Connections(),
		// The vault's index and documents, the audit log, the memory
		// indexes and standing intents: brains reach them through the
		// brain API and their MCP tools only.
		l.Audit(), l.Vault(), filepath.Dir(l.MemoryIndex(id)), filepath.Dir(l.Intents(id)))
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		p.Mask = append(p.Mask, l.VaultDB()+suffix)
	}
	for other, dirs := range sp.workDirs {
		if other != id {
			p.Mask = append(p.Mask, dirs...)
		}
	}
	if sp.DBPath != "" {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			p.Mask = append(p.Mask, sp.DBPath+suffix)
		}
	}
	if sp.configFile != "" {
		p.Mask = append(p.Mask, sp.configFile, sp.configFile+".bak", config.DotEnvPath(sp.configFile))
	}
	if sp.CredsDir != "" {
		p.Mask = append(p.Mask, AbsPath(sp.CredsDir))
	}
	for _, d := range sp.ExtraDeny {
		p.Mask = append(p.Mask, AbsPath(d))
	}
	sp.dropUnlinked(&p)
	return p, nil
}

// pathUnlinked reports whether path, following symlinks, is a file that
// no name on its disk points to any more. In the container that is a file
// Docker bound by itself, such as ~/.gitconfig, which was replaced on the
// host after the container started (git config --global writes a new file
// and renames it over the old one) or removed there: the bind holds on to
// the old file, whose link count is 0, and bubblewrap cannot bind that
// into a run ("Can't bind mount … No such file or directory").
func pathUnlinked(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	n, ok := fsx.LinkCount(path, fi)
	return ok && n == 0
}

// dropUnlinked leaves out of p's binds the files pathUnlinked finds, any
// one of which would stop every run at its start: the run goes without
// them until the core restarts, which binds the files there are now. It
// reports each of them once (reportReplaced).
func (sp *SandboxProfiler) dropUnlinked(p *sandbox.BwrapPolicy) {
	unlinked := sp.unlinked
	if unlinked == nil {
		unlinked = pathUnlinked
	}
	var gone []string
	keep := func(paths []string) []string {
		var out []string
		for _, d := range paths {
			if unlinked(d) {
				gone = append(gone, d)
				continue
			}
			out = append(out, d)
		}
		return out
	}
	p.Read, p.Write = keep(p.Read), keep(p.Write)
	sp.reportReplaced(gone)
}

// reportReplaced logs each of paths the first time a run goes without it
// and hands those to onReplaced, apart from the run.
func (sp *SandboxProfiler) reportReplaced(paths []string) {
	if len(paths) == 0 {
		return
	}
	sp.replacedMu.Lock()
	var fresh []string
	for _, p := range paths {
		if sp.replaced[p] {
			continue
		}
		if sp.replaced == nil {
			sp.replaced = map[string]bool{}
		}
		sp.replaced[p] = true
		fresh = append(fresh, p)
	}
	on := sp.onReplaced
	sp.replacedMu.Unlock()
	for _, p := range fresh {
		log.Printf("sandbox: %s was replaced or removed on the machine the core runs on after the core started; brains run without it until the core restarts (docker restart fridolin-core)", p)
	}
	if len(fresh) > 0 && on != nil {
		go on(fresh)
	}
}

// bwrapProfile renders brain id's bubblewrap command line; the caller
// holds sp.mu.
func (sp *SandboxProfiler) bwrapProfile(id, liveTokens string) (string, error) {
	p, err := sp.bwrapPolicy(id)
	if err != nil {
		return "", err
	}
	p = sp.withLiveTokens(p, liveTokens)
	agent := cmp.Or(sp.claudePath, "claude")
	if found, err := exec.LookPath(agent); err == nil {
		agent = AbsPath(found)
	} else if !filepath.IsAbs(agent) {
		agent = "/usr/local/bin/claude"
	}
	argv, err := sandbox.BwrapArgs(p, agent, []string{"..."})
	if err != nil {
		return "", err
	}
	return sp.bwrapPath + "\n" + strings.Join(argv, "\n") + "\n", nil
}

// withLiveTokens has p read a live session's own token folder,
// liveTokens; for a run (""), it keeps every live session's out of sight,
// also where an allow_paths entry holds the data dir. The folder is made
// first: a mask needs it there, and one made while a run goes would show.
func (sp *SandboxProfiler) withLiveTokens(p sandbox.BwrapPolicy, liveTokens string) sandbox.BwrapPolicy {
	if liveTokens != "" {
		p.Read = append(p.Read, liveTokens)
		return p
	}
	all := filepath.Join(AbsPath(sp.DataDir), liveTokensDirName)
	_ = os.MkdirAll(all, 0o700) // without it, nothing is there to hide yet
	p.Mask = append(p.Mask, all)
	return p
}

// bwrapCommand writes brain id's passwd and group and returns bubblewrap's
// command line for prog with args.
func (sp *SandboxProfiler) bwrapCommand(id, liveTokens, prog string, args []string) (string, []string, error) {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	p, err := sp.bwrapPolicy(id)
	if err != nil {
		return "", nil, err
	}
	p = sp.withLiveTokens(p, liveTokens)
	if err := os.MkdirAll(filepath.Dir(p.Passwd), 0o700); err != nil {
		return "", nil, err
	}
	for path, data := range map[string]string{p.Passwd: sandbox.BrainPasswd(id, p.RunHome()), p.Group: sandbox.BrainGroup(id)} {
		if err := fsx.WriteFileAtomic(path, []byte(data), 0o644, false); err != nil {
			return "", nil, err
		}
	}
	argv, err := sandbox.BwrapArgs(p, prog, args)
	if err != nil {
		return "", nil, err
	}
	return sp.bwrapPath, argv, nil
}

// Command returns the program and arguments that run prog with args as
// brain brainID under its profile. The profile goes inline (-p): a profile
// file in a shared TMPDIR could be swapped by another brain between being
// written and being read, and a brain that made TMPDIR unwritable broke
// the sandbox. The caller creates the brain's own state first, which the
// profile pins, and points the run at it (see prepareBrainState).
func (sp *SandboxProfiler) Command(brainID, prog string, args []string) (string, []string, error) {
	return sp.command(brainID, "", prog, args)
}

// command is Command, for a live session (liveTokens, its own token
// folder, which it reads and the brain's runs do not) or a run ("").
func (sp *SandboxProfiler) command(brainID, liveTokens, prog string, args []string) (string, []string, error) {
	if err := sp.Available(); err != nil {
		return "", nil, err
	}
	if sp.backend == backendBwrap {
		return sp.bwrapCommand(brainID, liveTokens, prog, args)
	}
	profile, err := sp.profile(brainID, liveTokens)
	if err != nil {
		return "", nil, err
	}
	return sp.execPath, append([]string{"-p", profile, prog}, args...), nil
}

type sandboxConfig struct {
	sandbox.Settings
	// claudePath, rclonePath, plaudCLIPath and viewer name the programs the
	// bridge itself runs outside the sandbox; see bridgeProgramsOf.
	claudePath, codexPath, antigravityPath, rclonePath, plaudCLIPath string
	viewer                                                           bool

	// brainDirs are the configured brain folders, as configured and by
	// their real paths: the bridge runs nothing from a folder of its PATH
	// inside one (see setBridgePATH).
	brainDirs []string
}

func sandboxContextNow(home string) sandbox.Context {
	cwd, err := os.Getwd()
	return sandbox.Context{Home: home, WorkingDir: cwd, WorkingDirErr: err, TempDir: os.TempDir(), TmuxSocket: filepath.Join(cmp.Or(os.Getenv("TMUX_TMPDIR"), "/tmp"), fmt.Sprintf("tmux-%d", os.Getuid()))}
}

func sandboxInstallLayoutOf(l platform.BridgeLayout) sandbox.InstallLayout {
	return sandbox.InstallLayout{Dir: l.Dir, Source: l.Source}
}

// Profile is brain id's sandbox as text: the sandbox-exec profile, or in
// the container bubblewrap's command line, one argument per line, for the
// agent's binary (what `fridolin check --print-sandbox` prints).
func (sp *SandboxProfiler) Profile(id string) (string, error) {
	return sp.profile(id, "")
}

// profile is Profile, for a live session (see command) or a run.
func (sp *SandboxProfiler) profile(id, liveTokens string) (string, error) {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	if sp.backend == backendBwrap {
		return sp.bwrapProfile(id, liveTokens)
	}
	ctx := sandboxContextNow(sp.home)
	var layout sandbox.InstallLayout
	if sp.bridgeExe != "" {
		layout = sandboxInstallLayoutOf(platform.LayoutOf(sp.bridgeExe))
	}
	return sandbox.Profile(sandbox.Policy{Settings: sp.Settings, Context: ctx, WorkDirs: sp.workDirs, ConfigFile: sp.configFile, ConfigEnvFile: config.DotEnvPath(sp.configFile), BridgeExe: sp.bridgeExe, Layout: layout, Programs: sp.bridgeProgramsOf(ctx.Home), LiveTokens: liveTokens}, id)
}

func (p sandboxConfig) protected(home string, l platform.BridgeLayout) []sandbox.ProtectedPath {
	return p.Settings.Protected(sandboxContextNow(home), sandboxInstallLayoutOf(l), p.bridgeProgramsOf(home))
}

func protectedIn(dir string, paths []sandbox.ProtectedPath) (string, bool) {
	return sandbox.ProtectedIn(sandboxContextNow(""), dir, paths)
}

// nodePackage returns the npm package folder that holds the file p
// (…/node_modules/<name> or …/node_modules/@scope/<name>), or "".
func nodePackage(p string) string {
	const nm = "/node_modules/"
	i := strings.LastIndex(p, nm)
	if i < 0 {
		return ""
	}
	rest := strings.Split(p[i+len(nm):], "/")
	n := 1
	if strings.HasPrefix(rest[0], "@") {
		n = 2
	}
	if len(rest) <= n {
		return ""
	}
	return p[:i+len(nm)] + strings.Join(rest[:n], "/")
}

func withinAny(p string, dirs []string) bool {
	return slices.ContainsFunc(dirs, func(d string) bool { return fsx.Within(p, d) })
}
