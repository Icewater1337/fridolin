// Package gitrepo keeps the git server's repositories
// (docs/GITSERVER.md): bare repositories in a folder, and everything that
// touches them. It serves git's smart protocol by running git's own
// upload-pack and receive-pack, checks a push and sends it on to the
// original before it counts, brings back what changed there, and makes and
// reads the backup copies. The core runs it, and so does a node that holds
// the repositories.
//
// It decides nothing about who may do what, and keeps no secret: each Op
// carries what the core says about its repository, the token of the
// original included, which goes into the environment of the one git that
// needs it and nowhere else.
package gitrepo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/platform"
)

// The kinds of Op.
const (
	// OpCreate makes the repository, empty; one that is there is an error
	// without Op.Replace.
	OpCreate = "create"
	// OpAdvertise answers Service's refs (GET info/refs).
	OpAdvertise = "advertise"
	// OpServe runs one request of Service: a fetch or a push.
	OpServe = "serve"
	// OpSync exchanges a linked repository with its original.
	OpSync = "sync"
	// OpResolve ends a conflict on Ref the way How says.
	OpResolve = "resolve"
	// OpList says what is in the folder (Result.Repos).
	OpList = "list"
	// OpBundle writes the repository as one git bundle.
	OpBundle = "bundle"
	// OpRestore makes the repository from a bundle.
	OpRestore = "restore"
	// OpRemove moves the repository to the trash.
	OpRemove = "remove"
	// OpMerged says whether the work on Ref is in the default branch.
	OpMerged = "merged"
	// OpMaintain packs what needs it and empties the old trash.
	OpMaintain = "maintain"
)

// Ops are the kinds, for whoever checks one.
var Ops = []string{OpCreate, OpAdvertise, OpServe, OpSync, OpResolve, OpList, OpBundle, OpRestore, OpRemove, OpMerged, OpMaintain}

// The two services of git's protocol.
const (
	UploadPack  = "git-upload-pack"
	ReceivePack = "git-receive-pack"
)

// The ways OpResolve ends a conflict; neither overwrites a commit.
const (
	// ResolveTheirs takes the original's; the commits from here stay as
	// a branch under KeptPrefix.
	ResolveTheirs = "theirs"
	// ResolveBranch sends the commits from here to the original as a new
	// branch, and takes the original's for this one.
	ResolveBranch = "branch"
)

// KeptPrefix is where branches that never leave this server begin.
const KeptPrefix = "kept/"

// Where the refs of a repository are besides refs/heads and refs/tags: the
// original's as last seen, those both sides last agreed on, and the last
// commit of removed branches by the day they went. No client sees them.
// The first two go on with Upstream.key, so that nothing known of one
// original is ever taken for the state of another.
const (
	seenPrefix   = "refs/seen/"
	agreedPrefix = "refs/agreed/"
	gonePrefix   = "refs/gone/"
)

// trashDays is how long the trash and refs/gone keep what went.
const trashDays = 30

// syncFresh is how long what was fetched from the original serves the
// next request: a fetch is several requests, a moment apart.
const syncFresh = 10 * time.Second

// syncDown is syncFresh while the original does not answer: every request
// would wait for it.
const syncDown = time.Minute

// Spec is what the core says about a repository with every Op.
type Spec struct {
	Name string `json:"name"`
	// DefaultBranch is where HEAD points in a new repository.
	DefaultBranch string `json:"default_branch,omitempty"`
	// Upstream is the original; nil for a repository that lives only here.
	Upstream *Upstream `json:"upstream,omitempty"`
	// Keep are patterns of branches that stay here (MatchBranch).
	Keep   []string `json:"keep,omitempty"`
	Checks Checks   `json:"checks,omitzero"`
}

// Upstream is the original of a linked repository, and how to sign in.
type Upstream struct {
	URL   string `json:"url"`
	User  string `json:"user,omitempty"`
	Token string `json:"token,omitempty"`
	// Down says why the original cannot be asked at all just now, as when
	// there is no token to be had: like one that does not answer.
	Down string `json:"down,omitempty"`
}

