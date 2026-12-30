package gitrepo

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/Icewater1337/fridolin/internal/audit"
)

// Checks are what must not reach the original.
type Checks struct {
	// Emails are patterns (*@example.com) of addresses that no commit may
	// carry, AllowEmails exceptions from them.
	Emails      []string `json:"emails,omitempty"`
	AllowEmails []string `json:"allow_emails,omitempty"`
	// Words must not be in a commit message, a file's name or an added
	// line; upper and lower case are the same.
	Words []string `json:"words,omitempty"`
	// Secrets looks for what reads like a key or a token in messages and
	// added lines.
	Secrets bool `json:"secrets,omitempty"`
}

// tip is a commit or tag about to go to the original, as ref.
type tip struct{ ref, oid string }

// maxFindings is how many findings a refusal names.
const maxFindings = 5

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+'-]+@[A-Za-z0-9.-]+[A-Za-z0-9]`)

// CheckEmailPattern reports what is wrong with a pattern for addresses.
func CheckEmailPattern(p string) error {
	if _, err := path.Match(p, "x"); err != nil || !strings.Contains(p, "@") || strings.ContainsAny(p, " \t\r\n<>") || len(p) > 200 {
		return fmt.Errorf("%q is not a pattern for email addresses (like *@example.com)", p)
	}
	return nil
}

// refusedEmail reports whether addr must not appear.
func (c Checks) refusedEmail(addr string) bool {
	match := func(p string) bool {
		ok, err := path.Match(strings.ToLower(strings.ReplaceAll(p, "/", "_")), strings.ToLower(strings.ReplaceAll(addr, "/", "_")))
		return ok && err == nil
	}
	return slices.ContainsFunc(c.Emails, match) && !slices.ContainsFunc(c.AllowEmails, match)
}

// word is the first of the words in s, "" for none.
func (c Checks) word(s string) string {
	if len(c.Words) == 0 {
		return ""
	}
	low := strings.ToLower(s)
	for _, w := range c.Words {
		if w != "" && strings.Contains(low, strings.ToLower(w)) {
			return w
		}
	}
	return ""
}

// message is what is wrong with a commit's or tag's message, "" for
// nothing. It names a rule, never the text that broke it.
func (c Checks) message(msg string) string {
	for _, a := range emailRe.FindAllString(msg, -1) {
		if c.refusedEmail(a) {
			return "its message names " + a + ", which must not leave this server"
		}
	}
	if w := c.word(msg); w != "" {
		return fmt.Sprintf("its message has the word %q", w)
	}
	if c.Secrets {
		if kind := audit.SecretIn(msg); kind != "" {
			return "its message has what looks like a secret (" + kind + ")"
		}
	}
	return ""
}

// line is what is wrong with an added line.
func (c Checks) line(s string) string {
	if w := c.word(s); w != "" {
		return fmt.Sprintf("has the word %q", w)
	}
	if c.Secrets {
		if kind := audit.SecretIn(s); kind != "" {
			return "has what looks like a secret (" + kind + ")"
		}
	}
	return ""
}

// findings collects what is wrong.
type findings struct {
	list []string
	seen map[string]bool
	more int
}

func (f *findings) add(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if f.seen[s] {
		return
	}
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	f.seen[s] = true
	if len(f.list) < maxFindings {
		f.list = append(f.list, s)
	} else {
		f.more++
	}
}

func (f *findings) err() error {
	if len(f.list) == 0 {
		return nil
	}
	s := "This must not go to the original:\n  " + strings.Join(f.list, "\n  ")
	if f.more > 0 {
		s += fmt.Sprintf("\n  and %d more", f.more)
	}
	return errors.New(s)
}

// check looks at every commit and tag the original does not have yet and
// would get with tips. env is where new objects are (a push's quarantine).
func (e *Engine) check(ctx context.Context, s Spec, env []string, tips []tip) error {
	if len(tips) == 0 {
		return nil
	}
	dir, err := e.dir(s.Name)
	if err != nil {
		return err
	}
	c := s.Checks
	var f findings
	var starts strings.Builder
	for _, t := range tips {
		commit, err := e.checkTag(ctx, dir, env, c, t, &f)
		if err != nil {
			return err
		}
		starts.WriteString(commit + "\n")
	}
	// What the commits say of themselves. A message has no NUL.
	new := []string{"--stdin", "--not", "--glob=" + s.Upstream.seen("refs/*")}
	out, err := e.runIn(ctx, dir, env, starts.String(), append([]string{"log", "--no-patch", "--no-notes", "--no-show-signature", "-z", "--format=%H%x01%ae%x01%ce%x01%B"}, new...)...)
	if err != nil {
		return err
	}
	any := false
	for rec := range strings.SplitSeq(out, "\x00") {
		p := strings.SplitN(rec, "\x01", 4)
		if len(p) != 4 {
			continue
		}
		any = true
		for i, who := range []string{"author", "committer"} {
			if c.refusedEmail(p[i+1]) {
				f.add("commit %s: its %s is %s", short(p[0]), who, p[i+1])
			}
		}
		if bad := c.message(p[3]); bad != "" {
			f.add("commit %s: %s", short(p[0]), bad)
		}
	}
	if any && (c.Secrets || len(c.Words) > 0) {
		if err := e.checkPatches(ctx, dir, env, starts.String(), new, c, &f); err != nil {
			return err
		}
	}
	return f.err()
}

