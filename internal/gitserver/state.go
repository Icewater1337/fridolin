// Package gitserver is the core's side of the git server
// (docs/GITSERVER.md): which repositories there are and which machine holds
// them, who may read and push, the HTTP address git clients use, the
// exchange with the originals on GitHub and GitLab, and the backup copies.
// The repositories themselves are internal/gitrepo's.
package gitserver

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/gitrepo"
)

// CodeOffline is the gitrepo.Error code of a machine that is not there.
const CodeOffline = "offline"

// Where a linked repository's original is.
const (
	GitHub = "github"
	GitLab = "gitlab"
)

// Where a repository's backup copy goes (Repo.Backup).
const (
	BackupEverywhere = "everywhere" // cloud snapshots, core exports and node targets
	BackupMachines   = "machines"   // node targets only
	BackupOff        = "off"
)

// Origin is the project a repository is linked to.
type Origin struct {
	Kind string `json:"kind"`
	// Project is owner/name, on GitLab any number of groups before the
	// name.
	Project string `json:"project"`
	// URL is what git fetches from and pushes to.
	URL string `json:"url"`
}

// Copy is the last backup copy.
type Copy struct {
	// Digest is gitrepo.Info.Digest of what it holds.
	Digest string    `json:"digest"`
	At     time.Time `json:"at"`
	Bytes  int64     `json:"bytes"`
}

// Repo is one repository.
type Repo struct {
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Origin      *Origin `json:"origin,omitempty"`
	// Head is the default branch as last seen, for a repository made
	// again from its copy.
	Head string `json:"head,omitempty"`
	// Keep are patterns of branches that do not go to the original.
	Keep []string `json:"keep,omitempty"`
	// AllowEmails are exceptions from State.Emails.
	AllowEmails []string `json:"allow_emails,omitempty"`
	// SecretsOK turns the check for secrets off.
	SecretsOK bool      `json:"secrets_ok,omitempty"`
	Backup    string    `json:"backup"`
	Created   time.Time `json:"created"`
	Copy      *Copy     `json:"copy,omitempty"`
	// Told are the conflicts the owner has heard of.
	Told []string `json:"told,omitempty"`
}

// Token gives a machine of the owner's access.
type Token struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Hash is the token's SHA-256: it is random, so nothing slower is
	// needed to keep it from being guessed.
	Hash string `json:"hash"`
	// Repos it opens; none is all.
	Repos    []string  `json:"repos,omitempty"`
	Write    bool      `json:"write,omitempty"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used,omitzero"`
}

// State is git/server.json.
type State struct {
	Enabled bool `json:"enabled"`
	// Host is the node that holds the repositories, "" for the core.
	Host string `json:"host,omitempty"`
	// Emails and Words must not reach any original (gitrepo.Checks).
	Emails []string `json:"emails,omitempty"`
	Words  []string `json:"words,omitempty"`
	Repos  []Repo   `json:"repos,omitempty"`
	Tokens []Token  `json:"tokens,omitempty"`
}

func (s *State) repo(name string) *Repo {
	if i := slices.IndexFunc(s.Repos, func(r Repo) bool { return r.Name == name }); i >= 0 {
		return &s.Repos[i]
	}
	return nil
}

// clone is a copy no change of s reaches.
func (s *State) clone() State {
	c := *s
	c.Emails, c.Words, c.Tokens, c.Repos = slices.Clone(s.Emails), slices.Clone(s.Words), slices.Clone(s.Tokens), slices.Clone(s.Repos)
	for i := range c.Repos {
		c.Repos[i] = c.Repos[i].clone()
	}
	return c
}

func (r Repo) clone() Repo {
	r.Keep, r.AllowEmails, r.Told = slices.Clone(r.Keep), slices.Clone(r.AllowEmails), slices.Clone(r.Told)
	if r.Origin != nil {
		o := *r.Origin
		r.Origin = &o
	}
	if r.Copy != nil {
		c := *r.Copy
		r.Copy = &c
	}
	return r
}

const stateFile = "server.json"

// load reads the state; a missing file is a server that was never on.
func (s *Service) load() error {
	data, err := os.ReadFile(filepath.Join(s.o.Dir, stateFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &s.state)
}

// change changes the state with f and writes it, or leaves it as it was.
func (s *Service) change(f func(st *State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return apperr.Wrap(apperr.Unavailable, s.broken)
	}
	next := s.state.clone()
	if err := f(&next); err != nil {
		return err
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.o.Dir, 0o700); err != nil {
		return err
	}
	if err := fsx.WriteFileAtomic(filepath.Join(s.o.Dir, stateFile), append(data, '\n'), 0o600, false); err != nil {
		return err
	}
	s.state = next
	return nil
}

// State is what the server has now.
func (s *Service) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.clone()
}

func invalid(format string, args ...any) error {
	return apperr.New(apperr.Invalid, fmt.Sprintf(format, args...))
}

