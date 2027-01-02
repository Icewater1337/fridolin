package app

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/brain"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/google"
	"github.com/Icewater1337/fridolin/internal/manifest"
	prompttext "github.com/Icewater1337/fridolin/internal/prompt"
)

// commandRunner composes provider arguments, host environment and sandbox
// policy. The runtime supplies every process and output lifecycle callback.
type commandRunner struct {
	sandbox *SandboxProfiler
	hooks   *BrainHooks
	// env is the bridge's environment, of which runs get part
	// (childEnv), home its home folder, and waits how long a run's
	// notice, grace and output copies wait.
	env   Environment
	home  string
	waits waits
}

func (r *commandRunner) Run(ctx context.Context, spec brain.RunSpec, callbacks claudecli.Callbacks) claudecli.Result {
	var pol *runPolicy
	if r.hooks != nil && r.hooks.Admit != nil {
		p, err := r.hooks.Admit(spec)
		if err != nil {
			return claudecli.Result{Err: err}
		}
		pol = p
	}
	res, handled := claudecli.Result{}, false
	if r.hooks != nil {
		res, handled = r.hooks.Live.run(r, ctx, spec, callbacks, pol)
	}
	if !handled {
		res = r.run(ctx, spec, callbacks, pol)
	}
	if r.hooks != nil && r.hooks.Ended != nil {
		r.hooks.Ended(pol, res)
	}
	return res
}

func (r *commandRunner) run(ctx context.Context, spec brain.RunSpec, callbacks claudecli.Callbacks, pol *runPolicy) claudecli.Result {
	s, prompt := spec.Settings, spec.Prompt
	deadline := claudecli.TimedOut(s.RunTimeout)
	ownEffort := pol != nil && pol.Effort != "" && s.Provider == manifest.ProviderClaude
	if pol != nil && (pol.DisallowedTools != nil || ownEffort) {
		// A scheduled agent's own list and effort, for its runs only.
		// Codex and Antigravity keep their own effort setting, as they do
		// for a brain's effort.
		own := *s
		if pol.DisallowedTools != nil {
			own.DisallowedTools = *pol.DisallowedTools
		}
		if ownEffort {
			own.Effort = pol.Effort
		}
		s = &own
	}
	if pol != nil && pol.Timeout > 0 {
		// A scheduled agent's timeout, in place of run_timeout_minutes:
		// the brain's worker set the run's context by it already
		// (chat.Inbound.RunTimeout); this names it in the error, and
		// holds a run that reached here without it.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, pol.Timeout)
		defer cancel()
		deadline = claudecli.TimedOut(pol.Timeout)
	}

	external := r.sandbox != nil && r.sandbox.Enabled()
	var args []string
	switch s.Provider {
	case manifest.ProviderCodex:
		if err := claudecli.ValidateCodexTools(s.DisallowedTools); err != nil {
			return claudecli.Result{Err: err}
		}
		args = codexArgs(s, spec.Dir, external)
	case manifest.ProviderAntigravity:
		if err := claudecli.ValidateAntigravityTools(s.DisallowedTools); err != nil {
			return claudecli.Result{Err: err}
		}
		// The args come once the run's tools are known (below).
	case manifest.ProviderClaude:
		mcpConfig, settings := "", ""
		if !s.InheritUser {
			mcpConfig = mcpConfigOf(spec.ID, spec.Dir)
			settings = excludeInstructionsAbove(spec.Dir, r.home)
		}
		args = claudeArgs(s, mcpConfig, settings)
		if spec.Message.Partial != nil {
			// Only a run whose answer is heard as it is written: the
			// stream is many times longer with it.
			args = withArgsBeforePrint(args, []string{claudecli.PartialArg})
		}
	}
	if s.Provider != manifest.ProviderClaude {
		// Neither has AskUserQuestion.
		prompt = strings.ReplaceAll(prompt, prompttext.AskUserQuestionNote, "If you need clarification, ask in your final reply and end the turn. The answer arrives as a new message.")
	}
	var providerEnv []string
	agyServers := map[string]any{}
	if s.Provider == manifest.ProviderAntigravity && r.hooks != nil && r.hooks.SiteSetup != nil {
		server, env, instructions, err := r.hooks.SiteSetup(spec.ID)
		if err != nil {
			return claudecli.Result{Err: err}
		}
		if server != nil {
			agyServers[siteMCPServerName] = antigravityMCPServer(server[0], server[1:], nil)
			providerEnv = env
			prompt = instructions + prompt
		}
	}
	if s.Provider == manifest.ProviderCodex && r.hooks != nil && r.hooks.CodexSetup != nil {
		extra, env, instructions, err := r.hooks.CodexSetup(spec.ID)
		if err != nil {
			return claudecli.Result{Err: err}
		}
		args = withArgsBeforePrint(args, extra)
		providerEnv = env
		prompt = instructions + prompt
	}
	if s.Provider == manifest.ProviderClaude && r.hooks != nil && r.hooks.ExtraArgs != nil {
		extra := r.hooks.ExtraArgs(spec.ID)
		args = withArgsBeforePrint(args, extra)
	}
	var runEnv []string
	if r.hooks != nil && r.hooks.RunEnv != nil {
		run := runInfoFor(spec.ID, spec.Message)
		run.Policy = pol
		run.OwnerGitHub = s.Manifest.GitHub
		run.Slot = spec.Slot
		access := r.hooks.RunEnv(run)
		// After Wait: the tools the run started have exited by then, or
		// are left behind and lose the brain API with the run.
		defer access.Done()
		runEnv = access.Env
		// The bridge's own tools, for every run: which of them a run
		// gets, the bridge decides by the run's token (mcpTools).
		args = withArgsBeforePrint(args, runMCPArgs(s.Provider, access))
		if server, env := antigravityRunMCP(access); server != nil && s.Provider == manifest.ProviderAntigravity {
			agyServers[mcpServerName] = server
			runEnv = append(slices.Clone(runEnv), env...)
		}
	}
	if s.Provider == manifest.ProviderAntigravity {
		_, bridgeTools := agyServers[mcpServerName]
		args = antigravityArgs(s, external, getenv(r.env, "GEMINI_API_KEY") != "", bridgeTools)
		prompt = claudecli.AntigravityPrompt(prompt)
	}

	binary, finalArgs, env, err := r.command(spec, s, args, providerEnv, runEnv, "")
	if err != nil {
		return claudecli.Result{Err: err}
	}
	if s.Provider == manifest.ProviderAntigravity {
		// Its HOME exists now (prepareBrainState).
		if err := writeAntigravityHome(antigravityHome(s.DataDir, spec.ID), agyServers); err != nil {
			log.Printf("brain %s: preparing agy's home: %v", spec.ID, err)
			return claudecli.Result{Err: err}
		}
	}

	// Only once the sandbox is settled: a refused run starts no process.
	spec.BeforeStart()

	started := callbacks.Started
	callbacks.Started = func(pid int) func() {
		cleanup := started(pid)
		rec := recordRun(s.DataDir, spec.ID, pid)
		return func() {
			if rec != "" {
				_ = os.Remove(rec)
			}
			if cleanup != nil {
				cleanup()
			}
		}
	}
	callbacks.GraceExpired = func() {
		log.Printf("brain %s: %s's output was still open %v after its result; stopping what is left of the run", spec.ID, claudecli.AgentName(string(s.Provider)), r.waits.postResultGrace)
	}
	return claudecli.Run(ctx, claudecli.Invocation{
		Run:      claudecli.Spawn{WaitDelay: r.waits.runWaitDelay, Binary: binary, Args: finalArgs, Dir: spec.Dir, Env: env, Prompt: prompt},
		Provider: string(s.Provider), ExitGrace: r.waits.postResultGrace, NoticeAfter: r.waits.workingNotice,
		DeadlineError: deadline,
	}, callbacks)
}