// checkTag looks at the tag objects t names, if any, and returns the
// commit behind them.
func (e *Engine) checkTag(ctx context.Context, dir string, env []string, c Checks, t tip, f *findings) (string, error) {
	oid := t.oid
	for range 8 {
		typ, err := e.run(ctx, dir, env, "cat-file", "-t", oid)
		if err != nil {
			return "", err
		}
		switch strings.TrimSpace(typ) {
		case "commit":
			return oid, nil
		case "tag":
		default:
			return "", fmt.Errorf("%s names no commit: only commits go to the original", shortRef(t.ref))
		}
		body, err := e.run(ctx, dir, env, "cat-file", "tag", oid)
		if err != nil {
			return "", err
		}
		header, msg, _ := strings.Cut(body, "\n\n")
		for line := range strings.Lines(header) {
			if v, ok := strings.CutPrefix(line, "object "); ok {
				oid = strings.TrimSpace(v)
			}
			if v, ok := strings.CutPrefix(line, "tagger "); ok {
				if _, v, ok = strings.Cut(v, "<"); ok {
					if v, _, _ = strings.Cut(v, ">"); c.refusedEmail(v) {
						f.add("%s: its tagger is %s", shortRef(t.ref), v)
					}
				}
			}
		}
		if bad := c.message(msg); bad != "" {
			f.add("%s: %s", shortRef(t.ref), bad)
		}
	}
	return "", fmt.Errorf("%s is a tag of a tag of a tag: too deep", shortRef(t.ref))
}

// checkPatches looks at the lines the new commits add.
func (e *Engine) checkPatches(ctx context.Context, dir string, env []string, starts string, new []string, c Checks, f *findings) error {
	// A merge shows only what it changed itself (--cc): the rest is in the
	// commits it merges, which are either new too or there already.
	cmd := e.command(ctx, dir, env, append([]string{"log", "--format=commit %H", "--patch", "--cc", "--root", "--unified=0", "--no-notes", "--no-show-signature",
		"--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--src-prefix=a/", "--dst-prefix=b/"}, new...)...)
	var stderr tail
	cmd.Stdin, cmd.Stderr = strings.NewReader(starts), &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	rerr := scanPatches(stdout, c, f)
	if rerr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git log: %w: %s", err, oneLine(string(stderr.b)))
	}
	return rerr
}

// linePiece is how much of a line scanPatches looks at in one go; pieces
// of a longer one overlap by lineOverlap.
const (
	linePiece   = 256 << 10
	lineOverlap = 512
)

// scanPatches reads what git log --patch --cc writes. In it only the
// format's own line begins with "commit ", and only a header has text at
// its beginning: every line of a file has its columns of + and - first,
// one per parent.
func scanPatches(r io.Reader, c Checks, f *findings) error {
	br := bufio.NewReaderSize(r, linePiece)
	commit, file := "", ""
	columns := 0 // of the hunk, 0 outside of one
	for {
		piece, prefix, err := br.ReadLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		line := string(piece)
		added := false
		switch {
		case strings.HasPrefix(line, "commit "):
			commit, file, columns = strings.TrimPrefix(line, "commit "), "", 0
		case strings.HasPrefix(line, "diff "):
			file, columns = "", 0
			if _, name, ok := strings.Cut(line, " b/"); ok {
				file = name
			} else if _, name, ok := strings.Cut(line, "--cc "); ok {
				file = name
			}
			if w := c.word(file); w != "" {
				f.add("commit %s: the name of %s has the word %q", short(commit), file, w)
			}
		case strings.HasPrefix(line, "@@"):
			columns = len(line) - len(strings.TrimLeft(line, "@")) - 1
		case columns > 0 && len(line) >= columns:
			added = strings.Contains(line[:columns], "+")
			line = line[columns:]
		}
		for {
			if added {
				if bad := c.line(line); bad != "" {
					f.add("commit %s: %s %s", short(commit), file, bad)
				}
			}
			if !prefix {
				break
			}
			rest := line[max(0, len(line)-lineOverlap):]
			if piece, prefix, err = br.ReadLine(); err != nil {
				return err
			}
			line = rest + string(piece)
		}
	}
}
