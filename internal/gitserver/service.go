package gitserver

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/gitrepo"
)

// Options are what the service needs of the rest of the bridge.
type Options struct {
	// Dir is git/ in the data dir; MachineCopies holds the copies that
	// never go to the cloud (core/git-copies).
	Dir, MachineCopies string
	// Address is where git clients find the server, with a slash at the
	// end ("https://core.example.ts.net/git/"), "" while it has none.
	Address func() string
	// Key makes the instances' tokens; a new one makes the old ones
	// worthless.
	Key []byte
	// Local makes the core's own host, once it is needed.
	Local func() (Host, error)
	// Node is the host on a node, Online whether it is connected, and
	// NodeName what people call it.
	Node     func(id string) Host
	Online   func(id string) bool
	NodeName func(id string) string
	// Hosts are the nodes that could hold the repositories, and
	// MachineTarget whether a node keeps backups of the data folder.
	Hosts         func() []HostChoice
	MachineTarget func() bool
	// Approve lets a node hold the repositories, or no longer.
	Approve func(id string, on bool) error
	// SignIn is the user and token for an original.
	SignIn func(ctx context.Context, o Origin) (user, token string, err error)
	// InstanceRepos are the repositories a FrIDE instance works on, as
	// its settings name them; false for one that is not there.
	InstanceRepos func(id string) ([]string, bool)
	// Locked reports whether the bridge is in lockdown: then only reading
	// goes ahead, and the originals are left alone.
	Locked func() bool
	// Pushed hears of every push, after it.
	Pushed func(Push)
	// Tell tells the owner of something that needs them.
	Tell func(News)
	Logf func(format string, args ...any)
	Now  func() time.Time
}

// News is something about a linked repository that needs its owner: Branch
// changed on both sides, or the exchange with its original keeps failing.
type News struct {
	Repo, Branch, Failing string
}

// Push is one push, for the audit log.
type Push struct {
	Repo, Who string
	Updates   []gitrepo.Update
}

// How often the server looks at the originals, and makes copies.
const (
	syncEvery     = 5 * time.Minute
	copyEvery     = 10 * time.Minute
	maintainEvery = 24 * time.Hour
)

// failuresToTell is how often an exchange fails before the owner hears.
const failuresToTell = 3

// Service is the git server.
type Service struct {
	o Options

	mu    sync.Mutex
	state State
	// broken is why the state could not be read.
	broken error
	local  Host
	nodes  map[string]Host
	live   map[string]*live
	infos  map[string]gitrepo.Info
	// infoErr says why infos is not up to date, "" when it is.
	infoErr string
	mv      *Moving
	moveEnd string

	// moving is held while the repositories go to another machine, and
	// read-held by whatever changes one.
	moving sync.RWMutex
	copies sync.Mutex // one round of copies at a time
	woken  chan struct{}
	wg     sync.WaitGroup
	ctx    context.Context
}

// live is what the service knows of a repository while it runs.
type live struct {
	busy     string // what is going on with it
	last     *gitrepo.SyncResult
	err      string
	failures int
	missing  string // why it is not on its host
	copyErr  string
}

// New is the service, with the state in o.Dir. A state that cannot be read
// is not a reason for the bridge to stay down: the server is off, says why
// and leaves the file alone.
func New(o Options) *Service {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Locked == nil {
		o.Locked = func() bool { return false }
	}
	s := &Service{o: o, nodes: map[string]Host{}, live: map[string]*live{}, infos: map[string]gitrepo.Info{}, woken: make(chan struct{}, 1), ctx: context.Background()}
	if err := s.load(); err != nil {
		s.broken = fmt.Errorf("the git server is off: its %s cannot be read: %w", stateFile, err)
		s.state = State{}
		o.Logf("%v", s.broken)
	}
	return s
}

func (s *Service) wake() {
	select {
	case s.woken <- struct{}{}:
	default:
	}
}

