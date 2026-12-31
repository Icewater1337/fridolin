package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/Icewater1337/fridolin/internal/diskclean"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/platform"
	"github.com/Icewater1337/fridolin/internal/usedfiles"
)

// disk-clean (docs/DISK.md): the core asks for a cleanup of the disk, and
// what goes is internal/diskclean's list. One cleanup at a time. It also
// asks which of its files the owner's own sessions used, before any moves
// to the cloud.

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
	return &nodeproto.DiskCleanCap{Sessions: a.OwnerSessions != nil}
}

func (a *Agent) diskCleanCall(ctx context.Context, method string, params json.RawMessage) (any, *nodeproto.Error) {
	if a.DiskMachine == nil {
		return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "this node does not clean up")
	}
	if method == nodeproto.MethodDiskSessions {
		return a.diskSessions(ctx, params) // it only reads, also while a cleanup runs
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

// brainBelow reports whether dir is a brain folder below home. It says no
// to every other folder, there or not, so that the core cannot find out
// with it what else the machine holds.
func brainBelow(home, dir string) bool {
	rel, err := filepath.Rel(home, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return false
	}
	defer root.Close()
	fi, err := root.Stat(filepath.Join(rel, "brain.json"))
	return err == nil && fi.Mode().IsRegular()
}

// diskSessions answers which of the names the core asks about the owner's
// own sessions used. The log has how many, not which.
func (a *Agent) diskSessions(ctx context.Context, params json.RawMessage) (any, *nodeproto.Error) {
	var p nodeproto.DiskSessionsParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeBadRequest, "%s params: %v", nodeproto.MethodDiskSessions, err)
	}
	if a.OwnerSessions == nil {
		return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "this node does not read its owner's sessions")
	}
	if p.Since.IsZero() || len(p.Folders) == 0 {
		return nil, nodeproto.Errorf(nodeproto.CodeBadRequest, "%s needs since and folders", nodeproto.MethodDiskSessions)
	}
	for _, dir := range p.Folders {
		if !brainBelow(a.DiskMachine.Home, dir) {
			return nil, nodeproto.Errorf(nodeproto.CodeNotFound, "%s is no brain folder below the home folder on this machine, so its sessions say nothing about the files there", dir)
		}
	}
	for _, name := range p.Names {
		if !usedfiles.Kind(name) {
			// "Not used" would be a guess.
			return nil, nodeproto.Errorf(nodeproto.CodeUnsupported, "this node's version does not look for files like %q; update it", filepath.Ext(name))
		}
	}
	used, err := a.OwnerSessions(ctx, p.Since)
	if err != nil {
		return nil, nodeproto.Errorf(nodeproto.CodeFailed, "reading the owner's sessions: %v", err)
	}
	res := nodeproto.DiskSessionsResult{Used: []string{}}
	for _, name := range p.Names {
		if used[usedfiles.Word(name)] {
			res.Used = append(res.Used, name)
		}
	}
	a.logf("node: disk-clean: the owner's sessions used %d of %d files the core asked about", len(res.Used), len(p.Names))
	return res, nil
}
