package diskclean

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/platform"
)

const (
	// minFolder is the least a build folder takes to be worth a question.
	minFolder = 2_000_000_000
	// repoDepth is how deep below the home folder a repository is looked
	// for, and buildDepth how deep below that a build folder.
	repoDepth, buildDepth = 4, 4
	maxFolders            = 20
	maxKeys               = 5
)

// buildNames are the names build tools give their output.
var buildNames = []string{"build", "out", "dist", "target", "node_modules", "DerivedData", "_build", "cmake-build-debug", "cmake-build-release"}

// notInHome are the folders of the home folder that hold no source code,
// and that macOS asks the user about when a program looks into them.
var notInHome = []string{"Applications", "Desktop", "Documents", "Downloads", "Library", "Movies", "Music", "Pictures", "Public"}

// ErrNotAFolder is Remove's answer for a path that is not, or no longer,
// one of Folders'.
var ErrNotAFolder = errors.New("not a build folder that may go")

// Folders are the large folders of build output in the user's
// repositories, the largest first: named as build tools name theirs,
// ignored by git, without a file git tracks and without a repository of
// their own inside.
func (m Machine) Folders(ctx context.Context) ([]nodeproto.DiskFolder, error) {
	var out []nodeproto.DiskFolder
	err := m.eachCandidate(ctx, func(repo, path string) error {
		f, err := m.inspect(ctx, repo, path)
		if err == nil && f.Bytes >= minFolder {
			out = append(out, f)
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b nodeproto.DiskFolder) int { return cmp.Compare(b.Bytes, a.Bytes) })
	out = out[:min(len(out), maxFolders)]
	if len(out) == 0 {
		return out, nil
	}
	open, err := m.OpenFiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("which files are in use: %w", err)
	}
	for i := range out {
		out[i].InUse = anyIn(open, out[i].Path)
	}
	return out, nil
}

// Remove deletes path, one of Folders', after looking at it again: it
// must still be all that Folders says, and no program may use it.
func (m Machine) Remove(ctx context.Context, path string) (uint64, error) {
	repo := ""
	err := m.eachCandidate(ctx, func(r, p string) error {
		if p == path {
			repo = r
			return fs.SkipAll
		}
		return ctx.Err()
	})
	if err != nil {
		return 0, err
	}
	if repo == "" {
		return 0, fmt.Errorf("%s: %w", path, ErrNotAFolder)
	}
	f, err := m.inspect(ctx, repo, path)
	if err != nil {
		return 0, err
	}
	open, err := m.OpenFiles(ctx)
	if err != nil {
		return 0, fmt.Errorf("which files are in use: %w", err)
	}
	if anyIn(open, path) {
		return 0, fmt.Errorf("%s: a program is using it", path)
	}
	rel, err := filepath.Rel(repo, path)
	if err != nil {
		return 0, err
	}
	// Through the repository's root, so that nothing outside it goes.
	root, err := os.OpenRoot(repo)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if err := root.RemoveAll(rel); err != nil {
		return 0, err
	}
	return f.Bytes, nil
}

func anyIn(open []string, dir string) bool {
	return slices.ContainsFunc(open, func(p string) bool { return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator)) })
}

// eachCandidate calls f for every folder with a build name in a git
// repository below the home folder. It enters no hidden folder, which
// keeps it away from keys, settings and Fridolin's own data, follows no
// symlink and leaves build folders inside a build folder to that one. f
// ends the walk with fs.SkipAll.
func (m Machine) eachCandidate(ctx context.Context, f func(repo, path string) error) error {
	home, err := filepath.EvalSymlinks(m.Home)
	if err != nil {
		return err
	}
	var walk func(dir, repo string, depth int) error
	walk = func(dir, repo string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if fi, err := os.Lstat(filepath.Join(dir, ".git")); err == nil && dir != home {
			if repo, depth = dir, buildDepth; !fi.IsDir() && !fi.Mode().IsRegular() {
				return nil
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil // not ours to read
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() || strings.HasPrefix(name, ".") || dir == home && slices.Contains(notInHome, name) {
				continue
			}
			path := filepath.Join(dir, name)
			switch {
			case slices.Contains(buildNames, name) && repo != "":
				err = f(repo, path)
			case depth > 1:
				err = walk(path, repo, depth-1)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(home, "", repoDepth+1); err != nil && !errors.Is(err, fs.SkipAll) {
		return err
	}
	return nil
}

// inspect measures the candidate path of repo and refuses one that holds
// more than build output.
func (m Machine) inspect(ctx context.Context, repo, path string) (nodeproto.DiskFolder, error) {
	f := nodeproto.DiskFolder{Path: path, Repo: repo}
	git := m.Find("git")
	if git == "" {
		return f, fmt.Errorf("%s: no git to ask: %w", path, ErrNotAFolder)
	}
	rel, err := filepath.Rel(repo, path)
	if err != nil {
		return f, err
	}
	// The repository's settings may name programs for git to run; the one
	// these two commands would run is turned off.
	ask := func(args ...string) (string, error) {
		return m.step(ctx, append([]string{git, "-C", repo, "-c", "core.fsmonitor=false"}, args...)...)
	}
	if out, err := ask("check-ignore", "--", rel+"/"); err != nil || strings.TrimSpace(out) == "" {
		return f, fmt.Errorf("%s: git does not ignore it: %w", path, ErrNotAFolder)
	}
	if out, err := ask("ls-files", "--", rel); err != nil || strings.TrimSpace(out) != "" {
		return f, fmt.Errorf("%s: git tracks files in it: %w", path, ErrNotAFolder)
	}
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if d.Name() == ".git" {
			return fmt.Errorf("%s: a repository in it: %w", path, ErrNotAFolder)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		f.Bytes += platform.FileUsage(fi)
		if fi.ModTime().After(f.Changed) {
			f.Changed = fi.ModTime().UTC().Truncate(time.Second)
		}
		if len(f.Keys) < maxKeys && looksLikeKey(d.Name()) && !strings.Contains(p, "node_modules") {
			if in, err := filepath.Rel(path, p); err == nil {
				f.Keys = append(f.Keys, in)
			}
		}
		return nil
	})
	return f, err
}

// looksLikeKey reports whether a file of this name may be a private key.
func looksLikeKey(name string) bool {
	if strings.HasSuffix(name, ".pub") {
		return false
	}
	return strings.HasPrefix(name, "id_ed25519") || strings.HasPrefix(name, "id_rsa") || strings.HasPrefix(name, "id_ecdsa") ||
		slices.Contains([]string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore"}, filepath.Ext(name))
}
