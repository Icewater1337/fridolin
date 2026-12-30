package nodeproto

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// A brain on its node (docs/NODES.md, "The brain on its node"): with full
// access, the core may run a trusted brain's live session on the node
// itself, natively, as the node's user, instead of in the core's
// container. The session is an interactive Claude Code that the node starts
// and keeps; it reaches the core's brain API over the tailnet with a token
// the core hands it, as the session in the container reaches it on
// loopback.

// The methods of the brain family.
const (
	// MethodBrainStart starts a brain's session (BrainStartParams →
	// BrainSession).
	MethodBrainStart = "brain.start"
	// MethodBrainStatus reads it (BrainRef → BrainSession).
	MethodBrainStatus = "brain.status"
	// MethodBrainStop ends it (BrainRef → BrainSession).
	MethodBrainStop = "brain.stop"
	// MethodBrainFile puts a file that came with a message into the
	// session's inbox on the node (BrainFileParams → BrainFile).
	MethodBrainFile = "brain.file"
)

// BrainMethods are the methods of a brain on its node. Full access grants
// them, with exec or terminal approved as well (Capabilities.Allows).
var BrainMethods = []string{MethodBrainStart, MethodBrainStatus, MethodBrainStop, MethodBrainFile}

// Bounds of the brain family.
const (
	maxBrainArgs     = 64
	maxBrainArgLen   = 4096
	maxBrainEnv      = 64
	maxBrainSettings = 64 << 10
	// MaxBrainFileChunk is the most one brain.file call carries: a larger
	// file goes in several, each appended to the last. The core sends
	// SendPiece at a time.
	MaxBrainFileChunk = 8 << 20
)

// BrainStartParams start a brain's session. The node runs its own claude
// with Args after the MCP config it writes itself (Fridolin's tools, its
// own fridolin with MCPArgs, Token and API), in Folder, with Env added to
// its own environment.
type BrainStartParams struct {
	// Brain is the brain's id.
	Brain string `json:"brain"`
	// Folder is the brain's folder, absolute on the node.
	Folder string `json:"folder"`
	// Args are claude's arguments, each an option or an option's value;
	// the first is an option, so that the node's --mcp-config before them
	// ends there.
	Args []string `json:"args"`
	// MCPArgs are the arguments of the node's fridolin for the session's
	// MCP server: mcp --run ID --live.
	MCPArgs []string `json:"mcp_args"`
	// Env is added to the session's environment, KEY=value each.
	Env []string `json:"env,omitempty"`
	// Token is the session's brain API token, which the node keeps in a
	// file of its own (FRIDOLIN_BRAIN_TOKEN_FILE), and API the core's
	// brain API as the node reaches it (FRIDOLIN_API).
	Token string `json:"token"`
	API   string `json:"api"`
}

// BrainRef names a session.
type BrainRef struct {
	ID string `json:"id"`
}

// BrainSession is a session as the node has it.
type BrainSession struct {
	ID    string `json:"id"`
	Brain string `json:"brain"`
	// Running is false once the CLI exited; Err then says how.
	Running bool   `json:"running"`
	PID     int    `json:"pid,omitempty"`
	Err     string `json:"err,omitempty"`
	// Screen is the end of what the CLI showed, for the core's log when
	// it did not come up.
	Screen string `json:"screen,omitempty"`
}

// BrainFileParams write part of a file into a session's inbox: Data at the
// end of the file Name (a base name), which the first part (Append false)
// creates anew.
type BrainFileParams struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Data   []byte `json:"data"`
	Append bool   `json:"append,omitempty"`
}

// BrainFile is where the file is on the node.
type BrainFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

var brainIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

// Check reports what is wrong with p, as both sides check it.
func (p BrainStartParams) Check() error {
	switch {
	case !brainIDPattern.MatchString(p.Brain):
		return fmt.Errorf("brain %q is not a brain id", p.Brain)
	case CheckAbsPath(p.Folder) != nil:
		return fmt.Errorf("folder: %w", CheckAbsPath(p.Folder))
	case len(p.Args) == 0 || !strings.HasPrefix(p.Args[0], "-"):
		return errors.New("args must start with an option")
	case len(p.Args) > maxBrainArgs, len(p.Env) > maxBrainEnv, len(p.MCPArgs) > maxBrainArgs:
		return errors.New("too many arguments or variables")
	case strings.TrimSpace(p.Token) == "" || strings.ContainsAny(p.Token, " \t\r\n"):
		return errors.New("no token")
	case !strings.HasPrefix(p.API, "https://") && !strings.HasPrefix(p.API, "http://"):
		return fmt.Errorf("api %q is no http(s) address", p.API)
	}
	for _, a := range append(append([]string{}, p.Args...), p.MCPArgs...) {
		if len(a) > maxBrainSettings || strings.ContainsRune(a, 0) {
			return errors.New("an argument is too long or holds a NUL")
		}
	}
	for _, kv := range p.Env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || len(kv) > maxBrainArgLen || strings.ContainsRune(kv, 0) {
			return fmt.Errorf("env %q is not KEY=value", textOf(kv))
		}
	}
	return nil
}

// CheckName reports whether name is a plain file name for a session's inbox.
func (p BrainFileParams) CheckName() error {
	if p.Name == "" || p.Name != filepath.Base(p.Name) || p.Name == "." || p.Name == ".." || strings.ContainsAny(p.Name, `/\`+"\x00") {
		return fmt.Errorf("%q is not a file name", textOf(p.Name))
	}
	if len(p.Data) > MaxBrainFileChunk {
		return fmt.Errorf("a part holds at most %d bytes", MaxBrainFileChunk)
	}
	return nil
}

// textOf is s cut for an error message.
func textOf(s string) string {
	if len(s) > 80 {
		return s[:80] + "…"
	}
	return s
}
