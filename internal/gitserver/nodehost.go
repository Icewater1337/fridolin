package gitserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/Icewater1337/fridolin/internal/gitrepo"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// Host is a machine that holds the repositories: the core's own
// gitrepo.Engine, or a node (NodeHost).
type Host interface {
	Do(ctx context.Context, op gitrepo.Op, in io.Reader, out io.Writer) (gitrepo.Result, error)
}

// NodeHost runs the operations on a node, through the connection it holds
// (nodeproto.GitMethods).
type NodeHost struct {
	call  func(ctx context.Context, method string, params, out any) error
	slots chan struct{}
}

// NewNodeHost is the host behind call, which calls a method of one node.
func NewNodeHost(call func(ctx context.Context, method string, params, out any) error) *NodeHost {
	return &NodeHost{call: call, slots: make(chan struct{}, nodeproto.GitSessions)}
}

// nodeError is a call that failed, as an error of the operation: a node
// that is away is CodeOffline.
func nodeError(err error) error {
	if ne, ok := errors.AsType[*nodeproto.Error](err); ok {
		if ne.Code == nodeproto.CodeUnavailable || ne.Code == nodeproto.CodeTimeout {
			return &gitrepo.Error{Code: CodeOffline, Msg: ne.Message}
		}
		return &gitrepo.Error{Code: gitrepo.CodeFailed, Msg: ne.Message}
	}
	return err
}

// Do does op on the node.
func (h *NodeHost) Do(ctx context.Context, op gitrepo.Op, in io.Reader, out io.Writer) (gitrepo.Result, error) {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	case <-ctx.Done():
		return gitrepo.Result{}, ctx.Err()
	}
	raw, err := json.Marshal(op)
	if err != nil {
		return gitrepo.Result{}, err
	}
	var s nodeproto.GitSession
	if err := h.call(ctx, nodeproto.MethodGitOpen, nodeproto.GitOpenParams{Op: raw}, &s); err != nil {
		return gitrepo.Result{}, nodeError(err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	over := false
	defer func() {
		if !over {
			// Halfway: the node stops what it does.
			cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer ccancel()
			_ = h.call(cctx, nodeproto.MethodGitClose, s, nil)
		}
	}()
	go h.send(ctx, cancel, s.ID, in)
	for {
		var r nodeproto.GitReadResult
		if err := h.call(ctx, nodeproto.MethodGitRead, s, &r); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return gitrepo.Result{}, cause
			}
			return gitrepo.Result{}, nodeError(err)
		}
		if len(r.Data) > 0 && out != nil {
			if _, err := out.Write(r.Data); err != nil {
				return gitrepo.Result{}, err
			}
		}
		if !r.Done {
			continue
		}
		over = true
		var res gitrepo.Result
		if len(r.Result) > 0 {
			if err := json.Unmarshal(r.Result, &res); err != nil {
				return res, err
			}
		}
		if len(r.Error) > 0 {
			var e gitrepo.Error
			if err := json.Unmarshal(r.Error, &e); err != nil {
				return res, err
			}
			return res, &e
		}
		return res, nil
	}
}

// send hands in over in pieces. An in that breaks off ends the operation:
// the node must not take half of it for all.
func (h *NodeHost) send(ctx context.Context, cancel context.CancelCauseFunc, id string, in io.Reader) {
	if in == nil {
		in = eofReader{}
	}
	buf := make([]byte, nodeproto.GitPiece)
	for {
		n, err := io.ReadFull(in, buf)
		eof := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !eof {
			cancel(err)
			return
		}
		for {
			var r nodeproto.GitWriteResult
			if err := h.call(ctx, nodeproto.MethodGitWrite, nodeproto.GitWriteParams{ID: id, Data: buf[:n], EOF: eof}, &r); err != nil {
				if ne, ok := errors.AsType[*nodeproto.Error](err); ok && ne.Code == nodeproto.CodeNotFound {
					return // the operation ended without the rest
				}
				cancel(nodeError(err))
				return
			}
			if !r.Busy {
				break
			}
		}
		if eof {
			return
		}
	}
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }
