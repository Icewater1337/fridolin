// Package diskclean frees space on the machine it runs on
// (docs/DISK.md): Clean deletes leftovers and caches that can be made
// again, from the fixed list in this file, and Folders and Remove find and
// delete large folders of build output, which the caller asks the owner
// about first. What may go is decided here and nowhere else: a caller
// says how much, never which files.
package diskclean

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/platform"
)

// Machine is the machine to clean.
type Machine struct {
	// Home is the user's home folder and Cache their cache folder
	// (os.UserCacheDir).
	Home, Cache string
	// Find is the path of a program, "" when it is not installed, and Run
	// runs one and returns its standard output.
	Find func(program string) string
	Run  func(ctx context.Context, argv ...string) ([]byte, error)
	Now  func() time.Time
	// OpenFiles are the paths programs have open, their working
	// directories among them.
	OpenFiles func(ctx context.Context) ([]string, error)
}

const (
	// oldAfter is how long something was not used before it counts as a
	// leftover, and busyFor how long it is left alone when everything that
	// can be made again goes: a build that runs may still need it. Go
	// marks a cache file it uses once an hour.
	oldAfter = 24 * time.Hour
	busyFor  = 2 * time.Hour
	// keepImages is how many of the core's images stay: the one it runs
	// and the one before, for a rollback.
	keepImages = 2
	// coreImage is the image the core runs from (docs/CORE.md).
	coreImage = "fridolin-core"
	// stepFor is how long one program may take.
	stepFor = 5 * time.Minute
)

var (
	// goCacheRe are the files of a Go build cache, and staticcheck's,
	// below its two-letter folders: not its fuzzing corpus, which building
	// again does not bring back.
	goCacheRe = regexp.MustCompile(`^[0-9a-f]{2}/[0-9a-f]{64}-[ad]$`)
	sizeRe    = regexp.MustCompile(`(?i)([0-9]+(?:\.[0-9]+)?)\s?([kmgt]?i?b)\b`)
)

// Clean deletes the leftovers nobody used for a day, and with p.All every
// cache on the list. What fails is in the result's items; the rest goes
// on.
func (m Machine) Clean(ctx context.Context, p nodeproto.DiskCleanParams) []nodeproto.DiskCleanItem {
	var out []nodeproto.DiskCleanItem
	add := func(what string, bytes uint64, err error) {
		switch {
		case err != nil:
			out = append(out, nodeproto.DiskCleanItem{What: what, Bytes: bytes, Error: err.Error()})
		case bytes > 0:
			out = append(out, nodeproto.DiskCleanItem{What: what, Bytes: bytes})
		}
	}
	unused := oldAfter
	if p.All {
		unused = busyFor
	}
	files := func(what, dir string, match func(rel string) bool) {
		n, err := Sweep(ctx, dir, m.Now().Add(-unused), match, p.DryRun)
		add(what, n, err)
	}
	any := func(string) bool { return true }

	files("Go's build cache", filepath.Join(m.Cache, "go-build"), goCacheRe.MatchString)
	sandboxes := filepath.Join(m.Home, ".cache", "fridolin-sbx")
	instances, _ := os.ReadDir(sandboxes)
	for _, i := range instances {
		if i.IsDir() {
			files("the build cache of FrIDE instance "+i.Name(), filepath.Join(sandboxes, i.Name(), "gobuild"), goCacheRe.MatchString)
		}
	}
	if p.All {
		files("staticcheck's cache", filepath.Join(m.Cache, "staticcheck"), goCacheRe.MatchString)
		files("npm's cache", filepath.Join(m.Home, ".npm", "_cacache"), any)
		for _, i := range instances {
			if i.IsDir() {
				files("npm's cache of FrIDE instance "+i.Name(), filepath.Join(sandboxes, i.Name(), "npm", "_cacache"), any)
			}
		}
		files("pip's cache", filepath.Join(m.Cache, "pip"), any)
	}
	out = append(out, m.docker(ctx, p)...)
	out = append(out, m.programs(ctx, p)...)
	return out
}

// programs has the package managers clean up after themselves.
func (m Machine) programs(ctx context.Context, p nodeproto.DiskCleanParams) []nodeproto.DiskCleanItem {
	var out []nodeproto.DiskCleanItem
	run := func(what string, program string, args ...string) {
		path := m.Find(program)
		if path == "" {
			return
		}
		text, err := m.step(ctx, append([]string{path}, args...)...)
		it := nodeproto.DiskCleanItem{What: what, Bytes: lastSize(text)}
		if err != nil {
			it.Error = err.Error()
		}
		if it.Bytes > 0 || it.Error != "" {
			out = append(out, it)
		}
	}
	brew := []string{"cleanup"}
	if p.All {
		brew = append(brew, "--prune=all")
	}
	if p.DryRun {
		brew = append(brew, "--dry-run")
	}
	run("old Homebrew versions and downloads", "brew", brew...)
	if p.All && !p.DryRun {
		// prune, not clean: a program uv runs from its cache keeps running.
		run("unused entries of uv's cache", "uv", "cache", "prune")
	}
	return out
}

