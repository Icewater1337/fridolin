// Package people keeps the facts a brain writes about people
// (memories/people/<name>.md) with who said each, and holds them to a
// trust order: the owner, in their direct chat, over the person the fact
// is about, over anyone else, over the brain's own guess. A fact from a
// less trusted source never overwrites or removes one from a more trusted
// source; when the two disagree, both stay and the newer is marked as a
// conflict for the owner to settle (docs/BRAINS.md, "Facts about people").
//
// A fact is a line of the file that ends in its tag:
//
//	<!-- person: 15551234567 -->
//	# Alex
//	- birthday: 3 May <!-- fact: source=owner; by=15550000000; on=2026-12-13 -->
//	- birthday: 4 May <!-- fact: source=other; by=15559876543; on=2026-12-14; conflict -->
//
// The person line pins the file to one WhatsApp ID, whatever name the
// identity map gives it. A line written before tags existed has none: it
// counts as the owner's (legacy), so that what a brain knew before cannot
// be overwritten by a group member now.
package people

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Source is who said a fact.
type Source string

// The sources, most trusted first.
const (
	Owner    Source = "owner"    // the brain's owner, in their direct chat
	Self     Source = "self"     // the person the fact is about, in their own messages
	Other    Source = "other"    // someone else, in a group or an errand
	Inferred Source = "inferred" // the brain's own guess
)

// Rank orders the sources: the higher, the more trusted. A source the
// package does not know ranks lowest, as a guess: only a tag written since
// tags exist can carry one, never a legacy line.
func (s Source) Rank() int {
	switch s {
	case Owner:
		return 3
	case Self:
		return 2
	case Other:
		return 1
	case Inferred:
		return 0
	}
	return 0
}

// legacyRank is the rank of a line without a tag.
const legacyRank = 3

// Tag is who said a fact, and when.
type Tag struct {
	Source Source
	// By is the WhatsApp ID (chat.IdentityKey) of who said it, "" when no
	// person did (a guess, a schedule).
	By string
	// On is the day it was written, YYYY-MM-DD.
	On string
	// Conflict marks a fact that disagrees with a more trusted one, for
	// the owner to settle.
	Conflict bool
}

func (t Tag) String() string {
	s := "<!-- fact: source=" + string(t.Source)
	if t.By != "" {
		s += "; by=" + t.By
	}
	if t.On != "" {
		s += "; on=" + t.On
	}
	if t.Conflict {
		s += "; conflict"
	}
	return s + " -->"
}

var (
	tagRE    = regexp.MustCompile(`\s*<!--\s*fact:([^>]*)-->\s*$`)
	keyRE    = regexp.MustCompile(`^\s*[-*]\s+([^:<>\n]{1,60}?)\s*:\s+(.*?)\s*$`)
	personRE = regexp.MustCompile(`^\s*<!--\s*person:\s*([^\s>]+)\s*-->\s*$`)
)

func parseTag(s string) Tag {
	var t Tag
	for _, part := range strings.Split(s, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch strings.TrimSpace(k) {
		case "source":
			t.Source = Source(strings.TrimSpace(v))
		case "by":
			t.By = strings.TrimSpace(v)
		case "on":
			t.On = strings.TrimSpace(v)
		case "conflict":
			t.Conflict = true
		}
	}
	return t
}

// line is one line of a people file, as the trust order reads it.
type line struct {
	text string
	// content is false for what is no fact: a blank line, a heading, a
	// comment of its own (the person line, a notes comment).
	content bool
	body    string // the line without its tag
	key     string // the fact's key, lower case, "" for a line without one
	value   string
	tag     *Tag // nil for a legacy line
}

func (l line) rank() int {
	if l.tag == nil {
		return legacyRank
	}
	return l.tag.Source.Rank()
}

func parseLine(s string) line {
	l := line{text: s}
	t := strings.TrimSpace(s)
	if t == "" || strings.HasPrefix(t, "#") || (strings.HasPrefix(t, "<!--") && strings.HasSuffix(t, "-->") && !tagRE.MatchString(t)) {
		return l
	}
	l.content, l.body = true, s
	if m := tagRE.FindStringSubmatchIndex(s); m != nil {
		tag := parseTag(s[m[2]:m[3]])
		l.tag, l.body = &tag, s[:m[0]]
	}
	if m := keyRE.FindStringSubmatch(l.body); m != nil {
		l.key, l.value = strings.ToLower(m[1]), m[2]
	}
	return l
}

