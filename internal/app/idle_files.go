package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/platform"
	"github.com/Icewater1337/fridolin/internal/usedfiles"
)

// Which files of the brain folders nobody uses (docs/DISK.md, "Moving
// files to the cloud"). A brain folder is also its owner's folder, so the
// rules name what may go rather than what may not: large recordings,
// pictures, documents and archives that nothing touched for two months,
// that no brain named in a tool call and nobody opened on the Files page
// since, that no script or instruction of the brain names, that git does
// not track, that do not lie beside code, and that the brain's backup
// settings let into the cloud.

const (
	// idleFileFor is how long nobody may have used a file.
	idleFileFor = 60 * 24 * time.Hour
	// idleFileMin is the size from which moving a file is worth it.
	idleFileMin = 256 << 10
)

// codeKinds and codeFiles tell a folder of code, whose pictures and
// archives a program may need.
var codeKinds = map[string]bool{".py": true, ".js": true, ".mjs": true, ".ts": true, ".tsx": true, ".jsx": true, ".go": true, ".html": true, ".css": true,
	".sh": true, ".swift": true, ".rb": true, ".rs": true, ".c": true, ".h": true, ".java": true, ".kt": true, ".php": true, ".ipynb": true, ".tex": true}

var codeFiles = map[string]bool{"package.json": true, "go.mod": true, "pyproject.toml": true, "requirements.txt": true, "Cargo.toml": true,
	"Makefile": true, "Dockerfile": true, "SKILL.md": true}

// textKinds are, beside codeKinds, what a brain's skills and instructions
// are written in, and textFolders where they are, beside the top.
var textKinds = map[string]bool{".md": true, ".txt": true, ".json": true, ".jsonc": true, ".yaml": true, ".yml": true, ".toml": true}

var textFolders = map[string]bool{"skills": true, "schedules": true, "agents": true, ".claude": true}

// keptFolders are folder names nothing goes from: what a brain works with.
var keptFolders = map[string]bool{"skills": true, "memories": true, "node_modules": true, "__pycache__": true, "venv": true}

// errOwnerSessionsUnknown is why no file of the brain folders goes where
// the owner's own Claude Code and Codex sessions cannot be read, neither
// here nor by the node on this machine: whether they used a file cannot be
// judged.
var errOwnerSessionsUnknown = errors.New("nothing in the brain folders moves: whether you still use a file cannot be judged, since your own Claude Code and Codex sessions cannot be read")

// idleFile is a file of a brain folder that may go.
type idleFile struct {
	brain string
	rel   string // in the brain's folder, slash-separated
	size  int64
	last  time.Time // when it last changed
}

// idleFiles lists the files that may go from the brain folders outside the
// data dir (the vault itself looks after those in it), the longest unused
// first. on says which folders count; nil for all. A folder that cannot
// be judged, or whose brain is at work, keeps everything.
func (s *vaultService) idleFiles(ctx context.Context, now time.Time, on func(dir string) bool) ([]idleFile, error) {
	s.refreshLayout()
	l := s.currentLayout()
	var out []idleFile
	names, folders := map[string]bool{}, []string{}
	for _, id := range slices.Sorted(maps.Keys(l.absBrainDirs)) {
		dir := l.absBrainDirs[id]
		b, known := l.backups[dir]
		if _, inside := l.rel(dir); inside || !known || b.Skip != "" || on != nil && !on(dir) || s.busy != nil && s.busy(id) {
			continue
		}
		files, err := s.idleIn(ctx, now, id, dir, b, l)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			s.log.Warn("vault: looking for unused files", "brain", id, "err", err)
			continue
		}
		if len(files) > 0 {
			folders = append(folders, dir)
		}
		for _, f := range files {
			names[usedfiles.Word(path.Base(f.rel))] = true
		}
		out = append(out, files...)
	}
	if len(out) == 0 {
		return nil, nil
	}
	used, err := s.ownerUsed(ctx, now.Add(-idleFileFor), folders, slices.Sorted(maps.Keys(names)))
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("vault: no unused files of the brain folders move", "err", err)
		}
		return nil, err
	}
	out = slices.DeleteFunc(out, func(f idleFile) bool { return used[usedfiles.Word(path.Base(f.rel))] })
	slices.SortStableFunc(out, func(a, b idleFile) int { return a.last.Compare(b.last) })
	return out, nil
}

// ownerUsed are the files that the owner's own Claude Code and Codex
// sessions used since then, as far as names, of files in folders, has
// them. These sessions are also the brains' where those run without a
// state of their own (no sandbox) or with the owner's setup. In the
// container the owner's home is not there, and the node on the machine
// reads them.
func (s *vaultService) ownerUsed(ctx context.Context, since time.Time, folders, names []string) (map[string]bool, error) {
	why := errors.New("the core runs in its container")
	if !s.container {
		used, err := usedfiles.InOwnerSessions(ctx, since, s.cfgs.Get().Home, func(name string) string { return getenv(s.env, name) })
		if err == nil {
			return used, nil
		}
		why = err
	}
	if s.nodeUsed != nil && ctx.Err() == nil {
		used, err := s.nodeUsed(ctx, since, folders, names)
		if err == nil {
			return used, nil
		}
		why = fmt.Errorf("%w; %w", why, err)
	}
	return nil, cmp.Or(ctx.Err(), fmt.Errorf("%w: %w", errOwnerSessionsUnknown, why))
}

