package gitrepo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The exchange with the original of a linked repository. refs/seen/ holds
// what the original had when last looked at, refs/agreed/ what both sides
// last had, which tells who changed a branch since: if only the original
// did, the change comes here; if only this side did, it goes there; if both
// did, neither moves and the owner decides. No step overwrites a commit on
// either side.
//
// The two are apart, and refs/agreed/ moves only together with the branch
// itself: were the last look taken for the agreement, the look after a
// conflict would find only this side changed, and send it over theirs.

// How long the original has to answer.
const (
	upstreamFetch = 10 * time.Minute
	upstreamPush  = 30 * time.Minute
	// headEvery is how often the original is asked for its default branch.
	headEvery = time.Hour
)

// SyncResult is where a linked repository stands with its original.
type SyncResult struct {
	At time.Time `json:"at"`
	// Changed counts the branches and tags the original's side changed
	// here.
	Changed int `json:"changed,omitempty"`
	// Sent are the refs that went to the original now.
	Sent []string `json:"sent,omitempty"`
	// Waiting are the refs that still have to.
	Waiting []WaitingRef `json:"waiting,omitempty"`
	// Conflicts are the refs both sides changed.
	Conflicts []Conflict `json:"conflicts,omitempty"`
	// Unreachable says why the original could not be asked.
	Unreachable string `json:"unreachable,omitempty"`
}

// WaitingRef is a ref that has not gone to the original, and why.
type WaitingRef struct {
	Ref string `json:"ref"`
	Why string `json:"why,omitempty"`
}

// Conflict is a ref both sides changed.
type Conflict struct {
	Ref string `json:"ref"`
	// Here and There are the commits, "" for a side that removed it.
	Here  string `json:"here"`
	There string `json:"there"`
}

// upstreamHost is u's host, as people say it.
func upstreamHost(u *Upstream) string {
	p, err := url.Parse(u.URL)
	if err != nil || p.Host == "" {
		return "the original"
	}
	if p.Host == "github.com" {
		return "GitHub"
	}
	return p.Host
}

// refPush sends oid to ref, only while the original has lease there (""
// for nothing).
type refPush struct{ ref, oid, lease string }

// pushUpstream sends refs to the original, all or none.
func (e *Engine) pushUpstream(ctx context.Context, dir string, env []string, u *Upstream, refs []refPush) *Error {
	if u.Down != "" {
		return errf(CodeUnreachable, "%s", u.Down)
	}
	ctx, cancel := context.WithTimeout(ctx, upstreamPush)
	defer cancel()
	args := []string{"push", "--porcelain", "--atomic", "--no-verify"}
	for _, r := range refs {
		args = append(args, "--force-with-lease="+r.ref+":"+r.lease)
	}
	args = append(args, u.URL)
	for _, r := range refs {
		if zero(r.oid) {
			args = append(args, ":"+r.ref)
		} else {
			args = append(args, r.oid+":"+r.ref)
		}
	}
	_, err := e.run(ctx, dir, append(slices.Clone(env), upstreamEnv(u)...), args...)
	if err == nil {
		return nil
	}
	// A line per ref says the original answered; "!" is one it did not take.
	if ge, ok := errors.AsType[*gitError](err); ok {
		var why []string
		answered := false
		for line := range strings.Lines(ge.stdout) {
			f := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
			if len(f) < 3 {
				continue
			}
			answered = true
			if f[0] == "!" && !strings.Contains(f[2], "atomic") {
				_, ref, _ := strings.Cut(f[1], ":")
				why = append(why, shortRef(ref)+": "+refusal(f[2]))
			}
		}
		if answered {
			said := ""
			if strings.Contains(ge.stderr, "remote:") {
				said = oneLine(u.clean(ge.stderr))
			}
			if len(why) == 0 && said == "" {
				said = oneLine(u.clean(ge.stderr))
			}
			return errf(CodeFailed, "%s", strings.Join(append(why, slices.DeleteFunc([]string{said}, func(s string) bool { return s == "" })...), "; "))
		}
	}
	return u.upstreamError(ctx, err)
}

// refusal is git's word for why a ref was not taken, in plain words.
func refusal(s string) string {
	if strings.Contains(s, "stale info") || strings.Contains(s, "fetch first") || strings.Contains(s, "non-fast-forward") {
		return "it has commits there that you do not have. Fetch, then push again"
	}
	return strings.TrimSuffix(strings.TrimPrefix(s, "[remote rejected] ("), ")")
}