// key names the original in refs.
func (u *Upstream) key() string {
	h := sha256.Sum256([]byte(u.URL))
	return hex.EncodeToString(h[:6]) + "/"
}

// seen is where ref, as the original has it, is kept, and agreed what both
// sides last had.
func (u *Upstream) seen(ref string) string {
	return seenPrefix + u.key() + strings.TrimPrefix(ref, "refs/")
}

func (u *Upstream) agreed(ref string) string {
	return agreedPrefix + u.key() + strings.TrimPrefix(ref, "refs/")
}

// Op is one thing to do with a repository.
type Op struct {
	Kind string `json:"kind"`
	Spec Spec   `json:"spec"`
	// Service and Protocol (the Git-Protocol header) are for OpAdvertise
	// and OpServe.
	Service  string `json:"service,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	// Ref is a branch's name for OpMerged, a whole ref for OpResolve.
	Ref string `json:"ref,omitempty"`
	How string `json:"how,omitempty"`
	// Since is when the work OpMerged asks about began: a branch with no
	// commit of its own since then (one the default branch did not have
	// when the branch got it) was never worked on, however merged it looks.
	Since time.Time `json:"since,omitzero"`
	// Replace lets OpCreate and OpRestore put a repository in the place of
	// one that is there, which goes to the trash.
	Replace bool `json:"replace,omitempty"`
}

// Result is what an Op did.
type Result struct {
	Updates []Update    `json:"updates,omitempty"`
	Sync    *SyncResult `json:"sync,omitempty"`
	Repos   []Info      `json:"repos,omitempty"`
	Merged  bool        `json:"merged,omitempty"`
	// Open is OpMerged's: Ref is there with work that is not merged.
	Open bool `json:"open,omitempty"`
	// Digest names the state of all refs (OpBundle, OpRestore), "" for an
	// empty repository, of which there is no bundle.
	Digest string `json:"digest,omitempty"`
	// SHA256 is that of the file OpBundle wrote.
	SHA256 string `json:"sha256,omitempty"`
}

// Where the commits of a push went.
const (
	SentOn  = "sent"    // to the original too
	Waiting = "waiting" // kept until the original answers
	Here    = "here"    // only here, as meant
)

// Update is one ref a push changed, or tried to.
type Update struct {
	Ref   string `json:"ref"`
	Old   string `json:"old"`
	New   string `json:"new"`
	Where string `json:"where,omitempty"`
	// Refused says why it did not happen.
	Refused string `json:"refused,omitempty"`
}

// Info is one repository in the folder.
type Info struct {
	Name     string    `json:"name"`
	Bytes    int64     `json:"bytes"`
	Branches int       `json:"branches"`
	Tags     int       `json:"tags"`
	Head     string    `json:"head"`
	Digest   string    `json:"digest"`
	Last     time.Time `json:"last,omitzero"`
}

// Error is an Op that did not happen, with a code whoever asked can act
// on, also from another machine.
type Error struct {
	Code string `json:"code"`
	Msg  string `json:"message"`
}

func (e *Error) Error() string { return e.Msg }

// The codes of an Error.
const (
	CodeNotFound    = "not_found"
	CodeExists      = "exists"
	CodeBad         = "bad_request"
	CodeUnreachable = "unreachable" // the original does not answer
	CodeFailed      = "failed"
)

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// AsError is err as an *Error, CodeFailed unless it is one.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return &Error{Code: CodeFailed, Msg: err.Error()}
}

// Engine keeps the repositories in Root.
type Engine struct {
	root string
	git  string
	logf func(format string, args ...any)
	now  func() time.Time
	// fileUpstreams is Options.FileOriginals.
	fileUpstreams bool
	// serveSync is the constant's, which tests shorten.
	serveSync time.Duration

	mu    sync.Mutex
	repos map[string]*repoState
}

// repoState is what the engine knows of a repository while it runs.
type repoState struct {
	// lock is held while refs change on both sides: a sync, and a push
	// from its verdict to its end.
	lock chan struct{}

	// The last exchange with the original, under Engine.mu.
	syncedAt time.Time
	headAt   time.Time
	last     *SyncResult
}

// minGitMinor is the oldest git 2 that does what the engine asks of it.
const minGitMinor = 31

// Options configure New.
type Options struct {
	// Root is the folder; New makes it.
	Root string
	// Git is the git program; empty looks it up.
	Git  string
	Logf func(format string, args ...any)
	Now  func() time.Time
	// FileOriginals lets tests use folders (file://) as originals.
	FileOriginals bool
}

// New is an engine for the folder o.Root.
func New(o Options) (*Engine, error) {
	if !filepath.IsAbs(o.Root) {
		return nil, fmt.Errorf("the git server's folder %q is not absolute", o.Root)
	}
	if o.Git == "" {
		p, err := platform.LookPath("git")
		if err != nil {
			return nil, errors.New("git is not installed on this machine")
		}
		o.Git = p
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	e := &Engine{root: o.Root, git: o.Git, logf: o.Logf, now: o.Now, fileUpstreams: o.FileOriginals, serveSync: serveSync, repos: map[string]*repoState{}}
	for _, d := range []string{e.reposDir(), e.trashDir(), e.hooksDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// What a crash left half done.
	if err := os.RemoveAll(e.tmpDir()); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(e.tmpDir(), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(e.hooksDir(), "pre-receive"), []byte(preReceive), 0o700); err != nil { // #nosec G306 -- a hook is a program
		return nil, err
	}
	return e, nil
}

func (e *Engine) reposDir() string { return filepath.Join(e.root, "repos") }
func (e *Engine) trashDir() string { return filepath.Join(e.root, "trash") }
func (e *Engine) hooksDir() string { return filepath.Join(e.root, "hooks") }
func (e *Engine) tmpDir() string   { return filepath.Join(e.root, "tmp") }

// Root is the engine's folder.
func (e *Engine) Root() string { return e.root }

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	branchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/+@#-]{0,199}$`)
	oidRe    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	protoRe  = regexp.MustCompile(`^[a-z0-9=:]{0,128}$`)
	// Windows's device names, with any extension: no folder there.
	reservedRe = regexp.MustCompile(`^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\.|$)`)
)