// Start keeps the server going until ctx ends.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	var synced, copied, maintained time.Time
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	defer s.wg.Wait()
	for {
		now := s.o.Now()
		due := func(last *time.Time, every time.Duration) bool {
			if !last.IsZero() && now.Sub(*last) < every {
				return false
			}
			*last = now
			return true
		}
		if s.State().Enabled {
			if due(&synced, syncEvery) {
				s.round(ctx)
			}
			if due(&copied, copyEvery) {
				s.CopyAll(ctx)
			}
		}
		if due(&maintained, maintainEvery) {
			if err := s.maintain(ctx); err != nil {
				s.o.Logf("git server: upkeep: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.woken:
			synced = time.Time{}
		case <-t.C:
		}
	}
}

// host is the machine that holds the repositories.
func (s *Service) host() (Host, error) { return s.hostOf(s.State().Host) }

func (s *Service) hostOf(id string) (Host, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" {
		if s.local == nil {
			h, err := s.o.Local()
			if err != nil {
				return nil, err
			}
			s.local = h
		}
		return s.local, nil
	}
	if s.nodes[id] == nil {
		s.nodes[id] = s.o.Node(id)
	}
	if !s.o.Online(id) {
		return nil, &gitrepo.Error{Code: CodeOffline, Msg: s.hostName(id) + ", which holds the repositories, is offline"}
	}
	return s.nodes[id], nil
}

func (s *Service) hostName(id string) string {
	if id == "" {
		return "the core"
	}
	return s.o.NodeName(id)
}

// noSignIn begins what an exchange without a sign-in for the original says.
const noSignIn = "no sign-in: "

// spec is what the host has to know of r. A sign-in that cannot be had is
// an original that does not answer.
func (s *Service) spec(ctx context.Context, st State, r Repo) gitrepo.Spec {
	sp := gitrepo.Spec{Name: r.Name, DefaultBranch: r.Head, Keep: r.Keep}
	if r.Origin == nil {
		return sp
	}
	sp.Checks = gitrepo.Checks{Emails: st.Emails, AllowEmails: r.AllowEmails, Words: st.Words, Secrets: !r.SecretsOK}
	sp.Upstream = &gitrepo.Upstream{URL: r.Origin.URL}
	if s.o.Locked() {
		// A fetch looks at the original, and may send what waits.
		sp.Upstream.Down = errLocked.Error()
		return sp
	}
	user, token, err := s.o.SignIn(ctx, *r.Origin)
	if err != nil {
		sp.Upstream.Down = noSignIn + err.Error()
		return sp
	}
	sp.Upstream.User, sp.Upstream.Token = user, token
	return sp
}

// find is a repository with the state it is in.
func (s *Service) find(name string) (State, Repo, error) {
	st := s.State()
	r := st.repo(name)
	if r == nil {
		return st, Repo{}, apperr.New(apperr.NotFound, "there is no repository "+name)
	}
	return st, *r, nil
}

// do runs op on repository name, wherever it is.
func (s *Service) do(ctx context.Context, name string, op gitrepo.Op) (gitrepo.Result, error) {
	st, r, err := s.find(name)
	if err != nil {
		return gitrepo.Result{}, err
	}
	h, err := s.host()
	if err != nil {
		return gitrepo.Result{}, err
	}
	op.Spec = s.spec(ctx, st, r)
	return h.Do(ctx, op, nil, nil)
}

func (s *Service) liveOf(name string) *live {
	l := s.live[name]
	if l == nil {
		l = &live{}
		s.live[name] = l
	}
	return l
}

// noteBusy notes what is going on with a repository, and returns what ends it.
func (s *Service) noteBusy(name, what string) func() {
	s.mu.Lock()
	s.liveOf(name).busy = what
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.liveOf(name).busy = ""
		s.mu.Unlock()
	}
}

// write lets f change repositories unless they are being moved.
func (s *Service) write(f func() error) error {
	if !s.moving.TryRLock() {
		return errMoving
	}
	defer s.moving.RUnlock()
	return f()
}

