package nodeagent

import (
	"os/exec"
	"testing"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// A node offers to hold the git server's repositories unless node.json
// says no, and node.json cannot offer it by hand.
func TestGitHostDeclared(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	off := false
	if g := (&Agent{Dir: t.TempDir(), Logf: t.Logf}).gitHostDeclared(); g == nil || g.Version == "" {
		t.Errorf("by default: %+v", g)
	}
	if g := (&Agent{Dir: t.TempDir(), Logf: t.Logf, Config: Config{GitHost: &off}}).gitHostDeclared(); g != nil {
		t.Errorf("turned off: %+v", g)
	}
	if err := (&Config{Name: "nas", Core: "core:8766", Capabilities: nodeproto.Capabilities{GitHost: &nodeproto.GitHostCap{Version: "2.51.0"}}}).Check(); err == nil {
		t.Error("node.json offers git-host by hand")
	}
}
