package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/Icewater1337/fridolin/internal/diskclean"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/platform"
)

// disk-clean (docs/DISK.md): the core asks for a cleanup of the disk, and
// what goes is internal/diskclean's list. One call at a time.

// diskCleaner is the agent's disk-clean part.
type diskCleaner struct {
	busy sync.Mutex
}

// diskCleanDeclared is disk-clean unless the owner said no, on a machine
// `node run` found to clean. A box holds nothing to clean but its own
// volumes.
func (a *Agent) diskCleanDeclared() *nodeproto.DiskCleanCap {
	if a.DiskMachine == nil || a.Config.Box != nil || a.Config.DiskClean != nil && !*a.Config.DiskClean {
		return nil
	}
	return &nodeproto.DiskCleanCap{}
}

func (a *Agent) diskCleanCall(ctx context.Context, method string, params json.RawMessage) (any, *nodeproto.Error) {
	if a.DiskMachine == nil {
		return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "this node does not clean up")
	}
	if !a.disk.busy.TryLock() {
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "a cleanup is running on this node already")
	}
	defer a.disk.busy.Unlock()
	m := *a.DiskMachine
	free := func() uint64 {
		n, _ := platform.FreeBytes(a.Dir)
		return n
	}
	switch method {
	case nodeproto.MethodDiskClean:
		var p nodeproto.DiskCleanParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, nodeproto.Errorf(nodeproto.CodeBadRequest, "%s params: %v", method, err)
		}
		items := m.Clean(ctx, p)
		for _, it := range items {
			a.logf("node: disk-clean (all %v, dry run %v): %s, %d bytes %s", p.All, p.DryRun, it.What, it.Bytes, it.Error)
		}
		return nodeproto.DiskCleanResult{Items: items, Free: free()}, nil
	case nodeproto.MethodDiskFolders:
		folders, err := m.Folders(ctx)
		if err != nil {
			return nil, nodeproto.Errorf(nodeproto.CodeFailed, "looking for build folders: %v", err)
		}
		return nodeproto.DiskFoldersResult{Folders: folders}, nil
	case nodeproto.MethodDiskRemove:
		var p nodeproto.DiskRemoveParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, nodeproto.Errorf(nodeproto.CodeBadRequest, "%s params: %v", method, err)
		}
		n, err := m.Remove(ctx, p.Path)
		if err != nil {
			code := nodeproto.CodeFailed
			if errors.Is(err, diskclean.ErrNotAFolder) {
				code = nodeproto.CodeDenied
			}
			return nil, nodeproto.Errorf(code, "%v", err)
		}
		a.logf("node: disk-clean: removed %s, %d bytes", p.Path, n)
		return nodeproto.DiskRemoveResult{Bytes: n, Free: free()}, nil
	}
	return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "no method %q", method)
}