var errLocked = apperr.New(apperr.Forbidden, "the bridge is in lockdown: nothing is pushed, exchanged or moved until it is unlocked in the dashboard or with !unlock")

var errMoving = apperr.New(apperr.Conflict, "the repositories are being moved to another machine: try again in a while")

// AddRepo makes r, empty or, when it is linked, with what its original
// has, which is fetched in the background.
func (s *Service) AddRepo(ctx context.Context, r Repo) error {
	r.Created, r.Copy, r.Told = s.o.Now().UTC().Truncate(time.Second), nil, nil
	if r.Origin != nil && r.Name == "" {
		r.Name = NameFor(r.Origin.Project)
	}
	if r.Backup == "" {
		r.Backup = BackupEverywhere
		if r.Origin != nil && r.Origin.Kind == GitLab {
			r.Backup = BackupMachines
		}
	}
	if err := r.Check(); err != nil {
		return err
	}
	if err := gitrepo.CheckNewName(r.Name); err != nil {
		return invalid("%v", err)
	}
	return s.write(func() error {
		h, err := s.host()
		if err != nil {
			return hostError(err)
		}
		// Into the list first: two that ask for one name do not both get it.
		if err := s.change(func(st *State) error {
			if st.repo(r.Name) != nil {
				return apperr.New(apperr.Conflict, "there is a repository "+r.Name+" already")
			}
			if len(st.Repos) >= maxRepos {
				return invalid("there are %d repositories already", len(st.Repos))
			}
			st.Repos = append(st.Repos, r)
			slices.SortFunc(st.Repos, func(a, b Repo) int { return strings.Compare(a.Name, b.Name) })
			return nil
		}); err != nil {
			return err
		}
		// One that is on the machine though no list has it is left over
		// from a try whose answer got lost.
		if _, err := h.Do(ctx, gitrepo.Op{Kind: gitrepo.OpCreate, Replace: true, Spec: gitrepo.Spec{Name: r.Name, DefaultBranch: r.Head}}, nil, nil); err != nil {
			return errors.Join(hostError(err), s.change(func(st *State) error {
				st.Repos = slices.DeleteFunc(st.Repos, func(x Repo) bool { return x.Name == r.Name })
				return nil
			}))
		}
		s.background(r.Name)
		return nil
	})
}

// background exchanges name with its original and looks at it, without
// anyone waiting.
func (s *Service) background(name string) {
	s.mu.Lock()
	ctx := s.ctx
	s.mu.Unlock()
	s.wg.Go(func() {
		if _, r, err := s.find(name); err == nil && r.Origin != nil {
			_ = s.Sync(ctx, name)
		}
		s.look(ctx)
	})
}

// UpdateRepo changes a repository's settings with f; its name stays.
func (s *Service) UpdateRepo(name string, f func(r *Repo)) error {
	relinked := false
	err := s.change(func(st *State) error {
		r := st.repo(name)
		if r == nil {
			return apperr.New(apperr.NotFound, "there is no repository "+name)
		}
		was := r.clone()
		f(r)
		r.Name = name
		if err := r.Check(); err != nil {
			return err
		}
		if (r.Origin == nil) != (was.Origin == nil) || r.Origin != nil && r.Origin.URL != was.Origin.URL {
			relinked, r.Told = true, nil
		}
		if r.Backup != was.Backup {
			// The copy in the old place must not stay there, whatever
			// happens next: it may be one that must leave the cloud.
			if err := s.dropCopies(name); err != nil {
				return err
			}
			r.Copy = nil
		}
		return nil
	})
	if err != nil {
		return err
	}
	if relinked {
		s.mu.Lock()
		*s.liveOf(name) = live{}
		s.mu.Unlock()
		s.background(name)
	}
	return nil
}