// idleIn lists the files of brain id's folder dir that may go, but for
// what the owner's own sessions used (ownerUsed).
func (s *vaultService) idleIn(ctx context.Context, now time.Time, id, dir string, b brainBackup, l vaultLayout) ([]idleFile, error) {
	since := now.Add(-idleFileFor)
	var out []idleFile
	var texts []string // scripts, skills and instructions
	// code says that rel lies in a folder of code, text that all that is
	// written there counts as instructions.
	var walk func(rel string, code, text bool) error
	walk = func(rel string, code, text bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			if rel == "" {
				return err
			}
			return nil // it goes on without what it cannot see
		}
		below := code
		for _, e := range entries {
			if e.Name() == ".git" && rel != "" && !text {
				return nil // a repository of its own
			}
			code = code || codeFiles[e.Name()] || !e.IsDir() && codeKinds[strings.ToLower(path.Ext(e.Name()))]
		}
		if rel != "" {
			// A script at the top of a brain folder does not make all of it
			// a folder of code, only what lies beside it.
			below = code
		}
		for _, e := range entries {
			name, sub := e.Name(), path.Join(rel, e.Name())
			if strings.HasPrefix(name, ".") && !textFolders[name] || strings.ContainsFunc(name, unicode.IsControl) || b.excluded(sub) {
				continue
			}
			if e.IsDir() {
				abs := filepath.Join(dir, filepath.FromSlash(sub))
				if _, brain := l.backups[abs]; brain || slices.Contains(l.secretDirs, abs) {
					continue
				}
				words := text || textFolders[name]
				if !words && keptFolders[name] || name == "node_modules" || packageName(name) {
					continue
				}
				if err := walk(sub, below || words, words); err != nil {
					return err
				}
				continue
			}
			if ext := strings.ToLower(path.Ext(name)); e.Type().IsRegular() && name != movedNoteName &&
				(codeKinds[ext] || codeFiles[name] || textKinds[ext] && (text || rel == "") || ext == "" && (text || executable(e))) {
				texts = append(texts, filepath.Join(dir, filepath.FromSlash(sub)))
			}
			if code || !e.Type().IsRegular() || !usedfiles.Kind(name) {
				continue
			}
			fi, err := e.Info()
			if err != nil || fi.Size() < idleFileMin {
				continue
			}
			// The time it changed tells of a file with an old date that was
			// put there last week, too.
			if last := s.lastChange(fi); last.Before(since) {
				out = append(out, idleFile{brain: id, rel: sub, size: fi.Size(), last: last})
			}
		}
		return nil
	}
	if err := walk("", false, false); err != nil || len(out) == 0 {
		return nil, err
	}
	tracked := map[string]bool{}
	if s.gitFiles != nil {
		list, err := s.gitFiles(ctx, id, dir)
		if err != nil {
			return nil, err
		}
		for _, f := range list {
			tracked[norm.NFC.String(f)] = true
		}
	}
	state := brainStateOf(AbsPath(s.cfgs.Boot().DataDir), id)
	used, err := usedfiles.InSessions(ctx, since, filepath.Join(state.claude, "projects"), filepath.Join(state.codex, "sessions"))
	if err != nil {
		return nil, fmt.Errorf("reading what its runs used: %w", err)
	}
	if s.viewed != nil {
		names, err := s.viewed(id, since)
		if err != nil {
			return nil, fmt.Errorf("reading what was opened on the Files page: %w", err)
		}
		for _, n := range names {
			used[usedfiles.Word(path.Base(n))] = true
		}
	}
	for _, p := range texts {
		if err := usedfiles.InText(p, used); err != nil {
			return nil, fmt.Errorf("reading what its scripts use: %w", err)
		}
	}
	return slices.DeleteFunc(out, func(f idleFile) bool {
		return tracked[norm.NFC.String(f.rel)] || used[usedfiles.Word(path.Base(f.rel))]
	}), nil
}

// packageName reports whether a folder's name has an extension, as that of a
// package has, which macOS shows as one document or library (talk.key,
// Photos Library.photoslibrary). "3. Bills" and "v1.2" have none.
func packageName(name string) bool {
	ext := strings.TrimPrefix(path.Ext(strings.TrimPrefix(name, ".")), ".")
	return ext != "" && !strings.ContainsFunc(ext, unicode.IsSpace) && strings.ContainsFunc(ext, unicode.IsLetter)
}

func executable(e fs.DirEntry) bool {
	fi, err := e.Info()
	return err == nil && fi.Mode()&0o111 != 0
}

func (s *vaultService) lastChange(fi fs.FileInfo) time.Time {
	if s.changed != nil {
		return s.changed(fi)
	}
	return platform.LastChange(fi)
}

// gitFilesOf lists the files git tracks in the brain folder dir, none when
// it lies in no repository.
func (b *App) gitFilesOf(ctx context.Context, id, dir string) ([]string, error) {
	for d := dir; !fsx.Exists(filepath.Join(d, ".git")); d = filepath.Dir(d) {
		if d == filepath.Dir(d) {
			return nil, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := b.brainGit(ctx, id, dir, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// brainAtWork reports whether brain id has a run in flight.
func (b *App) brainAtWork(id string) bool {
	br := b.brainMgrGet(id)
	if br == nil {
		return true
	}
	rt := br.Snapshot()
	return rt.Running != nil || rt.Background != nil
}

// idleSum is what files take, and how many there are by brain.
func idleSum(files []idleFile) (bytes int64, brains map[string]int) {
	brains = map[string]int{}
	for _, f := range files {
		bytes += f.size
		brains[f.brain]++
	}
	return bytes, brains
}
