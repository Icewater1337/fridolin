// Package usedfiles tells from Claude Code's and Codex's session
// transcripts, and from scripts, which documents, pictures, recordings and
// archives somebody still uses (docs/DISK.md, "Moving files to the cloud"):
// by the file's name, in a tool call or the text. The core reads what the
// brains' runs used with it, and the node agent what its owner's own
// sessions did.
package usedfiles

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// kinds are the extensions of the files it looks for: what people look at
// now and then, and no program needs to run.
var kinds = func() map[string]bool {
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

// Kind reports whether name is that of a file it looks for: a document, a
// picture, a recording, a video or an archive.
func Kind(name string) bool { return kinds[strings.ToLower(path.Ext(name))] }

// InOwnerSessions is InSessions for the own Claude Code and Codex of the
// person whose home folder home is. It fails where nobody used either:
// then nothing can be said about which files they use.
func InOwnerSessions(ctx context.Context, since time.Time, home string, getenv func(string) string) (map[string]bool, error) {
	var dirs []string
	for _, dir := range []string{
		filepath.Join(cmp.Or(getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude")), "projects"),
		filepath.Join(cmp.Or(getenv("CODEX_HOME"), filepath.Join(home, ".codex")), "sessions"),
	} {
		if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// One may lie elsewhere, behind a link, which the walk would not
		// follow.
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, dir)
	}
	if len(dirs) == 0 {
		return nil, errors.New("neither ~/.claude/projects nor ~/.codex/sessions is there")
	}
	return InSessions(ctx, since, dirs...)
}

// InSessions are the names of files of those kinds, as Word has them, that
// the tool calls in the transcripts below dirs name, of the sessions that
// went on since then. The file system's access times do not say who read a
// file: macOS does not keep them, and Docker does not pass them on.
func InSessions(ctx context.Context, since time.Time, dirs ...string) (map[string]bool, error) {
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
		if errors.Is(err, io.EOF) {
			return nil // a line half written has no call to miss
		}
		if err != nil {
			return err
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
		namesInWords(v, used)
	}
}

func namesInWords(text string, used map[string]bool) {
	for w := range strings.FieldsFuncSeq(text, betweenFileWords) {
		if w = strings.TrimRight(w, "."); Kind(w) {
			used[Word(w)] = true
		}
	}
}

// InText adds the file names in the script or text at p to used. Of a
// very long one, which nobody wrote by hand, it reads the start.
func InText(p string, used map[string]bool) error {
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4<<20))
	namesInWords(string(data), used)
	return err
}

// betweenFileWords splits a command or path into words. A file name with
// spaces falls apart, so it counts as used when its last word is named:
// rather one file too many stays.
func betweenFileWords(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("/\\\"'`=:,;()[]{}<>|&*?", r)
}

// Word is the last word of the file name name, in one spelling.
func Word(name string) string {
	last := ""
	for w := range strings.FieldsFuncSeq(name, betweenFileWords) {
		last = w
	}
	return strings.ToLower(norm.NFC.String(last))
}