// RemoveRepo takes a repository off the server; its host keeps it in the
// trash for a while. A linked one's original is not touched.
func (s *Service) RemoveRepo(ctx context.Context, name string) error {
	if _, _, err := s.find(name); err != nil {
		return err
	}
	return s.write(func() error {
		h, err := s.host()
		if err != nil {
			return hostError(err)
		}
		if _, err := h.Do(ctx, gitrepo.Op{Kind: gitrepo.OpRemove, Spec: gitrepo.Spec{Name: name}}, nil, nil); err != nil && gitrepo.AsError(err).Code != gitrepo.CodeNotFound {
			return hostError(err)
		}
		s.mu.Lock()
		delete(s.live, name)
		delete(s.infos, name)
		s.mu.Unlock()
		return s.change(func(st *State) error {
			// In here, or a copy under way would be put in their place.
			if err := s.dropCopies(name); err != nil {
				return err
			}
			st.Repos = slices.DeleteFunc(st.Repos, func(r Repo) bool { return r.Name == name })
			// A token for this one alone would open all with an empty list.
			st.Tokens = slices.DeleteFunc(st.Tokens, func(t Token) bool { return slices.Equal(t.Repos, []string{name}) })
			for i := range st.Tokens {
				st.Tokens[i].Repos = slices.DeleteFunc(slices.Clone(st.Tokens[i].Repos), func(r string) bool { return r == name })
			}
			return nil
		})
	})
}

// Sync exchanges a linked repository with its original now.
func (s *Service) Sync(ctx context.Context, name string) error {
	defer s.noteBusy(name, "exchanging with the original")()
	return s.exchange(ctx, name, gitrepo.Op{Kind: gitrepo.OpSync})
}

// SyncSoon exchanges it without anyone waiting.
func (s *Service) SyncSoon(name string) error {
	_, r, err := s.find(name)
	if err != nil {
		return err
	}
	if r.Origin == nil {
		return invalid("%s lives only here: there is nothing to exchange it with", name)
	}
	if s.o.Locked() {
		return errLocked
	}
	s.background(name)
	return nil
}

// Resolve ends the conflict on ref (gitrepo.ResolveTheirs, ResolveBranch).
func (s *Service) Resolve(ctx context.Context, name, ref, how string) error {
	return s.exchange(ctx, name, gitrepo.Op{Kind: gitrepo.OpResolve, Ref: ref, How: how})
}

func (s *Service) exchange(ctx context.Context, name string, op gitrepo.Op) error {
	if s.o.Locked() {
		return errLocked
	}
	return s.write(func() error {
		res, err := s.do(ctx, name, op)
		s.noteSync(name, res.Sync, err)
		return hostError(err)
	})
}

// noteSync keeps where a repository stands with its original, and tells
// the owner what needs them: a branch both sides changed, once, and an
// exchange that keeps failing.
func (s *Service) noteSync(name string, res *gitrepo.SyncResult, err error) {
	var tell []News
	s.mu.Lock()
	l := s.liveOf(name)
	fail := func(why string) {
		l.err = why
		if l.failures++; l.failures == failuresToTell {
			tell = append(tell, News{Repo: name, Failing: why})
		}
	}
	if err != nil {
		if code := gitrepo.AsError(err).Code; code != CodeOffline && code != gitrepo.CodeNotFound && !errors.Is(err, context.Canceled) {
			fail(err.Error())
		}
	} else if res != nil {
		l.last, l.missing = res, ""
		if strings.HasPrefix(res.Unreachable, noSignIn) {
			// Not a matter of waiting until the original is back.
			fail(res.Unreachable)
		} else {
			l.err, l.failures = "", 0
		}
	}
	s.mu.Unlock()
	if err == nil && res != nil {
		keys := make([]string, 0, len(res.Conflicts))
		for _, c := range res.Conflicts {
			keys = append(keys, c.Ref+" "+c.Here+" "+c.There)
		}
		if _, r, ferr := s.find(name); ferr == nil && !slices.Equal(r.Told, keys) {
			for i, c := range res.Conflicts {
				if !slices.Contains(r.Told, keys[i]) {
					tell = append(tell, News{Repo: name, Branch: strings.TrimPrefix(strings.TrimPrefix(c.Ref, "refs/heads/"), "refs/tags/")})
				}
			}
			if cerr := s.change(func(st *State) error {
				if r := st.repo(name); r != nil {
					r.Told = keys
				}
				return nil
			}); cerr != nil {
				s.o.Logf("git server: %v", cerr)
			}
		}
	}
	if s.o.Tell != nil {
		for _, t := range tell {
			s.o.Tell(t)
		}
	}
}