// command is the process that runs the agent for spec: the resolved
// binary, wrapped by the sandbox, with args, and the environment it gets
// (providerEnv and runEnv are its own variables on top of the brain's).
// It is the same for a one-off run and a live session, whose sandbox also
// reads its own token folder, liveTokens ("" for a run).
func (r *commandRunner) command(spec brain.RunSpec, s *brain.Settings, args, providerEnv, runEnv []string, liveTokens string) (binary string, finalArgs, env []string, err error) {
	// Wrap the spawn in sandbox-exec so prompt injection in an incoming message
	// cannot reach another brain's tree or cross-session Claude state. The brain
	// still runs with --dangerously-skip-permissions for tool freedom; the
	// sandbox enforces the read scope at the OS layer regardless. That is also
	// why a sandbox that cannot be set up refuses the run instead of spawning
	// without it: the fallback would quietly drop the only barrier left.
	switch s.Provider {
	case manifest.ProviderCodex:
		binary = s.CodexPath
	case manifest.ProviderAntigravity:
		binary = s.AntigravityPath
	case manifest.ProviderClaude:
		binary = s.ClaudePath
	}
	// Absolute, as the sandboxes need it: a bare "claude", "codex" or "agy" is
	// looked up on the bridge's PATH here, not left to bubblewrap.
	resolved, err := resolveAgentBinary(s.Provider, binary, r.home)
	if err != nil {
		log.Printf("brain %s: %v", spec.ID, err)
		return "", nil, nil, err
	}
	binary = resolved
	agentBinary := binary
	finalArgs = args
	extraEnv := append([]string{"FRIDOLIN_BRAIN_ID=" + spec.ID}, dataEnv(s)...)
	extraEnv = append(extraEnv, providerEnv...)
	extraEnv = append(extraEnv, google.CalendarEnv(spec.ID, s.Manifest, s.CredsDir)...)
	extraEnv = append(extraEnv, plaudOptOut...)
	if s.Zone != nil {
		extraEnv = append(extraEnv, zoneEnv(s.Zone.String())...)
	}
	if s.ToolsDir != "" {
		// Prompts and skills run the helpers as $FRIDOLIN_TOOLS_DIR/<tool>,
		// wherever the bridge is installed.
		extraEnv = append(extraEnv, "FRIDOLIN_TOOLS_DIR="+s.ToolsDir)
	}
	if path := s.PlaudPATH; path != "" || len(s.OwnPATH) > 0 {
		if path == "" {
			path = getenv(r.env, "PATH")
		}
		dirs := append(slices.Clone(s.OwnPATH), filepath.SplitList(path)...)
		extraEnv = append(extraEnv, "PATH="+strings.Join(dirs, string(filepath.ListSeparator))) // replaces the bridge's
	}
	extraEnv = append(extraEnv, runEnv...)
	if s.Provider != manifest.ProviderClaude || (r.sandbox != nil && r.sandbox.Enabled()) {
		// The brain's own Claude Code config dir, TMPDIR and caches, the
		// only places outside its folder and inbox the profile lets it
		// write, made before the profile pins them. With a config dir of
		// its own the CLI no longer finds your login in the keychain,
		// which the profile closes anyway: brains log in with
		// CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY from the bridge's
		// environment.
		stateEnv, err := prepareBrainState(s.DataDir, s.MediaDir, spec.ID, s.InheritUser)
		if err == nil && r.sandbox != nil && r.sandbox.Enabled() {
			binary, finalArgs, err = r.sandbox.command(spec.ID, liveTokens, agentBinary, args)
		}
		if err != nil {
			log.Printf("brain %s: sandbox unavailable, refusing to run: %v", spec.ID, err)
			return "", nil, nil, brain.ErrSandboxUnavailable
		}
		extraEnv = append(extraEnv, stateEnv...)
		switch s.Provider {
		case manifest.ProviderCodex:
			extraEnv = append(extraEnv, "CODEX_HOME="+brainStateOf(s.DataDir, spec.ID).codex)
		case manifest.ProviderAntigravity:
			// agy keeps everything under $HOME/.gemini; its updater
			// is off as Claude Code's is below (=1 does not turn it off).
			extraEnv = append(extraEnv, "HOME="+antigravityHome(s.DataDir, spec.ID), "AGY_CLI_DISABLE_AUTO_UPDATE=true")
		case manifest.ProviderClaude:
		}
		// The profile denies writes to the CLI's own install, so its
		// auto-updater could download a new version on every run and never
		// switch to it. This replaces the bridge's own value.
		extraEnv = append(extraEnv, "DISABLE_AUTOUPDATER=1")
	}
	// Only the variables on childEnvAllowlist: anyone who may message the
	// brain can ask it to print its environment.
	scope := claudeChild
	switch s.Provider {
	case manifest.ProviderCodex:
		scope = codexChild
	case manifest.ProviderAntigravity:
		scope = antigravityChild
	case manifest.ProviderClaude:
	}
	env = childEnv(r.env, scope, s.EnvPassthrough, extraEnv...)
	return binary, finalArgs, env, nil
}

