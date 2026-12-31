package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Serving git's smart protocol (stateless: one request, one process).

// serveSync is how long a fetch or a push waits for the original before it
// goes on with what is here (Engine.serveSync).
const serveSync = 20 * time.Second

// pushLimit is how long one push may take in all.
const pushLimit = time.Hour

func protocolEnv(p string) []string {
	if p == "" {
		return nil
	}
	return []string{"GIT_PROTOCOL=" + p}
}

func service(s string) (string, error) {
	switch s {
	case UploadPack:
		return "upload-pack", nil
	case ReceivePack:
		return "receive-pack", nil
	}
	return "", errf(CodeBad, "no service %q", s)
}

// advertise answers the refs, those of a linked repository after a look at
// its original.
func (e *Engine) advertise(ctx context.Context, op Op, out io.Writer) error {
	svc, err := service(op.Service)
	if err != nil {
		return err
	}
	e.freshen(ctx, op.Spec)
	dir, err := e.dir(op.Spec.Name)
	if err != nil {
		return err
	}
	return e.serve(ctx, dir, protocolEnv(op.Protocol), strings.NewReader(""), out, svc, "--stateless-rpc", "--advertise-refs", ".")
}

// upload answers a fetch.
func (e *Engine) upload(ctx context.Context, op Op, in io.Reader, out io.Writer) error {
	svc, err := service(op.Service)
	if err != nil {
		return err
	}
	dir, err := e.dir(op.Spec.Name)
	if err != nil {
		return err
	}
	return e.serve(ctx, dir, protocolEnv(op.Protocol), in, out, svc, "--stateless-rpc", ".")
}

// preReceive is the hook a push waits in: it hands the refs to the engine
// through files in the push's folder and waits for the verdict. git shows
// the client what it prints, and drops the new objects when it fails.
const preReceive = `#!/bin/sh
# Written by Fridolin (internal/gitrepo) each time it starts.
d=$FRIDOLIN_PUSH_DIR
if [ -z "$d" ] || [ ! -d "$d" ]; then
  echo "This repository takes pushes only through Fridolin's git server." >&2
  exit 1
fi
cat > "$d/updates" || exit 1
q=$GIT_QUARANTINE_PATH
if command -v cygpath >/dev/null 2>&1; then q=$(cygpath -m "$q"); fi
printf '%s\n' "$q" > "$d/quarantine" || exit 1
mv "$d/quarantine" "$d/request" || exit 1
while [ ! -f "$d/verdict" ]; do
  [ -d "$d" ] || exit 1
  sleep 0.1 2>/dev/null || sleep 1
done
cat "$d/message" >&2
read -r verdict < "$d/verdict"
[ "$verdict" = yes ]
`

// push is one push while it runs.
type push struct {
	e   *Engine
	op  Op
	dir string // the push's folder

	// Set by judge, read once git ended.
	updates []Update
	// seen is where the original stood on each ref it took, before.
	seen    map[string]string
	refused bool
	release func()
}