func parse(data []byte) []line {
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil
	}
	parts := strings.Split(text, "\n")
	lines := make([]line, len(parts))
	for i, p := range parts {
		lines[i] = parseLine(p)
	}
	return lines
}

func join(lines []line) []byte {
	if len(lines) == 0 {
		return nil
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.text)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// withTag is l with tag t in place of its own.
func withTag(l line, t Tag) line {
	l.tag = &t
	l.text = strings.TrimRight(l.body, " \t") + " " + t.String()
	return l
}

// Person is the WhatsApp ID the file is pinned to, "" for a file without
// a person line.
func Person(data []byte) string {
	for _, l := range strings.Split(string(data), "\n") {
		if m := personRE.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

// PersonLine is the line that pins a file to id.
func PersonLine(id string) string { return "<!-- person: " + id + " -->" }

// Fact is one fact to remember about a person.
type Fact struct {
	Key, Value string
	Tag        Tag
}

// Check refuses a fact that would not stay one line with its own tag: a
// key or value that breaks the line or writes a comment of its own, which
// could forge a tag.
func (f Fact) Check() error {
	key, value := strings.TrimSpace(f.Key), strings.TrimSpace(f.Value)
	switch {
	case key == "" || value == "":
		return errors.New("a fact needs a key and a value")
	case len(key) > 60:
		return errors.New("the key is longer than 60 characters")
	case len(value) > 500:
		return errors.New("the value is longer than 500 characters")
	case strings.ContainsAny(key, ":<>\r\n"):
		return errors.New("the key may not hold a colon, < or > or a line break")
	case strings.ContainsAny(value, "\r\n") || strings.Contains(value, "<!--") || strings.Contains(value, "-->"):
		return errors.New("the value may not hold a line break or a comment")
	}
	return nil
}

func (f Fact) line() line {
	return parseLine("- " + strings.TrimSpace(f.Key) + ": " + strings.TrimSpace(f.Value) + " " + f.Tag.String())
}

// Outcome is what Remember did.
type Outcome string

const (
	Added     Outcome = "added"     // a new fact
	Replaced  Outcome = "replaced"  // it took the place of facts no more trusted than it
	Unchanged Outcome = "unchanged" // an as trusted source already said the same
	Conflict  Outcome = "conflict"  // a more trusted source said otherwise: both stay, it is marked
)

// Remember adds f to the people file data (nil for a new file of the
// person id) by the trust order.
func Remember(data []byte, id string, f Fact) ([]byte, Outcome, error) {
	if err := f.Check(); err != nil {
		return nil, "", err
	}
	lines := parse(data)
	if len(lines) == 0 {
		lines = []line{parseLine(PersonLine(id))}
	}
	nl := f.line()
	first, last, top := -1, -1, -1
	for i, l := range lines {
		if !l.content || l.key != nl.key {
			continue
		}
		if first < 0 {
			first = i
		}
		last = i
		top = max(top, l.rank())
		if strings.EqualFold(l.value, nl.value) && l.rank() >= nl.rank() {
			return data, Unchanged, nil
		}
	}
	switch {
	case first < 0:
		return join(append(lines, nl)), Added, nil
	case nl.rank() >= top:
		var out []line
		for i, l := range lines {
			if i == first {
				out = append(out, nl)
			}
			if !l.content || l.key != nl.key {
				out = append(out, l)
			}
		}
		return join(out), Replaced, nil
	default:
		t := f.Tag
		t.Conflict = true
		out := append(append(append([]line{}, lines[:last+1]...), withTag(nl, t)), lines[last+1:]...)
		return join(out), Conflict, nil
	}
}

// Forget removes the facts under key that the source of t may remove,
// those no more trusted than it, and says how many it removed and how many
// it had to keep.
func Forget(data []byte, key string, t Tag) (out []byte, removed, kept int) {
	key = strings.ToLower(strings.TrimSpace(key))
	var lines []line
	for _, l := range parse(data) {
		if l.content && l.key == key && key != "" {
			if l.rank() > t.Source.Rank() {
				kept++
			} else {
				removed++
				continue
			}
		}
		lines = append(lines, l)
	}
	return join(lines), removed, kept
}

// Moved is the start snapshot of a guarded run moved along by a write the
// bridge itself made to the file while the run went on (remember_person,
// for the run or for anyone else): the lines it removed from the file, from
// to to, leave the snapshot and those it added join it, so Guard leaves
// them as the bridge wrote them, tag and all.
func Moved(snapshot, from, to []byte) []byte {
	gone := map[string]int{}
	for _, l := range parse(from) {
		gone[l.text]++
	}
	var added []line
	for _, l := range parse(to) {
		if gone[l.text] > 0 {
			gone[l.text]--
		} else {
			added = append(added, l)
		}
	}
	var out []line
	for _, l := range parse(snapshot) {
		if gone[l.text] > 0 {
			gone[l.text]--
			continue
		}
		out = append(out, l)
	}
	return join(append(out, added...))
}

// Guard reconciles what a run did to a people file directly, with its own
// file tools, by the trust order, given the file before the run and after
// it (nil for none) and the tag of the run's source: the facts it removed
// or changed that a more trusted source said come back, at the end; the
// lines it added or changed carry its tag, not one it wrote itself (a
// line tagged as less trusted than the run keeps that tag), and are
// marked as a conflict where a more trusted fact under their key says
// otherwise. The person line stays the one the file had.
func Guard(before, after []byte, run Tag) []byte {
	old := parse(before)
	left := map[string]int{}
	for _, l := range old {
		if l.content {
			left[l.text]++
		}
	}
	person := Person(before)
	var out []line
	var added []int
	for _, l := range parse(after) {
		// A run may pin a new file, never repin one or pin a legacy one.
		if m := personRE.FindStringSubmatch(l.text); m != nil && len(before) > 0 && m[1] != person {
			continue
		}
		if !l.content {
			out = append(out, l)
			continue
		}
		if left[l.text] > 0 {
			left[l.text]--
			out = append(out, l)
			continue
		}
		if l.tag == nil || l.rank() >= run.Source.Rank() {
			l = withTag(l, run)
		}
		added = append(added, len(out))
		out = append(out, l)
	}
	if person != "" && Person(join(out)) == "" {
		out = append([]line{parseLine(PersonLine(person))}, out...)
		for i := range added {
			added[i]++
		}
	}
	for _, l := range old {
		if l.content && left[l.text] > 0 {
			left[l.text]--
			if l.rank() > run.Source.Rank() {
				out = append(out, l)
			}
		}
	}
	for _, i := range added {
		l := out[i]
		if l.key == "" || l.tag.Conflict {
			continue
		}
		for _, o := range out {
			if o.content && o.key == l.key && o.rank() > l.rank() && !strings.EqualFold(o.value, l.value) {
				t := *l.tag
				t.Conflict = true
				out[i] = withTag(l, t)
				break
			}
		}
	}
	if !slices.ContainsFunc(out, func(l line) bool { return l.content }) {
		return nil
	}
	return join(out)
}

// GuardMap reconciles what a run that does not answer the owner did to the
// identity map: the rows it removed or changed come back, and a row it
// added for an ID the map already had is dropped, so that nobody can give
// their own ID another's name, or another's ID their own. Rows for new IDs
// stay. id is the ID a row is for, "" for a line that is no row.
func GuardMap(before, after []byte, id func(row string) string) []byte {
	old := strings.Split(strings.TrimSuffix(string(before), "\n"), "\n")
	left, known := map[string]int{}, map[string]bool{}
	for _, l := range old {
		left[l]++
		if k := id(l); k != "" {
			known[k] = true
		}
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(string(after), "\n"), "\n") {
		if left[l] > 0 {
			left[l]--
			out = append(out, l)
			continue
		}
		if k := id(l); k != "" && known[k] {
			continue
		}
		out = append(out, l)
	}
	for _, l := range old {
		if left[l] > 0 && strings.TrimSpace(l) != "" {
			left[l]--
			out = append(out, l)
		}
	}
	s := strings.TrimLeft(strings.Join(out, "\n"), "\n")
	if s == "" {
		return nil
	}
	return []byte(s + "\n")
}

// FileName is the name of a person's file in memories/people for the
// name the identity map gives them: lower case, letters, digits and
// dashes; "" when nothing of the name is left.
func FileName(name string) string {
	var rs []rune
	for _, r := range strings.ToLower(name) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			rs = append(rs, r)
		case len(rs) > 0 && rs[len(rs)-1] != '-':
			rs = append(rs, '-')
		}
	}
	s := strings.Trim(string(rs[:min(len(rs), 60)]), "-")
	if s == "" || s == "whatsapp-identity-map" {
		return ""
	}
	return s + ".md"
}
