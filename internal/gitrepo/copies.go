package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The copies of repositories as one file each, what is in the folder, and
// its upkeep.

// bundle writes the repository with all its refs, the original's as last
// seen among them: without those, a restored repository would take a
// branch the original has removed since for a new one, and send it back.
func (e *Engine) bundle(ctx context.Context, name string, out io.Writer) (string, error) {
	dir, err := e.dir(name)
	if err != nil {
		return "", err
	}
	refs, err := e.refs(ctx, dir)
	if err != nil {
		return "", err
	}
	if len(refs) == 0 {
		return "", nil
	}
	tmp, err := os.MkdirTemp(e.tmpDir(), "bundle-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "repo.bundle")
	if _, err := e.run(ctx, dir, nil, "bundle", "create", "--quiet", file, "--all"); err != nil {
		return "", err
	}
	// The refs may have moved since: what the file has counts.
	d, err := e.bundleDigest(ctx, dir, file)
	if err != nil {
		return "", err
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = io.Copy(out, f)
	return d, err
}

// bundleDigest is the digest of the refs in a bundle.
func (e *Engine) bundleDigest(ctx context.Context, dir, file string) (string, error) {
	out, err := e.run(ctx, dir, nil, "bundle", "list-heads", file)
	if err != nil {
		return "", err
	}
	refs := map[string]string{}
	for line := range strings.Lines(out) {
		if oid, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && strings.HasPrefix(name, "refs/") {
			refs[name] = oid
		}
	}
	return digest(refs), nil
}

// restore makes the repository from the bundle in in; nothing there makes
// an empty one.
func (e *Engine) restore(ctx context.Context, s Spec, replace bool, in io.Reader) (string, error) {
	tmp, err := os.MkdirTemp(e.tmpDir(), "restore-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "repo.bundle")
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, in)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	repo, err := e.initBare(ctx, s.DefaultBranch)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(repo)
	if n > 0 {
		if _, err := e.run(ctx, repo, nil, "bundle", "verify", "--quiet", file); err != nil {
			return "", err
		}
		if _, err := e.run(ctx, repo, []string{"GIT_ALLOW_PROTOCOL=file"}, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", file, "+refs/*:refs/*"); err != nil {
			return "", err
		}
	}
	refs, err := e.refs(ctx, repo)
	if err != nil {
		return "", err
	}
	if n > 0 {
		if want, err := e.bundleDigest(ctx, repo, file); err != nil || want != digest(refs) {
			return "", errors.Join(errors.New("the restored repository is not what the copy holds"), err)
		}
	}
	dir, err := e.dir(s.Name)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(dir); err == nil {
		if !replace {
			return "", errf(CodeExists, "a repository %s is there already", s.Name)
		}
		if err := e.remove(ctx, s.Name); err != nil {
			return "", err
		}
	}
	release, err := e.hold(ctx, s.Name)
	if err != nil {
		return "", err
	}
	defer release()
	e.forget(s.Name)
	return digest(refs), os.Rename(repo, dir)
}

// list is every repository in the folder.
func (e *Engine) list(ctx context.Context) ([]Info, error) {
	names, err := e.names()
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(names))
	for _, n := range names {
		i, err := e.info(ctx, n)
		if err != nil {
			if dir, derr := e.dir(n); derr == nil {
				if _, serr := os.Stat(dir); errors.Is(serr, fs.ErrNotExist) {
					continue // removed meanwhile
				}
			}
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		out = append(out, i)
	}
	return out, nil
}

func (e *Engine) names() ([]string, error) {
	entries, err := os.ReadDir(e.reposDir())
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range entries {
		if n, ok := strings.CutSuffix(d.Name(), ".git"); ok && d.IsDir() && CheckName(n) == nil {
			out = append(out, n)
		}
	}
	return out, nil
}

func (e *Engine) info(ctx context.Context, name string) (Info, error) {
	dir, err := e.dir(name)
	if err != nil {
		return Info{Name: name}, err
	}
	i := Info{Name: name, Bytes: size(dir)}
	refs, err := e.refs(ctx, dir)
	if err != nil {
		return i, err
	}
	i.Digest = digest(refs)
	for ref := range refs {
		switch {
		case strings.HasPrefix(ref, "refs/heads/"):
			i.Branches++
		case strings.HasPrefix(ref, "refs/tags/"):
			i.Tags++
		}
	}
	i.Head = strings.TrimPrefix(e.head(ctx, dir), "refs/heads/")
	out, err := e.run(ctx, dir, nil, "for-each-ref", "--sort=-committerdate", "--count=1", "--format=%(committerdate:unix)", "refs/heads")
	if err != nil {
		return i, err
	}
	if at, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64); err == nil {
		i.Last = time.Unix(at, 0).UTC()
	}
	return i, nil
}

// size is what the files below dir take; what goes meanwhile counts not.
func size(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// Loose objects and packs from which on maintain packs a repository.
const (
	packLoose = 500
	packPacks = 10
)

// maintain packs the repositories that need it and drops what is older
// than trashDays.
func (e *Engine) maintain(ctx context.Context) error {
	names, err := e.names()
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range names {
		if err := e.maintainRepo(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
		}
	}
	return errors.Join(append(errs, EmptyTrash(e.root, e.now()))...)
}

// EmptyTrash drops what is older than trashDays from the trash of the
// engine's folder root, if there is one: also on a machine that no longer
// holds the repositories, where no engine runs.
func EmptyTrash(root string, now time.Time) error {
	trash := filepath.Join(root, "trash")
	entries, err := os.ReadDir(trash)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	errs := []error{err}
	old := now.UTC().AddDate(0, 0, -trashDays)
	for _, d := range entries {
		stamp, _, _ := strings.Cut(d.Name(), "-")
		if at, err := time.Parse("20060102", stamp); err == nil && at.Before(old) {
			errs = append(errs, os.RemoveAll(filepath.Join(trash, d.Name())))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) maintainRepo(ctx context.Context, name string) error {
	dir, err := e.dir(name)
	if err != nil {
		return err
	}
	refs, err := e.refs(ctx, dir, gonePrefix)
	if err != nil {
		return err
	}
	var cmds []string
	old := e.now().UTC().AddDate(0, 0, -trashDays).Format("20060102")
	for ref := range refs {
		if day, _, ok := gone(ref); ok && day < old {
			cmds = append(cmds, "delete "+ref)
		}
	}
	if err := e.updateRefs(ctx, dir, cmds); err != nil {
		return err
	}
	out, err := e.run(ctx, dir, nil, "count-objects", "-v")
	if err != nil {
		return err
	}
	count := map[string]int{}
	for line := range strings.Lines(out) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ": "); ok {
			count[k], _ = strconv.Atoi(v)
		}
	}
	if count["count"] < packLoose && count["packs"] < packPacks {
		return nil
	}
	// Objects nobody names stay for two weeks (gc.pruneExpire): a push
	// under way may be about to name them.
	_, err = e.run(ctx, dir, nil, "gc", "--quiet")
	return err
}