// CheckName reports what is wrong with a repository's name: it is a
// folder's, a part of an address and the folder git clones into.
func CheckName(name string) error {
	if !nameRe.MatchString(name) || strings.HasSuffix(name, ".git") || strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
		return fmt.Errorf("%q cannot be a repository's name: lower-case letters, digits, dots, dashes and underscores, up to 64, not ending in .git", name)
	}
	return nil
}

// CheckNewName is CheckName for a repository that is to be made: it also
// refuses Windows's device names, on every system, so that a repository
// can move to any machine. One already made under such a name elsewhere
// stays where it is.
func CheckNewName(name string) error {
	if err := CheckName(name); err != nil {
		return err
	}
	if reservedRe.MatchString(name) {
		return fmt.Errorf("%q cannot be a repository's name: Windows keeps it for a device", name)
	}
	return nil
}

// CheckBranch reports what is wrong with a branch's name; git has the
// last word when the branch is made.
func CheckBranch(name string) error {
	if !branchRe.MatchString(name) || strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") {
		return fmt.Errorf("%q cannot be a branch's name", name)
	}
	return nil
}

// MatchBranch reports whether pattern takes in branch: a shell pattern,
// where one that ends in /* takes in everything below that folder.
func MatchBranch(pattern, branch string) bool {
	if dir, ok := strings.CutSuffix(pattern, "/*"); ok && strings.HasPrefix(branch, dir+"/") {
		return true
	}
	ok, err := path.Match(pattern, branch)
	return ok && err == nil
}

// Check reports what is wrong with the spec.
func (s Spec) Check(fileUpstreams bool) error {
	if err := CheckName(s.Name); err != nil {
		return err
	}
	if s.DefaultBranch != "" {
		if err := CheckBranch(s.DefaultBranch); err != nil {
			return err
		}
	}
	for _, p := range s.Keep {
		if _, err := path.Match(p, "x"); err != nil || p == "" {
			return fmt.Errorf("%q is not a pattern for branches", p)
		}
	}
	if u := s.Upstream; u != nil {
		if fileUpstreams && strings.HasPrefix(u.URL, "file://") {
			return nil
		}
		return CheckUpstreamURL(u.URL)
	}
	return nil
}