// docker removes the core's old images and the image builder's cache.
func (m Machine) docker(ctx context.Context, p nodeproto.DiskCleanParams) []nodeproto.DiskCleanItem {
	path := m.Find("docker")
	if path == "" {
		return nil
	}
	list, err := m.step(ctx, path, "image", "ls", "--format", "{{.ID}}\t{{.Repository}}:{{.Tag}}\t{{.Size}}", coreImage)
	if err != nil {
		// Docker is installed and does not run: nothing of it can go.
		return nil
	}
	var out []nodeproto.DiskCleanItem
	used, err := m.step(ctx, path, "ps", "--all", "--format", "{{.Image}}")
	if err != nil {
		out = append(out, nodeproto.DiskCleanItem{What: "the core's old images", Error: err.Error()})
	} else {
		inUse := strings.Fields(used)
		// docker lists the newest first.
		n := 0
		for line := range strings.Lines(list) {
			f := strings.Split(strings.TrimSpace(line), "\t")
			if len(f) != 3 || !strings.HasPrefix(f[1], coreImage+":") || strings.HasSuffix(f[1], ":<none>") {
				continue
			}
			if n++; n <= keepImages || slices.Contains(inUse, f[1]) || slices.Contains(inUse, f[0]) {
				continue
			}
			it := nodeproto.DiskCleanItem{What: "the core's old image " + f[1], Bytes: lastSize(f[2])}
			if !p.DryRun {
				// Without --force: docker keeps an image a container has.
				if _, err := m.step(ctx, path, "image", "rm", f[1]); err != nil {
					it.Bytes, it.Error = 0, err.Error()
				}
			}
			out = append(out, it)
		}
	}
	it := nodeproto.DiskCleanItem{What: "Docker's build cache"}
	if p.DryRun {
		text, err := m.step(ctx, path, "system", "df", "--format", "{{.Type}}\t{{.Reclaimable}}")
		for line := range strings.Lines(text) {
			if kind, size, ok := strings.Cut(line, "\t"); ok && kind == "Build Cache" {
				it.Bytes = lastSize(size)
			}
		}
		if err != nil {
			it.Error = err.Error()
		}
	} else {
		prune := []string{path, "builder", "prune", "--all", "--force"}
		if !p.All {
			prune = append(prune, "--filter", "until="+strconv.Itoa(int(oldAfter/time.Hour))+"h")
		}
		text, err := m.step(ctx, prune...)
		it.Bytes = lastSize(text)
		if err != nil {
			it.Error = err.Error()
		}
	}
	if it.Bytes > 0 || it.Error != "" {
		out = append(out, it)
	}
	return out
}

func (m Machine) step(ctx context.Context, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, stepFor)
	defer cancel()
	out, err := m.Run(ctx, argv...)
	if err != nil {
		err = fmt.Errorf("%s: %w", strings.Join(append([]string{filepath.Base(argv[0])}, argv[1:]...), " "), err)
	}
	return string(out), err
}

// lastSize is the last size text names ("Total: 1.2GB"), 0 for none: how
// docker and brew end what they say about a cleanup.
func lastSize(text string) uint64 {
	all := sizeRe.FindAllStringSubmatch(text, -1)
	if len(all) == 0 {
		return 0
	}
	last := all[len(all)-1]
	n, err := strconv.ParseFloat(last[1], 64)
	if err != nil {
		return 0
	}
	unit := map[byte]float64{'b': 1, 'k': 1e3, 'm': 1e6, 'g': 1e9, 't': 1e12}[strings.ToLower(last[2])[0]]
	return uint64(n * unit)
}

// Sweep deletes the files below dir that match takes, by their path from
// dir with slashes, and that nobody wrote since before, and returns what
// they took. With dry it only counts. A dir that is not there or is no
// real folder holds none, and symlinks are never followed.
func Sweep(ctx context.Context, dir string, before time.Time, match func(rel string) bool, dry bool) (uint64, error) {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return 0, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var bytes uint64
	var failed error
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !d.Type().IsRegular() || !match(rel) {
			return nil // gone meanwhile, or not ours to read
		}
		fi, err := d.Info()
		if err != nil || !fi.ModTime().Before(before) {
			return nil
		}
		if !dry {
			if err := root.Remove(filepath.FromSlash(rel)); err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					failed = err
				}
				return nil
			}
		}
		bytes += platform.FileUsage(fi)
		return nil
	})
	return bytes, errors.Join(err, failed)
}

// SweepEntries deletes the files and folders directly in dir in which
// nothing changed since before, by changed, and returns what they took. An
// entry goes whole or stays whole: half a folder is of no use to whoever
// comes back to it. With dry it only counts.
func SweepEntries(ctx context.Context, dir string, before time.Time, changed func(fs.FileInfo) time.Time, dry bool) (uint64, error) {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return 0, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, err
	}
	var bytes uint64
	var failed error
	for _, e := range entries {
		var took uint64
		old := true
		err := fs.WalkDir(root.FS(), e.Name(), func(_ string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			if !changed(fi).Before(before) {
				old = false
				return fs.SkipAll
			}
			if fi.Mode().IsRegular() {
				took += platform.FileUsage(fi)
			}
			return nil
		})
		if ctx.Err() != nil {
			return bytes, ctx.Err()
		}
		if err != nil || !old {
			continue // not all of it can be told: it stays
		}
		if !dry {
			if err := root.RemoveAll(e.Name()); err != nil {
				failed = err
				continue
			}
		}
		bytes += took
	}
	return bytes, failed
}
