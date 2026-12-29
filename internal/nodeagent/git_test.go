package nodeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// A node empties the trash by itself: once the repositories moved away,
// the core asks it for nothing.
func TestGitTrash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	trash := filepath.Join(dir, "git", "trash")
	fresh := time.Now().UTC().Format("20060102-150405") + "-b.git"
	for _, d := range []string{"20200101-000000-a.git", fresh} {
		if err := os.MkdirAll(filepath.Join(trash, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	(&Agent{Dir: dir, Logf: t.Logf}).gitTrash(ctx)
	(&Agent{Dir: t.TempDir(), Logf: t.Logf}).gitTrash(ctx) // one that never held any
	if e, err := os.ReadDir(trash); err != nil || len(e) != 1 || e[0].Name() != fresh {
		t.Errorf("trash = %v, %v", e, err)
	}
}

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
