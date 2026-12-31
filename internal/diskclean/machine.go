package diskclean

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/platform"
)

// This is the machine the process runs on, as the user whose home folder
// and cache folder (os.UserHomeDir, os.UserCacheDir) these are; its
// programs run with environ.
func This(home, cache string, environ []string) Machine {
	h := host{home: home, environ: append(slices.Clone(environ), "HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_ENV_HINTS=1", "GIT_OPTIONAL_LOCKS=0")}
	return Machine{Home: home, Cache: cache, Find: h.find, Run: h.run, Now: time.Now, OpenFiles: h.openFiles}
}

type host struct {
	home    string
	environ []string
}

// find looks on the PATH, and where Homebrew, Docker and uv put their
// programs, which a service's PATH often leaves out.
func (h host) find(name string) string {
	if p, err := platform.LookPath(name); err == nil {
		return p
	}
	dirs := []string{
		"/opt/homebrew/bin",
		"/usr/local/bin",
		"/home/linuxbrew/.linuxbrew/bin", // personal-data:ignore (where Homebrew installs itself on every Linux)
		"/usr/sbin",
		filepath.Join(h.home, ".local", "bin"),
	}
	for _, dir := range dirs {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func (h host) run(ctx context.Context, argv ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = h.environ
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	platform.IsolateProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	stop, err := platform.StartGroup(cmd)
	if err == nil {
		err = cmd.Wait()
		stop()
	}
	if err != nil {
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			err = fmt.Errorf("%w: %s", err, line)
		}
	}
	return stdout.Bytes(), err
}

// openFiles asks lsof, or on Linux without it reads /proc.
func (h host) openFiles(ctx context.Context) ([]string, error) {
	if lsof := h.find("lsof"); lsof != "" {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		out, err := h.run(ctx, lsof, "-n", "-P", "-w", "-u", strconv.Itoa(os.Getuid()), "-F", "n")
		// lsof exits with 1 when it could not look at something too; any
		// other failure (a timeout, a kill) may have cut the list short.
		if exit := (*exec.ExitError)(nil); err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1 || ctx.Err() != nil) {
			return nil, fmt.Errorf("lsof: %w", err)
		}
		if len(out) == 0 {
			return nil, errors.Join(errors.New("lsof says nothing"), err)
		}
		var paths []string
		for line := range strings.Lines(string(out)) {
			if p, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), "n/"); ok {
				paths = append(paths, "/"+p)
			}
		}
		return paths, nil
	}
	if runtime.GOOS != "linux" {
		return nil, errors.New("no lsof here")
	}
	var paths []string
	for _, pattern := range []string{"/proc/[0-9]*/fd/*", "/proc/[0-9]*/cwd"} {
		links, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, l := range links {
			if p, err := os.Readlink(l); err == nil && filepath.IsAbs(p) {
				paths = append(paths, p)
			}
		}
	}
	if len(paths) == 0 {
		return nil, errors.New("/proc shows no open files")
	}
	return paths, nil
}