// freshen looks at the original unless it did a moment ago. What goes
// wrong is in the next sync's result: a fetch gets what is here.
func (e *Engine) freshen(ctx context.Context, s Spec) {
	if s.Upstream == nil {
		return
	}
	st := e.state(s.Name)
	e.mu.Lock()
	keep := syncFresh
	if st.last != nil && st.last.Unreachable != "" {
		keep = syncDown
	}
	looked := st.syncedAt
	fresh := !looked.IsZero() && e.now().Sub(looked) < keep
	e.mu.Unlock()
	if fresh {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, e.serveSync)
	defer cancel()
	if _, err := e.syncLocked(ctx, s); err != nil {
		e.logf("git server: %s with its original: %v", s.Name, err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The next request does not wait as long again.
			e.mu.Lock()
			if st.syncedAt.Equal(looked) {
				st.syncedAt, st.last = e.now(), &SyncResult{Unreachable: "the original did not answer in time"}
			}
			e.mu.Unlock()
		}
	}
}

// syncLocked exchanges the repository with its original.
func (e *Engine) syncLocked(ctx context.Context, s Spec) (*SyncResult, error) {
	if s.Upstream == nil {
		return nil, errf(CodeBad, "%s has no original", s.Name)
	}
	release, err := e.hold(ctx, s.Name)
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := e.sync(ctx, s)
	if err != nil {
		return nil, err
	}
	st := e.state(s.Name)
	e.mu.Lock()
	st.syncedAt, st.last = e.now(), res
	e.mu.Unlock()
	return res, nil
}

// fetchUpstream looks at the original.
func (e *Engine) fetchUpstream(ctx context.Context, dir string, u *Upstream) *Error {
	if u.Down != "" {
		return errf(CodeUnreachable, "%s", u.Down)
	}
	ctx, cancel := context.WithTimeout(ctx, upstreamFetch)
	defer cancel()
	if _, err := e.run(ctx, dir, upstreamEnv(u), "fetch", "--quiet", "--prune", "--no-tags", "--no-write-fetch-head", "--force", u.URL,
		"+refs/heads/*:"+u.seen("refs/heads/*"), "+refs/tags/*:"+u.seen("refs/tags/*")); err != nil {
		return u.upstreamError(ctx, err)
	}
	return nil
}