// round makes missing repositories again and exchanges every linked one.
func (s *Service) round(ctx context.Context) {
	s.look(ctx)
	s.restoreMissing(ctx)
	for _, r := range s.State().Repos {
		if ctx.Err() != nil {
			return
		}
		if r.Origin != nil && !s.o.Locked() {
			if err := s.Sync(ctx, r.Name); err != nil {
				s.o.Logf("git server: %s with its original: %v", r.Name, err)
			}
		}
	}
}

// look asks the host what it has.
func (s *Service) look(ctx context.Context) {
	h, err := s.host()
	var res gitrepo.Result
	if err == nil {
		res, err = h.Do(ctx, gitrepo.Op{Kind: gitrepo.OpList}, nil, nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.infoErr = err.Error()
		return
	}
	s.infoErr = ""
	s.infos = map[string]gitrepo.Info{}
	for _, i := range res.Repos {
		s.infos[i.Name] = i
	}
}

// restoreMissing makes the repositories the host should have and does not:
// from the copy, or for a linked one empty, for the exchange to fill.
func (s *Service) restoreMissing(ctx context.Context) {
	st := s.State()
	s.mu.Lock()
	known := s.infoErr == ""
	var missing []Repo
	for _, r := range st.Repos {
		if _, ok := s.infos[r.Name]; known && !ok {
			missing = append(missing, r)
		}
	}
	s.mu.Unlock()
	for _, r := range missing {
		err := s.write(func() error {
			h, err := s.host()
			if err != nil {
				return err
			}
			// It may have come meanwhile, or be about to: then it is there.
			err = s.putBack(ctx, h, r, false)
			if err != nil && gitrepo.AsError(err).Code == gitrepo.CodeExists {
				return nil
			}
			return err
		})
		why := ""
		if err != nil {
			why = err.Error()
			s.o.Logf("git server: %s is not on %s and could not be made again: %v", r.Name, s.hostName(st.Host), err)
		} else {
			s.o.Logf("git server: made %s again on %s", r.Name, s.hostName(st.Host))
		}
		s.mu.Lock()
		s.liveOf(r.Name).missing = why
		s.mu.Unlock()
	}
	if len(missing) > 0 {
		s.look(ctx)
	}
}

// maintain has the host look after the repositories, and empties the core's
// own trash, which may be from before they moved to a node.
func (s *Service) maintain(ctx context.Context) error {
	err := gitrepo.EmptyTrash(s.o.Dir, s.o.Now())
	if !s.State().Enabled {
		return err
	}
	return errors.Join(err, s.write(func() error {
		h, err := s.host()
		if err != nil {
			return err
		}
		_, err = h.Do(ctx, gitrepo.Op{Kind: gitrepo.OpMaintain}, nil, nil)
		return err
	}))
}

// Merged reports whether the work on branch of repository name, begun at
// since, is in its default branch, or open: still on the branch alone.
func (s *Service) Merged(ctx context.Context, name, branch string, since time.Time) (merged, open bool, err error) {
	res, err := s.do(ctx, name, gitrepo.Op{Kind: gitrepo.OpMerged, Ref: branch, Since: since})
	return res.Merged, res.Open, err
}

// InstanceGit is what a FrIDE instance needs to push here instead of to
// the originals: the server's host with the token for it, and for each
// address its repositories are cloned from, where they push to.
type InstanceGit struct {
	Host, Token string
	Push        map[string]string
}

// ForInstance is that for instance id, whose settings name urls; false
// when none of them is here, or an instance could not reach the server.
func (s *Service) ForInstance(id string, urls []string) (InstanceGit, bool) {
	st, address := s.State(), s.o.Address()
	u, err := url.Parse(address)
	if !st.Enabled || len(s.o.Key) == 0 || err != nil || u.Scheme != "https" {
		return InstanceGit{}, false
	}
	out := InstanceGit{Host: u.Host, Token: s.InstanceToken(id), Push: map[string]string{}}
	for _, u := range urls {
		if r := st.repoFor(address, u); r != nil {
			out.Push[u] = address + r.Name + ".git"
		}
	}
	return out, len(out.Push) > 0
}

// Called is the repository a FrIDE knows as name: of those urls name, the
// one with that name, else the only one that goes by it.
func (s *Service) Called(urls []string, name string) (Repo, bool) {
	st, address := s.State(), s.o.Address()
	if !st.Enabled {
		return Repo{}, false
	}
	base := func(u string) string { return path.Base(normURL(u)) }
	name = strings.ToLower(name)
	for _, u := range urls {
		if base(u) == name {
			if r := st.repoFor(address, u); r != nil {
				return *r, true
			}
			return Repo{}, false // a project of that name, but not one here
		}
	}
	var found []Repo
	for _, r := range st.Repos {
		if r.Name == name || r.Origin != nil && base(r.Origin.URL) == name {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		return Repo{}, false
	}
	return found[0], true
}

// hostError is an operation's error as one of the bridge's, for the
// dashboard's answer.
func hostError(err error) error {
	if err == nil || apperr.KindOf(err) != apperr.Unknown {
		return err
	}
	e, ok := errors.AsType[*gitrepo.Error](err)
	if !ok {
		return err
	}
	switch e.Code {
	case CodeOffline, gitrepo.CodeUnreachable:
		return apperr.Wrap(apperr.Unavailable, err)
	case gitrepo.CodeNotFound:
		return apperr.Wrap(apperr.NotFound, err)
	case gitrepo.CodeExists:
		return apperr.Wrap(apperr.Conflict, err)
	}
	return apperr.Wrap(apperr.Invalid, err)
}

// repoFor is the repository u names, by its address here (address is the
// server's) or its original's: what a FrIDE instance's settings hold.
func (s *State) repoFor(address, u string) *Repo {
	n, local := normURL(u), localName(address, u)
	for i := range s.Repos {
		r := &s.Repos[i]
		if r.Origin != nil && normURL(r.Origin.URL) == n || local == r.Name {
			return r
		}
	}
	return nil
}

// normURL is a project's address in one spelling: git@host:a/b.git and
// https://host/a/b are the same project.
func normURL(u string) string {
	u = strings.TrimSpace(u)
	if rest, ok := strings.CutPrefix(u, "ssh://"); ok {
		u = rest
	} else if rest, ok := strings.CutPrefix(u, "https://"); ok {
		u = rest
	} else if !strings.Contains(u, "://") {
		u = strings.Replace(u, ":", "/", 1)
	}
	if i := strings.IndexByte(u, '@'); i >= 0 && i < strings.IndexByte(u+"/", '/') {
		u = u[i+1:]
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git"))
}

// localName is the repository u names on this server, "" for an address
// somewhere else.
func localName(address, u string) string {
	base := normURL(address)
	if base == "" {
		return ""
	}
	name, ok := strings.CutPrefix(normURL(u), strings.TrimSuffix(base, "/")+"/")
	if !ok || gitrepo.CheckName(name) != nil {
		return ""
	}
	return name
}

// file is where r's copy is, "" for a repository without one.
func (s *Service) file(r Repo) string {
	switch r.Backup {
	case BackupEverywhere:
		return filepath.Join(s.o.Dir, "copies", r.Name+".bundle")
	case BackupMachines:
		return filepath.Join(s.o.MachineCopies, r.Name+".bundle")
	}
	return ""
}

// dropCopies removes every copy of name.
func (s *Service) dropCopies(name string) error {
	var errs []error
	for _, b := range []string{BackupEverywhere, BackupMachines} {
		if err := os.Remove(s.file(Repo{Name: name, Backup: b})); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