// receive takes a push: git keeps the new objects in quarantine while its
// hook waits for judge, and changes the refs only when that said yes.
func (e *Engine) receive(ctx context.Context, op Op, in io.Reader, out io.Writer) ([]Update, error) {
	repo, err := e.dir(op.Spec.Name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, pushLimit)
	defer cancel()
	dir, err := os.MkdirTemp(e.tmpDir(), "push-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	p := &push{e: e, op: op, dir: dir, release: func() {}}
	done := make(chan struct{})
	judged := make(chan struct{})
	go func() {
		defer close(judged)
		p.wait(ctx, done)
	}()
	err = e.serve(ctx, repo, append(protocolEnv(op.Protocol), "FRIDOLIN_PUSH_DIR="+dir), in, out, "receive-pack", "--stateless-rpc", ".")
	close(done)
	<-judged
	// What the original took is noted even when this push then failed here.
	fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer fcancel()
	ferr := p.finish(fctx)
	p.release()
	return p.updates, errors.Join(err, ferr)
}

// wait looks for the hook's request, judges it and answers, unless git
// ends first (a push with nothing to change runs no hook).
func (p *push) wait(ctx context.Context, done <-chan struct{}) {
	t := time.NewTicker(25 * time.Millisecond)
	defer t.Stop()
	request := filepath.Join(p.dir, "request")
	for {
		if _, err := os.Stat(request); err == nil {
			break
		}
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
	quarantine, err := os.ReadFile(request)
	msg := ""
	if err == nil {
		msg, err = p.judge(ctx, strings.TrimSpace(string(quarantine)))
	}
	verdict := "yes\n"
	if err != nil {
		p.refused = true
		for i := range p.updates {
			p.updates[i].Where, p.updates[i].Refused = "", err.Error()
		}
		verdict, msg = "no\n", err.Error()
	}
	if msg != "" {
		msg = "\n" + strings.TrimRight(msg, "\n") + "\n\n"
	}
	werr := os.WriteFile(filepath.Join(p.dir, "message"), []byte(msg), 0o600)
	if werr == nil {
		tmp := filepath.Join(p.dir, "verdict.new")
		if werr = os.WriteFile(tmp, []byte(verdict), 0o600); werr == nil {
			werr = os.Rename(tmp, filepath.Join(p.dir, "verdict"))
		}
	}
	if werr != nil {
		// Without its folder the hook gives up, and the push with it.
		p.e.logf("git server: answering a push to %s: %v", p.op.Spec.Name, werr)
		_ = os.RemoveAll(p.dir)
	}
}

// judge decides about the push whose new objects are in quarantine: nil
// lets it happen, and by then the original has it. The message goes to
// whoever pushes. The repository is held from here until release.
func (p *push) judge(ctx context.Context, quarantine string) (string, error) {
	e, s := p.e, p.op.Spec
	raw, err := os.ReadFile(filepath.Join(p.dir, "updates"))
	if err != nil {
		return "", err
	}
	if p.updates, err = readUpdates(string(raw)); err != nil {
		return "", err
	}
	for _, u := range p.updates {
		if !strings.HasPrefix(u.Ref, "refs/heads/") && !strings.HasPrefix(u.Ref, "refs/tags/") {
			return "", fmt.Errorf("%s: only branches and tags can be pushed here", u.Ref)
		}
	}
	dir, err := e.dir(s.Name)
	if err != nil {
		return "", err
	}
	var env []string
	if quarantine != "" {
		// Where git put the new objects, and the repository's behind them.
		// Not GIT_QUARANTINE_PATH, which forbids changing refs: an original
		// on this machine would hear it too.
		env = []string{"GIT_OBJECT_DIRECTORY=" + quarantine,
			"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(dir, "objects")}
	}
	var forward []int
	for i, u := range p.updates {
		p.updates[i].Where = Here
		if s.forwards(u.Ref) {
			forward = append(forward, i)
		}
	}
	if len(forward) > 0 {
		var tips []tip
		for _, i := range forward {
			if u := p.updates[i]; !zero(u.New) {
				tips = append(tips, tip{ref: u.Ref, oid: u.New})
			}
		}
		if err := e.check(ctx, s, env, tips); err != nil {
			return "", err
		}
	}
	if p.release, err = e.hold(ctx, s.Name); err != nil {
		p.release = func() {}
		return "", err
	}
	have, err := e.refs(ctx, dir, "refs/heads", "refs/tags", seenPrefix, agreedPrefix)
	if err != nil {
		return "", err
	}
	for _, u := range p.updates {
		if have[u.Ref] != u.Old && !(zero(u.Old) && have[u.Ref] == "") {
			return "", fmt.Errorf("%s changed meanwhile: fetch and push again", shortRef(u.Ref))
		}
	}
	head := e.head(ctx, dir)
	for _, u := range p.updates {
		if zero(u.New) && u.Ref == head {
			return "", fmt.Errorf("%s is the default branch: it cannot be removed", shortRef(u.Ref))
		}
	}
	if len(forward) == 0 {
		return "", nil
	}
	p.seen = map[string]string{}
	pushes := make([]refPush, 0, len(forward))
	for _, i := range forward {
		u := p.updates[i]
		seen := have[s.Upstream.seen(u.Ref)]
		if seen != have[s.Upstream.agreed(u.Ref)] {
			return "", fmt.Errorf("%s has changed on the original too, while pushes waited here. Settle that on the Git page first, or push another branch", shortRef(u.Ref))
		}
		p.seen[u.Ref] = seen
		pushes = append(pushes, refPush{ref: u.Ref, oid: u.New, lease: seen})
	}
	// A ref the original never had needs no word there to go.
	pushes = slices.DeleteFunc(pushes, func(r refPush) bool { return zero(r.oid) && r.lease == "" })
	if len(pushes) == 0 {
		return "", nil
	}
	host := upstreamHost(s.Upstream)
	silent, back := host+" does not answer", "it does"
	if d := s.Upstream.Down; d != "" {
		silent, back = "Fridolin cannot ask "+host+" now ("+d+")", "it can"
	}
	uerr := e.pushUpstream(ctx, dir, env, s.Upstream, pushes)
	switch {
	case uerr == nil:
		for _, i := range forward {
			p.updates[i].Where = SentOn
		}
		return "Sent on to " + host + ".", nil
	case uerr.Code != CodeUnreachable:
		e.forget(s.Name) // so that the fetch after it looks there
		return "", fmt.Errorf("%s refused the push, so it was not kept here either: %s", host, uerr.Msg)
	}
	for _, r := range pushes {
		if zero(r.oid) || !strings.HasPrefix(r.ref, "refs/heads/") || r.ref == head {
			return "", fmt.Errorf("%s. Pushes to %s wait until %s, because someone may have changed it there: push another branch, or try again later", silent, shortRef(r.ref), back)
		}
	}
	for _, i := range forward {
		p.updates[i].Where = Waiting
	}
	return silent + ". The push is kept here and goes on once " + back + ".", nil
}

// finish notes, once git ended, what the original has now, and drops from
// updates what git did not do after all.
func (p *push) finish(ctx context.Context) error {
	e, s := p.e, p.op.Spec
	if p.refused || len(p.updates) == 0 {
		return nil
	}
	dir, err := e.dir(s.Name)
	if err != nil {
		return err
	}
	have, err := e.refs(ctx, dir, "refs/heads", "refs/tags")
	if err != nil {
		return err
	}
	before := maps.Clone(have)
	for _, u := range p.updates {
		before[u.Ref] = u.Old
		if zero(u.Old) {
			delete(before, u.Ref)
		}
	}
	cmds, err := e.ownMarks(ctx, dir, before, have)
	if err != nil {
		return err
	}
	for i, u := range p.updates {
		if u.Where == SentOn {
			switch {
			case zero(u.New):
				if p.seen[u.Ref] != "" {
					cmds = append(cmds, "delete "+s.Upstream.seen(u.Ref), "delete "+s.Upstream.agreed(u.Ref))
				}
			case have[u.Ref] == u.New:
				cmds = append(cmds, "update "+s.Upstream.seen(u.Ref)+" "+u.New, "update "+s.Upstream.agreed(u.Ref)+" "+u.New)
			default:
				// The original has it and this repository does not: the
				// next exchange, now due, brings it.
				e.forget(s.Name)
			}
		}
		if !zero(u.Old) && strings.HasPrefix(u.Ref, "refs/heads/") && (zero(u.New) || !e.contains(ctx, dir, u.Old, u.New)) {
			cmds = append(cmds, "update "+e.goneRef(u.Ref, u.Old)+" "+u.Old)
		}
		if zero(u.New) {
			if have[u.Ref] != "" {
				p.updates[i].Refused = "git did not remove it"
			}
		} else if have[u.Ref] != u.New {
			p.updates[i].Refused = "git did not take it"
		}
	}
	return e.updateRefs(ctx, dir, cmds)
}

// readUpdates reads the hook's input: "old new ref" lines.
func readUpdates(s string) ([]Update, error) {
	var out []Update
	for line := range strings.Lines(s) {
		f := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
		if len(f) != 3 || !oidRe.MatchString(f[0]) || !oidRe.MatchString(f[1]) || f[2] == "" {
			return nil, fmt.Errorf("git handed over an update that cannot be read: %q", line)
		}
		out = append(out, Update{Old: f[0], New: f[1], Ref: f[2]})
	}
	return out, nil
}

// shortRef is ref as people say it.
func shortRef(ref string) string {
	if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return b
	}
	if t, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return "the tag " + t
	}
	return ref
}

// goneRef keeps oid, the last commit of a branch that was removed or
// rewritten, for trashDays. The branch's slashes go, or the names of two
// branches could be in each other's way.
func (e *Engine) goneRef(ref, oid string) string {
	return gonePrefix + e.now().UTC().Format("20060102") + "/" + short(oid) + "-" + strings.ReplaceAll(strings.TrimPrefix(ref, "refs/heads/"), "/", "%2F")
}

// ownRef notes, for trashDays, that branch ref had oid, a commit of its
// own, when main moved onto it: what merged needs once the branch, and with
// it its reflog, is gone, or when both moved in one second.
func (e *Engine) ownRef(ref, oid string) string {
	return strings.Replace(e.goneRef(ref, oid), "/"+short(oid)+"-", "/"+short(oid)+ownMark+"-", 1)
}

// ownMark sets an ownRef apart from a goneRef: an abbreviated oid has no dot.
const ownMark = ".own"

// isOwnRef reports whether ref, a goneRef, is an ownRef.
func isOwnRef(ref string) bool {
	_, rest, _ := strings.Cut(strings.TrimPrefix(ref, gonePrefix), "/")
	oid, _, _ := strings.Cut(rest, "-")
	return strings.HasSuffix(oid, ownMark)
}

// ownMarks are the ownRefs for what the branches had, before or after a
// change of refs/heads, that main did not have before and has after. A
// main that is new moved onto nothing.
func (e *Engine) ownMarks(ctx context.Context, dir string, before, after map[string]string) ([]string, error) {
	head := e.head(ctx, dir)
	was, now := before[head], after[head]
	if was == "" || now == "" || was == now {
		return nil, nil
	}
	out, err := e.run(ctx, dir, nil, "rev-list", now, "^"+was, "--")
	if err != nil {
		return nil, err
	}
	reached := strings.Fields(out)
	cmds := map[string]bool{}
	for _, refs := range []map[string]string{before, after} {
		for ref, oid := range refs {
			if ref != head && strings.HasPrefix(ref, "refs/heads/") && slices.Contains(reached, oid) {
				cmds["update "+e.ownRef(ref, oid)+" "+oid] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(cmds)), nil
}

// gone reads a goneRef: the day and the branch.
func gone(ref string) (day, branch string, ok bool) {
	day, rest, _ := strings.Cut(strings.TrimPrefix(ref, gonePrefix), "/")
	_, branch, ok = strings.Cut(rest, "-")
	return day, strings.ReplaceAll(branch, "%2F", "/"), ok && strings.HasPrefix(ref, gonePrefix)
}

// head is the ref HEAD names, "" when it cannot be read.
func (e *Engine) head(ctx context.Context, dir string) string {
	out, err := e.run(ctx, dir, nil, "symbolic-ref", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// updateRefs runs cmds (git update-ref --stdin) in up to three
// transactions: what keeps a commit in refs/gone, then what removes refs,
// then the rest. A branch a can go as a branch a/b comes, but not in one.
// What belongs together, such as a branch and refs/agreed, is removed
// together or set together.
func (e *Engine) updateRefs(ctx context.Context, dir string, cmds []string) error {
	var keep, del, set []string
	for _, c := range cmds {
		switch {
		case strings.HasPrefix(c, "update "+gonePrefix):
			keep = append(keep, c)
		case strings.HasPrefix(c, "delete "):
			del = append(del, c)
		default:
			set = append(set, c)
		}
	}
	for _, part := range [][]string{keep, del, set} {
		if len(part) == 0 {
			continue
		}
		if _, err := e.runIn(ctx, dir, nil, strings.Join(part, "\n")+"\n", "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	return nil
}