var (
	projectRe  = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$`)
	notNameRe  = regexp.MustCompile(`[^a-z0-9._-]+`)
	lineRe     = regexp.MustCompile(`[\r\n\x00]`)
	maxRepos   = 500
	maxTokens  = 100
	maxEntries = 100
)

// NameFor is the name a project gets here when nobody says one.
func NameFor(project string) string {
	name := strings.ToLower(project[strings.LastIndexByte(project, '/')+1:])
	name = strings.Trim(notNameRe.ReplaceAllString(strings.TrimSuffix(name, ".git"), "-"), "-._")
	return name[:min(len(name), 64)]
}

// Check reports what is wrong with the repository's settings.
func (r Repo) Check() error {
	if err := gitrepo.CheckName(r.Name); err != nil {
		return invalid("%v", err)
	}
	if len(r.Description) > 300 || lineRe.MatchString(r.Description) {
		return invalid("the description must be one line of at most 300 characters")
	}
	if !slices.Contains([]string{BackupEverywhere, BackupMachines, BackupOff}, r.Backup) {
		return invalid("backup must be %s, %s or %s", BackupEverywhere, BackupMachines, BackupOff)
	}
	if len(r.Keep) > maxEntries || len(r.AllowEmails) > maxEntries {
		return invalid("at most %d entries in a list", maxEntries)
	}
	for _, e := range r.AllowEmails {
		if err := gitrepo.CheckEmailPattern(e); err != nil {
			return invalid("%v", err)
		}
	}
	if o := r.Origin; o != nil {
		if o.Kind != GitHub && o.Kind != GitLab {
			return invalid("an original is on %s or %s", GitHub, GitLab)
		}
		if !projectRe.MatchString(o.Project) {
			return invalid("%q is not a project (like you/project)", o.Project)
		}
		if err := gitrepo.CheckUpstreamURL(o.URL); err != nil {
			return invalid("%v", err)
		}
	}
	if err := (gitrepo.Spec{Name: r.Name, Keep: r.Keep}).Check(false); err != nil {
		return invalid("%v", err)
	}
	return nil
}

// tokenPrefix begins every token, so that one is known when it turns up
// where it should not.
const tokenPrefix = "fgit_"

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// AddToken makes a token and returns it; only its hash is kept.
func (s *Service) AddToken(name string, repos []string, write bool) (string, Token, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 || lineRe.MatchString(name) {
		return "", Token{}, invalid("give the token a name of at most 80 characters: the machine it is for")
	}
	token := tokenPrefix + strings.ToLower(rand.Text()+rand.Text())
	t := Token{ID: strings.ToLower(rand.Text()[:10]), Name: name, Hash: tokenHash(token), Write: write, Created: s.o.Now().UTC().Truncate(time.Second)}
	err := s.change(func(st *State) error {
		if len(st.Tokens) >= maxTokens {
			return invalid("there are %d tokens already: remove one first", len(st.Tokens))
		}
		for _, r := range repos {
			if st.repo(r) == nil {
				return invalid("there is no repository %s", r)
			}
			if !slices.Contains(t.Repos, r) {
				t.Repos = append(t.Repos, r)
			}
		}
		st.Tokens = append(st.Tokens, t)
		return nil
	})
	return token, t, err
}

// RemoveToken makes a token worthless.
func (s *Service) RemoveToken(id string) error {
	return s.change(func(st *State) error {
		n := len(st.Tokens)
		st.Tokens = slices.DeleteFunc(st.Tokens, func(t Token) bool { return t.ID == id })
		if len(st.Tokens) == n {
			return apperr.New(apperr.NotFound, "there is no such token")
		}
		return nil
	})
}

// SetEnabled turns the server on or off.
func (s *Service) SetEnabled(on bool) error {
	if err := s.change(func(st *State) error { st.Enabled = on; return nil }); err != nil {
		return err
	}
	s.wake()
	return nil
}

// SetChecks sets what must not reach any original.
func (s *Service) SetChecks(emails, words []string) error {
	clean := func(in []string) []string {
		var out []string
		for _, e := range in {
			if e = strings.TrimSpace(e); e != "" && !slices.Contains(out, e) {
				out = append(out, e)
			}
		}
		return out
	}
	emails, words = clean(emails), clean(words)
	if len(emails) > maxEntries || len(words) > maxEntries {
		return invalid("at most %d entries in a list", maxEntries)
	}
	for _, e := range emails {
		if err := gitrepo.CheckEmailPattern(e); err != nil {
			return invalid("%v", err)
		}
	}
	for _, w := range words {
		if len(w) < 3 || len(w) > 200 || lineRe.MatchString(w) {
			return invalid("%q: a word has 3 to 200 characters on one line", w)
		}
	}
	return s.change(func(st *State) error { st.Emails, st.Words = emails, words; return nil })
}