var upstreamRe = regexp.MustCompile(`^https://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[A-Za-z0-9._~+-]+)+$`)

// CheckUpstreamURL takes only https addresses of a project, with no user
// or token in them.
func CheckUpstreamURL(u string) error {
	if len(u) > 512 || !upstreamRe.MatchString(u) || strings.Contains(u, "/../") || strings.HasSuffix(u, "/..") {
		return fmt.Errorf("%q is not a project's address (like https://github.com/you/project.git)", u)
	}
	return nil
}

// keeps reports whether branch stays on this server.
func (s Spec) keeps(branch string) bool {
	return strings.HasPrefix(branch, KeptPrefix) || slices.ContainsFunc(s.Keep, func(p string) bool { return MatchBranch(p, branch) })
}

// forwards reports whether ref goes to the original.
func (s Spec) forwards(ref string) bool {
	if s.Upstream == nil {
		return false
	}
	if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return !s.keeps(b)
	}
	return strings.HasPrefix(ref, "refs/tags/")
}

// Do does op, reading in and writing out where its kind has a use for
// them.
func (e *Engine) Do(ctx context.Context, op Op, in io.Reader, out io.Writer) (Result, error) {
	if in == nil {
		in = strings.NewReader("")
	}
	if out == nil {
		out = io.Discard
	}
	switch op.Kind {
	case OpList:
		repos, err := e.list(ctx)
		return Result{Repos: repos}, err
	case OpMaintain:
		return Result{}, e.maintain(ctx)
	}
	if err := op.Spec.Check(e.fileUpstreams); err != nil {
		return Result{}, errf(CodeBad, "%v", err)
	}
	if !protoRe.MatchString(op.Protocol) {
		op.Protocol = ""
	}
	dir, err := e.dir(op.Spec.Name)
	if err != nil {
		return Result{}, errf(CodeBad, "%v", err)
	}
	switch op.Kind {
	case OpCreate:
		if err := CheckNewName(op.Spec.Name); err != nil {
			return Result{}, errf(CodeBad, "%v", err)
		}
		return Result{}, e.create(ctx, op.Spec, op.Replace)
	case OpRestore:
		digest, err := e.restore(ctx, op.Spec, op.Replace, in)
		return Result{Digest: digest}, err
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return Result{}, errf(CodeNotFound, "the repository %s is not on this machine", op.Spec.Name)
	}
	switch op.Kind {
	case OpAdvertise:
		return Result{}, e.advertise(ctx, op, out)
	case OpServe:
		if op.Service == ReceivePack {
			ups, err := e.receive(ctx, op, in, out)
			return Result{Updates: ups}, err
		}
		return Result{}, e.upload(ctx, op, in, out)
	case OpSync:
		res, err := e.syncLocked(ctx, op.Spec)
		return Result{Sync: res}, err
	case OpResolve:
		res, err := e.resolve(ctx, op)
		return Result{Sync: res}, err
	case OpBundle:
		h := sha256.New()
		digest, err := e.bundle(ctx, op.Spec.Name, io.MultiWriter(out, h))
		return Result{Digest: digest, SHA256: hex.EncodeToString(h.Sum(nil))}, err
	case OpRemove:
		return Result{}, e.remove(ctx, op.Spec.Name)
	case OpMerged:
		merged, open, err := e.merged(ctx, op)
		return Result{Merged: merged, Open: open}, err
	}
	return Result{}, errf(CodeBad, "no operation %q", op.Kind)
}

func (e *Engine) dir(name string) (string, error) {
	f, err := folder(name)
	return filepath.Join(e.reposDir(), f), err
}

// folder is the name of repository name's folder. Do checked the name; one
// that would lead out of the folder it is joined to, or that this system
// keeps for a device (nul on Windows), has none.
func folder(name string) (string, error) {
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("%q cannot be a repository's folder on this machine", name)
	}
	return name + ".git", nil
}

