package app

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
)

// TestGoldenBwrapHostHome pins a brain's run in the container of a native
// install moved there (core migrate --from-native): its folder bound at
// the Mac's path on top of an empty HOME at the Mac's home folder, the
// credentials folder never bound, ~/.gitconfig read-only, the container's
// own ~/.local/bin (the image's tool links) read-only, the Plaud login
// with plaud.brain_access read-only but for tokens.json, and git's stored
// credentials masked.
func TestGoldenBwrapHostHome(t *testing.T) {
	t.Parallel()
	sb := config.SandboxConfig{CredentialsDir: "/Users/you/.secrets", AllowPaths: []string{"/Users/you/shared"}}
	sp := bwrapProfiler(t, sb, map[string][]string{
		"main":   {"/Users/you/Main"},
		"family": {"/Users/you/Family"},
	}, map[string]string{"/Users/you/.plaud/tokens.json": "file", "/Users/you/.config/git": "dir"})
	sp.hostHome = "/Users/you"
	sp.home = "/Users/you"
	sp.PlaudShared = true
	got, err := sp.Profile("main")
	if err != nil {
		t.Fatal(err)
	}
	assertGolden(t, "sandbox/bwrap-host-home.args", []byte(got))
}

func TestContainerHostHome(t *testing.T) {
	// Serial: InContainer and ContainerHostHome read the process's
	// environment.
	t.Setenv(HostHomeVar, "/Users/you")
	setenv(t, "HOME", "/Users/you")
	t.Setenv("FRIDOLIN_CONTAINER", "")
	if got := ContainerHostHome(); got != "" {
		t.Errorf("outside the container: %q", got)
	}
}

// A file Docker bound by itself whose host file was replaced since the
// container started (git config --global renames a new ~/.gitconfig over
// the old one) has no name left, and bubblewrap fails to bind it, which
// stopped every run at its start. The run goes without it instead, and
// the owner hears of it once, not with every run.
func TestBwrapRunGoesWithoutAReplacedHostFile(t *testing.T) {
	t.Parallel()
	sp := bwrapProfiler(t, config.SandboxConfig{AllowPaths: []string{"/Users/you/shared"}}, map[string][]string{"main": {"/Users/you/Main"}}, nil)
	sp.hostHome = "/Users/you"
	sp.home = "/Users/you"
	sp.unlinked = func(p string) bool { return p == "/Users/you/.gitconfig" }
	heard := make(chan []string, 4)
	sp.onReplaced = func(paths []string) { heard <- paths }
	for range 2 {
		got, err := sp.Profile("main")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "/Users/you/.gitconfig") {
			t.Errorf("the replaced ~/.gitconfig is still bound:\n%s", got)
		}
		for _, kept := range []string{"/Users/you/Main", "/Users/you/shared", "/Users/you/.config/git"} {
			if !strings.Contains(got, "\n"+kept+"\n") {
				t.Errorf("%s is no longer bound:\n%s", kept, got)
			}
		}
	}
	select {
	case paths := <-heard:
		if !slices.Equal(paths, []string{"/Users/you/.gitconfig"}) {
			t.Errorf("reported %q", paths)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the replaced file was not reported")
	}
	select {
	case paths := <-heard:
		t.Errorf("reported again: %q", paths)
	case <-time.After(50 * time.Millisecond):
	}
}

// The owner hears which host file the runs go without and how to give
// it back to them.
func TestOwnerHearsOfAReplacedHostFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	h.b.hostFileReplaced([]string{"/Users/you/.gitconfig"})
	got := h.WaitSent(harnessDM, ".gitconfig was replaced or removed")
	if !strings.Contains(got, "docker restart fridolin-core") {
		t.Errorf("the message does not say how to fix it: %q", got)
	}
}

// pathUnlinked finds a regular file whose last name is gone, as a bind of
// a replaced host file looks in the container, and nothing else.
func TestPathUnlinked(t *testing.T) {
	t.Parallel()
	var fdDir string
	switch runtime.GOOS {
	case "linux":
		fdDir = "/proc/self/fd"
	case "darwin":
		fdDir = "/dev/fd"
	default:
		t.Skip("no /proc/self/fd or /dev/fd to reach a removed file by")
	}
	dir := t.TempDir()
	kept := filepath.Join(dir, "kept")
	gone := filepath.Join(dir, "gone")
	for _, p := range []string{kept, gone} {
		if err := os.WriteFile(p, []byte("[user]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(gone)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if !pathUnlinked(filepath.Join(fdDir, strconv.Itoa(int(f.Fd())))) {
		t.Error("a removed file that is still open is not found unlinked")
	}
	for _, p := range []string{kept, dir, gone, filepath.Join(dir, "missing")} {
		if pathUnlinked(p) {
			t.Errorf("%s is found unlinked", p)
		}
	}
}

// The Plaud login is shared writable whichever file the CLI keeps it in.
func TestBwrapSharesEveryPlaudLoginFile(t *testing.T) {
	t.Parallel()
	sp := bwrapProfiler(t, config.SandboxConfig{}, map[string][]string{"main": {"/Users/you/Main"}},
		map[string]string{"/Users/you/.plaud/plaud-secrets": "file"})
	sp.hostHome = "/Users/you"
	sp.home = "/Users/you"
	sp.PlaudShared = true
	got, err := sp.Profile("main")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "--bind\n/Users/you/.plaud/plaud-secrets\n/Users/you/.plaud/plaud-secrets") {
		t.Errorf("plaud-secrets not bound:\n%s", got)
	}
}
