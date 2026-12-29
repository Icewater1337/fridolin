package nodeproto

import (
	"encoding/json"
	"fmt"
)

// GitHostCap (git-host) holds the git server's repositories for the core
// (docs/GITSERVER.md), in a folder of their own in the node's state dir.
// Every node with git offers it unless node.json says "git_host": false;
// it needs no approval of its own: the owner's choice of the machine on
// the core's Git page is that (nodes.Registry.ApproveGitHost).
type GitHostCap struct {
	// Version is git's, for the page.
	Version string `json:"version,omitempty"`
}

// Check reports what is wrong with the declaration.
func (g *GitHostCap) Check() error {
	if g != nil && len(g.Version) > 64 {
		return fmt.Errorf("git_host: a version of %d characters", len(g.Version))
	}
	return nil
}

// The git methods run one operation of internal/gitrepo on the node as a
// session: GitOpen starts it, GitWrite and GitRead carry what goes in and
// what comes out in pieces of at most GitPiece, and GitClose ends it, also
// halfway. An operation reads and writes at the same time, so both may be
// called at once, each one call after the other.
const (
	MethodGitOpen  = "git.open"
	MethodGitWrite = "git.write"
	MethodGitRead  = "git.read"
	MethodGitClose = "git.close"
)

// GitMethods are the methods of git-host.
var GitMethods = []string{MethodGitOpen, MethodGitWrite, MethodGitRead, MethodGitClose}

const (
	// GitPiece is the most one GitWrite or GitRead carries. It is small
	// for a slow line: a message has seconds to go out, its wait for those
	// before it included, or the node loses its connection, and
	// GitSessions pieces may go at once, a third larger as base64. Each
	// side takes a larger one, which versions before this one send.
	GitPiece = 512 << 10
	// GitSessions is how many the core runs on one node at once: each may
	// have two calls waiting there, and the node serves eight.
	GitSessions = 3
)

// GitOpenParams start an operation.
type GitOpenParams struct {
	// Op is a gitrepo.Op; the node knows what it may be.
	Op json.RawMessage `json:"op"`
}

// GitSession names a session: GitOpen's answer, GitClose's parameters.
type GitSession struct {
	ID string `json:"id"`
}

// GitWriteParams hand over the next piece; EOF says it is the last.
type GitWriteParams struct {
	ID   string `json:"id"`
	Data []byte `json:"data,omitempty"`
	EOF  bool   `json:"eof,omitempty"`
}

// GitWriteResult says Busy when the operation has not taken the piece
// before yet: send the same one again.
type GitWriteResult struct {
	Busy bool `json:"busy,omitempty"`
}

// GitReadResult is the next piece, empty when nothing came for a while.
// Done comes with the last one, and with it the operation's Result or its
// Error (a gitrepo.Result and a gitrepo.Error).
type GitReadResult struct {
	Data   []byte          `json:"data,omitempty"`
	Done   bool            `json:"done,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}
