package selfheal

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// RunbookVersion is the version of runbook.json; a file of a newer one is
// left alone rather than rewritten.
const RunbookVersion = 1

// Entry is one kind of failure and the fix that worked for it.
type Entry struct {
	Signature string    `json:"signature"`
	Source    string    `json:"source"`
	Action    string    `json:"action"` // what fixed it, an Action of a Record
	Fix       string    `json:"fix"`    // in words: what was done
	Successes int       `json:"successes"`
	First     time.Time `json:"first"`
	Last      time.Time `json:"last"`
}

// Suggestion is a change the doctor or repair step proposes to the owner,
// such as a read-only command to allow. It is only ever a note: nothing
// here widens a permission.
type Suggestion struct {
	Time time.Time `json:"time"`
	Kind string    `json:"kind"` // "allowlist"
	Item string    `json:"item"` // e.g. "gh pr view"
	Why  string    `json:"why"`
}

type runbookFile struct {
	Version     int          `json:"version"`
	Entries     []Entry      `json:"entries"`
	Suggestions []Suggestion `json:"suggestions,omitempty"`
}

// Runbook is the growing record of fixes that worked, in
// dir/runbook.json (structured and versioned). The repair step consults it
// first.
type Runbook struct {
	mu   sync.Mutex
	path string
}

// NewRunbook returns the runbook in dir, which it creates when it writes.
func NewRunbook(dir string) *Runbook { return &Runbook{path: filepath.Join(dir, "runbook.json")} }

var (
	hexRe  = regexp.MustCompile(`\b[0-9a-f]{6,}\b`)
	numRe  = regexp.MustCompile(`\d+`)
	pathRe = regexp.MustCompile(`(/[\w.@-]+)+`)
	spRe   = regexp.MustCompile(`\s+`)
)

// Signature is what two failures of one kind share: the source and the
// failure text without its ids, numbers, hashes and paths.
func Signature(source, text string) string {
	t := strings.ToLower(strings.TrimSpace(text))
	t = pathRe.ReplaceAllString(t, "<path>")
	t = hexRe.ReplaceAllString(t, "<id>")
	t = numRe.ReplaceAllString(t, "<n>")
	t = spRe.ReplaceAllString(strings.Trim(t, " ."), " ")
	if len(t) > 160 {
		t = t[:160]
	}
	return source + ": " + t
}

func (r *Runbook) read() (runbookFile, error) {
	var f runbookFile
	data, err := os.ReadFile(r.path)
	if os.IsNotExist(err) {
		return runbookFile{Version: RunbookVersion}, nil
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return f, fmt.Errorf("runbook %s: %w", r.path, err)
	}
	if f.Version > RunbookVersion {
		return f, fmt.Errorf("runbook %s is version %d, newer than this bridge reads (%d)", r.path, f.Version, RunbookVersion)
	}
	return f, nil
}

func (r *Runbook) write(f runbookFile) error {
	f.Version = RunbookVersion
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

// Lookup returns the entry for a failure of source with this text, which
// the repair step tries before anything else.
func (r *Runbook) Lookup(source, text string) (Entry, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := r.read()
	if err != nil {
		return Entry{}, false, err
	}
	sig := Signature(source, text)
	for _, e := range f.Entries {
		if e.Signature == sig {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// Learn records that action (described by fix) repaired a failure of
// source with this text: a new kind of failure gets an entry, a known one
// counts one more success. It reports whether the kind was new.
func (r *Runbook) Learn(source, text, action, fix string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := r.read()
	if err != nil {
		return false, err
	}
	sig := Signature(source, text)
	for i, e := range f.Entries {
		if e.Signature == sig && e.Action == action {
			f.Entries[i].Successes++
			f.Entries[i].Last = now
			return false, r.write(f)
		}
	}
	f.Entries = append(f.Entries, Entry{Signature: sig, Source: source, Action: action, Fix: fix, Successes: 1, First: now, Last: now})
	return true, r.write(f)
}

// Suggest notes a proposal for the owner (once per item); it changes no
// permission. It reports whether it was new.
func (r *Runbook) Suggest(kind, item, why string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := r.read()
	if err != nil {
		return false, err
	}
	for _, s := range f.Suggestions {
		if s.Kind == kind && s.Item == item {
			return false, nil
		}
	}
	f.Suggestions = append(f.Suggestions, Suggestion{Time: now, Kind: kind, Item: item, Why: why})
	return true, r.write(f)
}

// SuggestAllowlist proposes allowing item (a read-only command, say) to
// the owner: a note in the runbook and a record on the dashboard. It
// changes no permission, and is quiet when item was suggested before.
func SuggestAllowlist(rb *Runbook, st *Store, item, why string, now time.Time) error {
	isNew, err := rb.Suggest("allowlist", item, why, now)
	if err != nil || !isNew {
		return err
	}
	return st.Add(Record{Time: now, Key: "suggest:allowlist:" + item, Source: SourceDoctor, Action: "suggest_allowlist", Outcome: OutcomeDryRun,
		Detail: "suggestion for the owner, not applied: allow " + item + " (" + why + ")"})
}
