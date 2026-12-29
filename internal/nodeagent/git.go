package nodeagent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/gitrepo"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/platform"
)

// The git server's repositories on this node (docs/GITSERVER.md): the core
// sends operations, internal/gitrepo does them in the state dir's git
// folder. What the core says about a repository, its original's token
// among it, stays in memory for as long as the operation runs.

const (
	// gitWait is how long a git.read waits for something to come, and a
	// git.write for the operation to take what came before.
	gitWait = 10 * time.Second
	// gitIdle ends a session the core has not asked about for this long.
	gitIdle = 3 * time.Minute
	// gitTrashEvery is how often the trash is looked through.
	gitTrashEvery = 24 * time.Hour
)

// gitTrash empties the old trash of the git folder, by itself: a node the
// repositories moved away from hears nothing of them any more.
func (a *Agent) gitTrash(ctx context.Context) {
	if a.Dir == "" {
		return
	}
	for {
		if err := gitrepo.EmptyTrash(filepath.Join(a.Dir, "git"), time.Now()); err != nil {
			a.logf("node: the git server's trash: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(gitTrashEvery):
		}
	}
}

// gitHost is the agent's git-host part.
type gitHost struct {
	mu       sync.Mutex
	engine   *gitrepo.Engine
	sessions map[string]*gitSession

	once    sync.Once
	version string
}

// gitHostDeclared is git-host where git is and the owner did not say no.
func (a *Agent) gitHostDeclared() *nodeproto.GitHostCap {
	if a.Dir == "" || a.Config.GitHost != nil && !*a.Config.GitHost {
		return nil
	}
	a.git.once.Do(func() {
		git, err := platform.LookPath("git")
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		v, err := gitrepo.Version(ctx, git)
		if err != nil {
			a.logf("node: no git-host: %v", err)
			return
		}
		a.git.version = v
	})
	if a.git.version == "" {
		return nil
	}
	return &nodeproto.GitHostCap{Version: a.git.version}
}

// gitSession is one operation while it runs.
type gitSession struct {
	cancel context.CancelFunc
	in     *io.PipeWriter
	pieces chan nodeproto.GitWriteParams

	mu    sync.Mutex
	used  time.Time
	buf   []byte
	done  bool
	res   json.RawMessage
	err   json.RawMessage
	news  chan struct{} // something for a reader
	space chan struct{} // the reader made room
}

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// Write keeps what the operation says for the next git.read, a piece at
// most.
func (s *gitSession) Write(ctx context.Context, p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		s.mu.Lock()
		k := min(len(p), nodeproto.GitPiece-len(s.buf))
		s.buf = append(s.buf, p[:k]...)
		s.mu.Unlock()
		p, n = p[k:], n+k
		poke(s.news)
		if len(p) > 0 {
			select {
			case <-s.space:
			case <-ctx.Done():
				return n, ctx.Err()
			}
		}
	}
	return n, nil
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// gitCall serves a git.* method.
func (a *Agent) gitCall(ctx context.Context, method string, raw json.RawMessage) (any, *nodeproto.Error) {
	bad := func(err error) *nodeproto.Error {
		return nodeproto.Errorf(nodeproto.CodeBadRequest, "%s params: %v", method, err)
	}
	if method == nodeproto.MethodGitOpen {
		var p nodeproto.GitOpenParams
		var op gitrepo.Op
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, bad(err)
		}
		if err := json.Unmarshal(p.Op, &op); err != nil {
			return nil, bad(err)
		}
		return a.gitOpen(ctx, op)
	}
	var p nodeproto.GitWriteParams // and GitSession, which is part of it
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, bad(err)
	}
	a.git.mu.Lock()
	s := a.git.sessions[p.ID]
	a.git.mu.Unlock()
	if s == nil {
		if method == nodeproto.MethodGitClose {
			return struct{}{}, nil
		}
		return nil, nodeproto.Errorf(nodeproto.CodeNotFound, "the git session is over")
	}
	s.mu.Lock()
	s.used = time.Now()
	s.mu.Unlock()
	switch method {
	case nodeproto.MethodGitWrite:
		t := time.NewTimer(gitWait)
		defer t.Stop()
		select {
		case s.pieces <- p:
			return nodeproto.GitWriteResult{}, nil
		case <-t.C:
			return nodeproto.GitWriteResult{Busy: true}, nil
		case <-ctx.Done():
			return nil, nodeproto.Errorf(nodeproto.CodeUnavailable, "%v", ctx.Err())
		}
	case nodeproto.MethodGitRead:
		return a.gitRead(ctx, p.ID, s), nil
	case nodeproto.MethodGitClose:
		s.cancel()
		a.gitForget(p.ID)
		return struct{}{}, nil
	}
	return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "no method %q", method)
}