// runMCPArgs are the CLI arguments that start a run's MCP server, the one
// with the bridge's tools (see brainRunEnv), or none when the run has
// none. Claude Code takes its --mcp-config file, beside the brain's own
// .mcp.json; Codex takes the same command line as -c settings, and passes
// the server the two variables that lead it to the bridge. Antigravity
// takes none: its server is in the brain's mcp_config.json.
func runMCPArgs(provider manifest.Provider, access runAccess) []string {
	if provider == manifest.ProviderAntigravity {
		// agy reads its servers from mcp_config.json (writeAntigravityHome).
		return nil
	}
	if provider == manifest.ProviderCodex {
		if len(access.MCPCommand) == 0 {
			return nil
		}
		args, _ := json.Marshal(access.MCPCommand[1:])
		key := "mcp_servers." + mcpServerName
		return []string{
			"-c", key + ".command=" + strconv.Quote(access.MCPCommand[0]),
			"-c", key + ".args=" + string(args),
			"-c", key + `.env_vars=["FRIDOLIN_API","FRIDOLIN_BRAIN_TOKEN_FILE"]`,
			// A delegated task can take minutes; Codex gives a tool 60
			// seconds unless told otherwise.
			"-c", key + ".tool_timeout_sec=" + strconv.Itoa(int(maxDelegateWait/time.Second)+60),
		}
	}
	if access.MCPConfig == "" {
		return nil
	}
	// The bridge's own tools need no permission of the CLI: the bridge
	// decides by the run's token which a run has. Without
	// dangerously_skip_permissions, `claude -p` would refuse them, and
	// with them request_approval, the step that asks before an
	// irreversible one.
	return []string{"--mcp-config", access.MCPConfig, "--allowed-tools", "mcp__" + mcpServerName}
}