// sync does it; the caller holds the repository.
func (e *Engine) sync(ctx context.Context, s Spec) (*SyncResult, error) {
	dir, err := e.dir(s.Name)
	if err != nil {
		return nil, err
	}
	u := s.Upstream
	res := &SyncResult{At: e.now().UTC().Truncate(time.Second)}
	if uerr := e.fetchUpstream(ctx, dir, u); uerr != nil {
		if uerr.Code != CodeUnreachable {
			return nil, errf(CodeFailed, "%s: %s", upstreamHost(u), uerr.Msg)
		}
		res.Unreachable = uerr.Msg
	}
	all, err := e.refs(ctx, dir, "refs/heads", "refs/tags", seenPrefix, agreedPrefix)
	if err != nil {
		return nil, err
	}
	var cmds []string
	var send []refPush
	for _, ref := range u.branchesAndTags(all) {
		if !s.forwards(ref) {
			continue
		}
		here, was, there := all[ref], all[u.agreed(ref)], all[u.seen(ref)]
		branch := strings.HasPrefix(ref, "refs/heads/")
		agree := func() {
			switch {
			case there == was:
			case there == "":
				cmds = append(cmds, "delete "+u.agreed(ref))
			default:
				cmds = append(cmds, "update "+u.agreed(ref)+" "+there)
			}
		}
		take := func() {
			res.Changed++
			switch {
			case there == "":
				if branch {
					cmds = append(cmds, "update "+e.goneRef(ref, here)+" "+here)
				}
				cmds = append(cmds, "delete "+ref+" "+here)
			case here == "":
				cmds = append(cmds, "create "+ref+" "+there)
			default:
				cmds = append(cmds, "update "+ref+" "+there+" "+here)
			}
			agree()
		}
		switch {
		case here == there:
			agree()
		case here == was:
			// Only the original changed it, or removed it.
			take()
		case here == "":
			// Not here though the original has it: a removal goes there
			// as it happens, so this is one that never came.
			take()
		case there == was:
			// Only this side changed it.
			send = append(send, refPush{ref: ref, oid: here, lease: there})
		// A branch goes forward. A tag that names something else is another
		// tag, whichever commit is the later one.
		case branch && there != "" && e.contains(ctx, dir, here, there):
			take()
		case branch && there != "" && e.contains(ctx, dir, there, here):
			send = append(send, refPush{ref: ref, oid: here, lease: there})
		default:
			res.Conflicts = append(res.Conflicts, Conflict{Ref: ref, Here: here, There: there})
		}
	}
	if err := e.updateRefs(ctx, dir, cmds); err != nil {
		return nil, err
	}
	if len(cmds) > 0 {
		after, err := e.refs(ctx, dir, "refs/heads")
		if err != nil {
			return nil, err
		}
		marks, err := e.ownMarks(ctx, dir, all, after)
		if err == nil {
			err = e.updateRefs(ctx, dir, marks)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, r := range send {
		switch why, sent := e.sendWaiting(ctx, s, dir, r, res); {
		case sent:
			res.Sent = append(res.Sent, r.ref)
		default:
			res.Waiting = append(res.Waiting, WaitingRef{Ref: r.ref, Why: why})
		}
	}
	if res.Unreachable == "" {
		e.followHead(ctx, s, dir)
	}
	return res, nil
}

// sendWaiting sends a ref this side alone changed, after the checks a push
// would have had: the repository may have been linked since.
func (e *Engine) sendWaiting(ctx context.Context, s Spec, dir string, r refPush, res *SyncResult) (why string, sent bool) {
	if res.Unreachable != "" {
		return "", false
	}
	if err := e.check(ctx, s, nil, []tip{{ref: r.ref, oid: r.oid}}); err != nil {
		return err.Error(), false
	}
	if uerr := e.pushUpstream(ctx, dir, nil, s.Upstream, []refPush{r}); uerr != nil {
		if uerr.Code == CodeUnreachable {
			res.Unreachable = uerr.Msg
			return "", false
		}
		return uerr.Msg, false
	}
	if err := e.updateRefs(ctx, dir, []string{"update " + s.Upstream.seen(r.ref) + " " + r.oid, "update " + s.Upstream.agreed(r.ref) + " " + r.oid}); err != nil {
		return err.Error(), false
	}
	return "", true
}

// followHead points HEAD at the original's default branch.
func (e *Engine) followHead(ctx context.Context, s Spec, dir string) {
	st := e.state(s.Name)
	e.mu.Lock()
	due := st.headAt.IsZero() || e.now().Sub(st.headAt) >= headEvery
	e.mu.Unlock()
	if !due {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := e.run(ctx, dir, upstreamEnv(s.Upstream), "ls-remote", "--symref", s.Upstream.URL, "HEAD")
	if err != nil {
		return
	}
	e.mu.Lock()
	st.headAt = e.now()
	e.mu.Unlock()
	for line := range strings.Lines(out) {
		ref, ok := strings.CutPrefix(line, "ref: ")
		if !ok {
			continue
		}
		ref, _, _ = strings.Cut(ref, "\t")
		if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok && CheckBranch(b) == nil && ref != e.head(ctx, dir) {
			if _, err := e.run(ctx, dir, nil, "symbolic-ref", "HEAD", ref); err != nil {
				e.logf("git server: the default branch of %s: %v", s.Name, err)
			}
		}
		return
	}
}

// branchesAndTags is every one that either side has or had, sorted, by its
// name on this side.
func (u *Upstream) branchesAndTags(all map[string]string) []string {
	seen := map[string]bool{}
	for ref := range all {
		for _, p := range []string{u.seen("refs/"), u.agreed("refs/")} {
			if o, ok := strings.CutPrefix(ref, p); ok {
				ref = "refs/" + o
			}
		}
		if strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/") {
			seen[ref] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// contains reports whether commit b has a in its history.
func (e *Engine) contains(ctx context.Context, dir, a, b string) bool {
	_, err := e.run(ctx, dir, nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// resolve ends the conflict on op.Ref, and answers the state after it.
func (e *Engine) resolve(ctx context.Context, op Op) (*SyncResult, error) {
	s := op.Spec
	if s.Upstream == nil {
		return nil, errf(CodeBad, "%s has no original", s.Name)
	}
	if op.How != ResolveTheirs && op.How != ResolveBranch {
		return nil, errf(CodeBad, "a conflict ends with %q or %q", ResolveTheirs, ResolveBranch)
	}
	release, err := e.hold(ctx, s.Name)
	if err != nil {
		return nil, err
	}
	defer release()
	dir, err := e.dir(s.Name)
	if err != nil {
		return nil, err
	}
	u := s.Upstream
	res, err := e.sync(ctx, s)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(res.Conflicts, func(c Conflict) bool { return c.Ref == op.Ref })
	if i < 0 {
		return nil, errf(CodeNotFound, "there is no conflict on %s any more", shortRef(op.Ref))
	}
	c := res.Conflicts[i]
	base := strings.TrimPrefix(strings.TrimPrefix(c.Ref, "refs/heads/"), "refs/tags/")
	var cmds []string
	// A branch holds a commit, a tag may be an object of its own that names
	// one, or a file: what no branch can keep, refs/gone does for a while.
	commit := c.Here
	if strings.HasPrefix(c.Ref, "refs/tags/") {
		cmds = append(cmds, "update "+e.goneRef(c.Ref, c.Here)+" "+c.Here)
		out, err := e.run(ctx, dir, nil, "rev-parse", "--verify", "--quiet", c.Here+"^{commit}")
		commit = strings.TrimSpace(out)
		if err != nil {
			commit = ""
		}
	}
	switch {
	case op.How == ResolveTheirs:
		if commit != "" {
			cmds = append(cmds, "update refs/heads/"+KeptPrefix+base+"-"+short(c.Here)+" "+commit)
		}
	case commit == "":
		return nil, errf(CodeBad, "%s names no commit, so it cannot become a branch: keep it only here", shortRef(c.Ref))
	default:
		ref := "refs/heads/" + base + "-fridolin-" + short(c.Here)
		if err := e.check(ctx, s, nil, []tip{{ref: ref, oid: commit}}); err != nil {
			return nil, errf(CodeFailed, "%v", err)
		}
		if uerr := e.pushUpstream(ctx, dir, nil, s.Upstream, []refPush{{ref: ref, oid: commit}}); uerr != nil {
			return nil, uerr
		}
		cmds = append(cmds, "update "+ref+" "+commit, "update "+u.seen(ref)+" "+commit, "update "+u.agreed(ref)+" "+commit)
	}
	// The commits have their new name before the old one moves on.
	if err := e.updateRefs(ctx, dir, cmds); err != nil {
		return nil, err
	}
	move := []string{"update " + c.Ref + " " + c.There + " " + c.Here, "update " + u.agreed(c.Ref) + " " + c.There}
	if c.There == "" {
		move = []string{"delete " + c.Ref + " " + c.Here, "delete " + u.agreed(c.Ref)}
	}
	if err := e.updateRefs(ctx, dir, move); err != nil {
		return nil, err
	}
	return e.sync(ctx, s)
}

// merged reports whether the work on branch op.Ref, begun at op.Since, is
// in the default branch: its last commit is there, or one commit that
// changes the same (a squash or a rebase). Work is a commit of the
// branch's own (ownWork). open says the branch is there with work that is
// not.
func (e *Engine) merged(ctx context.Context, op Op) (merged, open bool, err error) {
	if err := CheckBranch(op.Ref); err != nil {
		return false, false, errf(CodeBad, "%v", err)
	}
	e.freshen(ctx, op.Spec)
	dir, err := e.dir(op.Spec.Name)
	if err != nil {
		return false, false, err
	}
	refs, err := e.refs(ctx, dir, "refs/heads", "refs/gone")
	if err != nil {
		return false, false, err
	}
	head := e.head(ctx, dir)
	if refs[head] == "" || head == "refs/heads/"+op.Ref {
		return false, false, nil
	}
	tips := []string{refs["refs/heads/"+op.Ref]}
	own := map[string]bool{} // what main moved onto while the branch had it
	for ref, oid := range refs {
		if _, b, ok := gone(ref); ok && b == op.Ref && isOwnRef(ref) {
			own[oid] = true
		}
	}
	if tips[0] == "" {
		// Merged branches are often removed: the last ones of that name.
		tips = nil
		for ref, oid := range refs {
			if _, b, ok := gone(ref); ok && b == op.Ref {
				tips = append(tips, oid)
			}
		}
	}
	for _, t := range tips {
		worked, err := e.committedSince(ctx, dir, t, op.Since)
		if err == nil && worked && !own[t] {
			worked, err = e.ownWork(ctx, dir, "refs/heads/"+op.Ref, t, head)
		}
		if err != nil {
			return false, false, err
		}
		if !worked {
			continue
		}
		if ok, err := e.mergedTip(ctx, dir, t, refs[head]); ok || err != nil {
			return ok, false, err
		}
		open = refs["refs/heads/"+op.Ref] != ""
	}
	return false, open, nil
}

// committedSince reports whether commit tip was made at since or later.
func (e *Engine) committedSince(ctx context.Context, dir, tip string, since time.Time) (bool, error) {
	out, err := e.run(ctx, dir, nil, "show", "--no-patch", "--format=%ct", tip)
	if err != nil {
		return false, err
	}
	at, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return err == nil && !time.Unix(at, 0).Before(since.Truncate(time.Second)), nil
}

// ownWork reports whether tip, a commit branch had, holds a commit of
// the branch's own: one main did not have when the branch got it. A tip
// off main's first-parent line is one (a merge brought it in, or it is not
// in main). A tip on that line is a fast-forward or a mere copy of main,
// which only the reflogs tell apart; without them it counts as a copy, so
// a thread stays open rather than closes for nothing.
func (e *Engine) ownWork(ctx context.Context, dir, branch, tip, main string) (bool, error) {
	line, err := e.run(ctx, dir, nil, "rev-list", "--first-parent", main)
	if err != nil {
		return false, err
	}
	if !slices.Contains(strings.Fields(line), tip) {
		return true, nil
	}
	mains, err := e.reflog(ctx, dir, main)
	if err != nil {
		return false, err
	}
	had, err := e.reflog(ctx, dir, branch)
	if err != nil {
		return false, err
	}
	for _, b := range had {
		// Where main stood then: its newest entry not after the branch's.
		i := slices.IndexFunc(mains, func(m refEntry) bool { return m.at <= b.at })
		if i >= 0 && !e.contains(ctx, dir, b.oid, mains[i].oid) {
			return true, nil
		}
	}
	return false, nil
}

// refEntry is a value a ref had, and since when (Unix seconds).
type refEntry struct {
	oid string
	at  int64
}

// reflog is what ref had, newest first; nothing for a ref without a log
// (one gone, or set before the engine kept logs).
func (e *Engine) reflog(ctx context.Context, dir, ref string) ([]refEntry, error) {
	if _, err := e.run(ctx, dir, nil, "rev-parse", "--verify", "-q", ref); err != nil {
		return nil, nil
	}
	out, err := e.run(ctx, dir, nil, "log", "--walk-reflogs", "--date=unix", "--format=%H %gd", ref, "--")
	if err != nil {
		return nil, err
	}
	var es []refEntry
	for line := range strings.Lines(out) {
		oid, sel, _ := strings.Cut(strings.TrimSpace(line), " ")
		_, stamp, _ := strings.Cut(strings.TrimSuffix(sel, "}"), "@{")
		if at, err := strconv.ParseInt(stamp, 10, 64); err == nil {
			es = append(es, refEntry{oid, at})
		}
	}
	return es, nil
}

// mergedTip reports whether the work up to commit tip is in main.
func (e *Engine) mergedTip(ctx context.Context, dir, tip, main string) (bool, error) {
	if e.contains(ctx, dir, tip, main) {
		return true, nil
	}
	base, err := e.run(ctx, dir, nil, "merge-base", tip, main)
	if err != nil {
		if exited(err, 1) {
			return false, nil // no common history
		}
		return false, err
	}
	base = strings.TrimSpace(base)
	want, err := e.patchIDs(ctx, dir, "diff", base, tip)
	if err != nil || len(want) != 1 {
		return false, err
	}
	have, err := e.patchIDs(ctx, dir, "log", "--no-merges", "--patch", "--format=commit %H", base+".."+main)
	if err != nil {
		return false, err
	}
	return slices.Contains(have, want[0]), nil
}

// patchIDs are the ids of the patches git args writes.
func (e *Engine) patchIDs(ctx context.Context, dir string, args ...string) ([]string, error) {
	patch, err := e.run(ctx, dir, nil, append([]string{args[0], "--no-color", "--no-ext-diff", "--no-textconv"}, args[1:]...)...)
	if err != nil {
		return nil, err
	}
	out, err := e.runIn(ctx, dir, nil, patch, "patch-id", "--stable")
	if err != nil {
		return nil, err
	}
	var ids []string
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) > 0 {
			ids = append(ids, f[0])
		}
	}
	return ids, nil
}

// Say is where the repository stands, in a few words for people: "" when
// both sides are the same.
func (r *SyncResult) Say() string {
	if r == nil {
		return ""
	}
	n := func(k int, one, many string) string { return fmt.Sprintf("%d %s", k, cmpOr(k == 1, one, many)) }
	var parts []string
	if c := len(r.Conflicts); c > 0 {
		parts = append(parts, n(c, "branch changed on both sides", "branches changed on both sides"))
	}
	if w := len(r.Waiting); w > 0 {
		parts = append(parts, n(w, "branch waits to go to the original", "branches wait to go to the original"))
	}
	if r.Unreachable != "" {
		parts = append(parts, "the original does not answer")
	}
	return strings.Join(parts, "; ")
}

func cmpOr(b bool, x, y string) string {
	if b {
		return cmp.Or(x, y)
	}
	return y
}