// state is what the engine knows of repository name.
func (e *Engine) state(name string) *repoState {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.repos[name]
	if st == nil {
		st = &repoState{lock: make(chan struct{}, 1)}
		e.repos[name] = st
	}
	return st
}

// hold takes repository name's lock, and returns what gives it back.
func (e *Engine) hold(ctx context.Context, name string) (func(), error) {
	st := e.state(name)
	select {
	case st.lock <- struct{}{}:
		return sync.OnceFunc(func() { <-st.lock }), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *Engine) create(ctx context.Context, s Spec, replace bool) error {
	dir, err := e.dir(s.Name)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dir); err == nil && replace {
		if err := e.remove(ctx, s.Name); err != nil {
			return err
		}
	}
	release, err := e.hold(ctx, s.Name)
	if err != nil {
		return err
	}
	defer release()
	if _, err := os.Lstat(dir); err == nil {
		return errf(CodeExists, "a repository %s is there already", s.Name)
	}
	tmp, err := e.initBare(ctx, s.DefaultBranch)
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	return os.Rename(tmp, dir)
}

// initBare makes an empty bare repository in the tmp folder.
func (e *Engine) initBare(ctx context.Context, branch string) (string, error) {
	tmp, err := os.MkdirTemp(e.tmpDir(), "new-")
	if err != nil {
		return "", err
	}
	if branch == "" {
		branch = "main"
	}
	if _, err := e.run(ctx, tmp, nil, "init", "--quiet", "--bare", "--template=", "--initial-branch="+branch, "."); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return tmp, nil
}

// remove moves the repository to the trash, from which maintain takes it
// after trashDays.
func (e *Engine) remove(ctx context.Context, name string) error {
	release, err := e.hold(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	dir, err := e.dir(name)
	if err != nil {
		return err
	}
	e.forget(name)
	to := filepath.Join(e.trashDir(), e.now().UTC().Format("20060102-150405")+"-"+filepath.Base(dir))
	base := strings.TrimSuffix(to, ".git")
	for i := 2; ; i++ {
		if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
			break
		}
		to = fmt.Sprintf("%s-%d.git", base, i)
	}
	return os.Rename(dir, to)
}

// forget drops what the engine remembers of the exchanges with name's
// original.
func (e *Engine) forget(name string) {
	st := e.state(name)
	e.mu.Lock()
	defer e.mu.Unlock()
	st.syncedAt, st.headAt, st.last = time.Time{}, time.Time{}, nil
}

// refs are the refs of the repository in dir, below prefixes (all for
// none), by name. env adds to git's environment.
func (e *Engine) refs(ctx context.Context, dir string, prefixes ...string) (map[string]string, error) {
	out, err := e.run(ctx, dir, nil, append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, prefixes...)...)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for line := range strings.Lines(out) {
		if oid, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " "); ok {
			refs[name] = oid
		}
	}
	return refs, nil
}

// digest names the state of refs, "" for none.
func digest(refs map[string]string) string {
	if len(refs) == 0 {
		return ""
	}
	names := make([]string, 0, len(refs))
	for n := range refs {
		names = append(names, n)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%s %s\n", refs[n], n)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func short(oid string) string { return oid[:min(len(oid), 7)] }

// zero reports whether oid says "no commit".
func zero(oid string) bool { return strings.Trim(oid, "0") == "" }

var versionRe = regexp.MustCompile(`^git version ([0-9]+)\.([0-9]+)[^ \n]*`)

// Version is the version of the git program, an error when it is too old
// for the engine.
func Version(ctx context.Context, git string) (string, error) {
	out, err := exec.CommandContext(ctx, git, "version").Output() // #nosec G204 -- git
	if err != nil {
		return "", fmt.Errorf("git version: %w", err)
	}
	m := versionRe.FindSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("git version says %q", out)
	}
	major, _ := strconv.Atoi(string(m[1]))
	minor, _ := strconv.Atoi(string(m[2]))
	v := strings.TrimPrefix(string(m[0]), "git version ")
	if major < 2 || major == 2 && minor < minGitMinor {
		return "", fmt.Errorf("git %s is too old: the git server needs 2.%d", v, minGitMinor)
	}
	return v, nil
}