func (a *Agent) gitForget(id string) {
	a.git.mu.Lock()
	defer a.git.mu.Unlock()
	delete(a.git.sessions, id)
}

// gitRead is the next piece; the last one ends the session.
func (a *Agent) gitRead(ctx context.Context, id string, s *gitSession) nodeproto.GitReadResult {
	t := time.NewTimer(gitWait)
	defer t.Stop()
	for {
		s.mu.Lock()
		if len(s.buf) > 0 || s.done {
			out := nodeproto.GitReadResult{Data: s.buf, Done: s.done, Result: s.res, Error: s.err}
			s.buf = nil
			s.mu.Unlock()
			poke(s.space)
			if out.Done {
				a.gitForget(id)
			}
			return out
		}
		s.mu.Unlock()
		select {
		case <-s.news:
		case <-t.C:
			return nodeproto.GitReadResult{}
		case <-ctx.Done():
			return nodeproto.GitReadResult{}
		}
	}
}

// gitOpen starts op. It lives as long as the core's connection does, and
// asks about it (ctx is the connection's).
func (a *Agent) gitOpen(ctx context.Context, op gitrepo.Op) (any, *nodeproto.Error) {
	a.git.mu.Lock()
	defer a.git.mu.Unlock()
	if a.git.engine == nil {
		e, err := gitrepo.New(gitrepo.Options{Root: filepath.Join(a.Dir, "git"), Logf: a.logf})
		if err != nil {
			return nil, nodeproto.Errorf(nodeproto.CodeFailed, "%v", err)
		}
		a.git.engine = e
	}
	if len(a.git.sessions) >= 4*nodeproto.GitSessions {
		return nil, nodeproto.Errorf(nodeproto.CodeUnavailable, "too many git operations at once")
	}
	engine := a.git.engine
	ctx, cancel := context.WithCancel(ctx)
	in, w := io.Pipe()
	s := &gitSession{cancel: cancel, in: w, pieces: make(chan nodeproto.GitWriteParams, 1), used: time.Now(), news: make(chan struct{}, 1), space: make(chan struct{}, 1)}
	id := strings.ToLower(rand.Text())
	if a.git.sessions == nil {
		a.git.sessions = map[string]*gitSession{}
	}
	a.git.sessions[id] = s
	go s.feed(ctx)
	go func() {
		defer cancel()
		go s.watch(ctx, cancel)
		res, err := engine.Do(ctx, op, in, writerFunc(func(p []byte) (int, error) { return s.Write(ctx, p) }))
		_ = in.Close()
		s.mu.Lock()
		if err != nil {
			s.err, _ = json.Marshal(gitrepo.AsError(err))
		}
		s.res, _ = json.Marshal(res)
		s.done = true
		s.mu.Unlock()
		poke(s.news)
		// A core that never asks for the end does not keep it for ever.
		time.AfterFunc(gitIdle, func() { a.gitForget(id) })
	}()
	return nodeproto.GitSession{ID: id}, nil
}

// feed hands the pieces to the operation, in order.
func (s *gitSession) feed(ctx context.Context) {
	for {
		select {
		case p := <-s.pieces:
			// A failed write is an operation that wants no more: what
			// still comes is dropped.
			_, _ = s.in.Write(p.Data)
			if p.EOF {
				_ = s.in.Close()
				return
			}
		case <-ctx.Done():
			_ = s.in.CloseWithError(context.Cause(ctx))
			return
		}
	}
}

// watch ends the session once the core stopped asking about it.
func (s *gitSession) watch(ctx context.Context, cancel context.CancelFunc) {
	t := time.NewTicker(gitIdle / 6)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.mu.Lock()
			idle := time.Since(s.used) > gitIdle
			s.mu.Unlock()
			if idle {
				cancel()
				return
			}
		}
	}
}
