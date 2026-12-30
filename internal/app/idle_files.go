package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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
)

// Which files of the brain folders nobody uses (docs/DISK.md, "Moving
// files to the cloud"). A brain folder is also its owner's folder, so the
// rules name what may go rather than what may not: large recordings,
// pictures, documents and archives that nothing touched for two months,
// that no brain named in a tool call since, that git does not track, that
// do not lie beside code, and that the brain's backup settings let into
// the cloud.

const (
	// idleFileFor is how long nobody may have used a file.
	idleFileFor = 60 * 24 * time.Hour
	// idleFileMin is the size from which moving a file is worth it.
	idleFileMin = 256 << 10
)

// idleKinds are the extensions of the files that may go: what people look
// at now and then, and no program needs to run.
var idleKinds = func() map[string]bool {
	out := map[string]bool{}
	for _, x := range strings.Fields(`pdf epub docx doc xlsx xls pptx ppt odt ods odp key pages numbers
		jpg jpeg png gif webp heic tif tiff bmp psd
		mp3 m4a wav ogg oga opus flac aac amr aiff
		mp4 m4v mov mkv avi webm 3gp
		zip gz tgz tar 7z rar bz2 xz`) {
		out["."+x] = true
	}
	return out
}()

// codeKinds and codeFiles tell a folder of code, whose pictures and
// archives a program may need.
var codeKinds = map[string]bool{".py": true, ".js": true, ".mjs": true, ".ts": true, ".tsx": true, ".jsx": true, ".go": true, ".html": true, ".css": true,
	".sh": true, ".swift": true, ".rb": true, ".rs": true, ".c": true, ".h": true, ".java": true, ".kt": true, ".php": true, ".ipynb": true, ".tex": true}

var codeFiles = map[string]bool{"package.json": true, "go.mod": true, "pyproject.toml": true, "requirements.txt": true, "Cargo.toml": true,
	"Makefile": true, "Dockerfile": true, "SKILL.md": true}

// keptFolders are folder names nothing goes from: what a brain works with.
var keptFolders = map[string]bool{"skills": true, "memories": true, "node_modules": true, "__pycache__": true, "venv": true}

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
		out = append(out, files...)
	}
	slices.SortStableFunc(out, func(a, b idleFile) int { return a.last.Compare(b.last) })
	return out, nil
}

func (s *vaultService) idleIn(ctx context.Context, now time.Time, id, dir string, b brainBackup, l vaultLayout) ([]idleFile, error) {
	since := now.Add(-idleFileFor)
	var out []idleFile
	var walk func(rel string, code bool) error
	walk = func(rel string, code bool) error {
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
		if rel != "" {
			for _, e := range entries {
				if e.Name() == ".git" {
					return nil // a repository of its own
				}
				code = code || codeFiles[e.Name()] || codeKinds[strings.ToLower(path.Ext(e.Name()))]
			}
		}
		for _, e := range entries {
			name, sub := e.Name(), path.Join(rel, e.Name())
			if strings.HasPrefix(name, ".") || strings.ContainsFunc(name, unicode.IsControl) || b.excluded(sub) {
				continue
			}
			if e.IsDir() {
				abs := filepath.Join(dir, filepath.FromSlash(sub))
				if _, brain := l.backups[abs]; keptFolders[name] || brain || slices.Contains(l.secretDirs, abs) {
					continue
				}
				if err := walk(sub, code); err != nil {
					return err
				}
				continue
			}
			if code || !e.Type().IsRegular() || !idleKinds[strings.ToLower(path.Ext(name))] {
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
	if err := walk("", false); err != nil || len(out) == 0 {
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
	used, err := namedFiles(ctx, since, filepath.Join(state.claude, "projects"), filepath.Join(state.codex, "sessions"))
	if err != nil {
		return nil, fmt.Errorf("reading what its runs used: %w", err)
	}
	return slices.DeleteFunc(out, func(f idleFile) bool {
		return tracked[norm.NFC.String(f.rel)] || used[fileWord(path.Base(f.rel))]
	}), nil
}

func (s *vaultService) lastChange(fi fs.FileInfo) time.Time {
	if s.changed != nil {
		return s.changed(fi)
	}
	return platform.LastChange(fi)
}

// namedFiles are the names of files of idleKinds (as fileWord has them)
// that the tool calls in the transcripts below dirs name, of the sessions
// that went on since then. The file system's access times do not say who
// read a file: macOS does not keep them, and Docker does not pass them on.
func namedFiles(ctx context.Context, since time.Time, dirs ...string) (map[string]bool, error) {
	used := map[string]bool{}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !d.Type().IsRegular() || path.Ext(d.Name()) != ".jsonl" {
				return nil
			}
			if fi, err := d.Info(); err != nil || fi.ModTime().Before(since) {
				return nil
			}
			return namedIn(p, used)
		})
		if err != nil {
			return nil, err
		}
	}
	return used, nil
}

// Claude Code's and Codex's lines that hold a tool call, and not only what
// one answered: a listing of a folder uses none of its files.
var toolCallMarks = [][]byte{[]byte(`"type":"tool_use"`), []byte(`"type":"function_call"`), []byte(`"type":"custom_tool_call"`), []byte(`"type":"local_shell_call"`)}

func namedIn(file string, used map[string]bool) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if slices.ContainsFunc(toolCallMarks, func(m []byte) bool { return bytes.Contains(line, m) }) {
			var v any
			if json.Unmarshal(line, &v) == nil {
				namesInCalls(v, false, used)
			}
		}
		if err != nil {
			return nil // the end; a line half written has no call to miss
		}
	}
}

// namesInCalls adds the file names in the tool calls of v to used; in says
// that v lies in one.
func namesInCalls(v any, in bool, used map[string]bool) {
	switch v := v.(type) {
	case map[string]any:
		switch v["type"] {
		case "tool_use", "function_call", "custom_tool_call", "local_shell_call":
			in = true
		}
		for _, x := range v {
			namesInCalls(x, in, used)
		}
	case []any:
		for _, x := range v {
			namesInCalls(x, in, used)
		}
	case string:
		if !in {
			return
		}
		// Codex passes a call's arguments as JSON in a string.
		var args any
		if strings.HasPrefix(v, "{") && json.Unmarshal([]byte(v), &args) == nil {
			namesInCalls(args, true, used)
			return
		}
		for w := range strings.FieldsFuncSeq(v, betweenFileWords) {
			if w = strings.TrimRight(w, "."); idleKinds[strings.ToLower(path.Ext(w))] {
				used[fileWord(w)] = true
			}
		}
	}
}

// betweenFileWords splits a command or path into words. A file name with
// spaces falls apart, so it counts as used when its last word is named:
// rather one file too many stays.
func betweenFileWords(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("/\\\"'`=:,;()[]{}<>|&*?", r)
}

// fileWord is the last word of the file name name, in one spelling.
func fileWord(name string) string {
	last := ""
	for w := range strings.FieldsFuncSeq(name, betweenFileWords) {
		last = w
	}
	return strings.ToLower(norm.NFC.String(last))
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
