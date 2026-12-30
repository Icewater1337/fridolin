package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/backup"
	"github.com/Icewater1337/fridolin/internal/cloud"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/fsx"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/vault"
)

// Moving files to the cloud when a disk runs out (docs/DISK.md): with
// disk.move_files, a disk that lacks room after its cleanup gets some from
// the files nobody uses. Those in the data dir are the vault's own, which
// evicts more of them (vault.EvictFor). Those in the brain folders outside
// it (idle_files.go) go through a small vault for each folder, which knows
// only the files it moved: its index is core/moved/<brain>.db, its cold
// objects lie below movedPrefix in the same bucket. A file goes only once
// it has both its copies, in B2 and on Google Drive.

// movedPrefix is where the brain folders' moved files are in the cold tier
// and in the second store. The vault never has a file of its own there.
const movedPrefix = ".fridolin-vault/brains/"

const (
	// moveEvery spaces the rounds, and moveMost bounds one.
	moveEvery = 24 * time.Hour
	moveMost  = 5_000_000_000
	// moveHotIdle is how long a vault file is unused before a full disk
	// sends it cold ahead of the vault's own policy.
	moveHotIdle = 14 * 24 * time.Hour
	// moveNewsFrom is what a round moves for the owner to hear of it, but
	// for the first, which they always do.
	moveNewsFrom = 100_000_000
)

// movedNoteName is the list of the moved files at the top of a brain
// folder, for the people who open it: .cold.json is hidden.
const movedNoteName = "Files in the cloud.md"

// movedStatus is what lies in the cloud alone of the brain folders.
type movedStatus struct {
	Files int         `json:"files"`
	Bytes int64       `json:"bytes"`
	Last  *moveRecord `json:"last,omitempty"`
}

// moveRecord is one round of moving.
type moveRecord struct {
	At    time.Time `json:"at,omitzero"`
	Files int       `json:"files"`
	Bytes int64     `json:"bytes"`
	Error string    `json:"error,omitempty"`
}

// movedFolder is the vault of brain id's folder.
type movedFolder struct {
	id  string
	dir string
	v   *vault.Vault
}

// abs is the moved file rel's place on disk.
func (m *movedFolder) abs(rel string) string { return filepath.Join(m.dir, filepath.FromSlash(rel)) }

// movedFolder returns brain id's, opening it when files of it were moved
// before or create is set; else nil. An index that is gone, as on a core
// that just came to another machine, is made again from the cold tier.
func (s *vaultService) movedFolder(ctx context.Context, run *vaultRun, id, dir string, create bool) (*movedFolder, error) {
	run.movedMu.Lock()
	defer run.movedMu.Unlock()
	if m, known := run.moved[id]; known && (m == nil && !create || m != nil && m.dir == dir) {
		return m, nil
	}
	// A folder that is not there, such as one not mounted, is not made.
	if fi, err := os.Stat(dir); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("%s is no folder", dir)
	}
	db := filepath.Join(s.cfgs.Boot().Layout().Core(), "moved", id+".db")
	cold := cloud.Under(run.cold, movedPrefix+id)
	_, err := os.Stat(db)
	fresh := errors.Is(err, fs.ErrNotExist)
	rebuild := false
	if fresh {
		_, err := cold.Stat(ctx, vault.ManifestKey)
		switch {
		case err == nil:
			rebuild = true
		case !errors.Is(err, cloud.ErrNotFound):
			return nil, fmt.Errorf("asking the cold tier for the moved files of %s: %w", id, err)
		case !create:
			run.moved[id] = nil
			return nil, nil
		}
	}
	if _, err := config.EnsureDir(filepath.Dir(db)); err != nil {
		return nil, err
	}
	second := secondStoreOf(run.b)
	v, err := vault.New(vault.Options{Root: dir, DBPath: db, Store: cold, OnDemand: true, NeedSecond: true, FreeSpace: freeSpace, Logger: s.log,
		Second: func() (cloud.ObjectStore, error) {
			st, err := second()
			if err != nil || st == nil {
				return nil, err
			}
			return cloud.Under(st, movedPrefix+id), nil
		}})
	if err != nil {
		return nil, err
	}
	if rebuild {
		if _, err := v.Rebuild(ctx); err != nil {
			// Without its rows it would forget what was moved.
			return nil, errors.Join(fmt.Errorf("reading what was moved of %s: %w", id, err), v.Close(), os.Remove(db))
		}
	}
	m := &movedFolder{id: id, dir: dir, v: v}
	run.moved[id] = m
	run.movedOpen = append(run.movedOpen, v)
	return m, nil
}

// movedFolders are those of the brains ids, nil for all, that have files
// moved.
func (s *vaultService) movedFolders(ctx context.Context, run *vaultRun, ids []string) []*movedFolder {
	var out []*movedFolder
	dirs := s.currentLayout().absBrainDirs
	for _, id := range slices.Sorted(maps.Keys(dirs)) {
		if ids != nil && !slices.Contains(ids, id) {
			continue
		}
		m, err := s.movedFolder(ctx, run, id, dirs[id], false)
		if err != nil {
			s.log.Warn("vault: the moved files of a brain folder", "brain", id, "err", err)
		} else if m != nil {
			out = append(out, m)
		}
	}
	return out
}

// movedFile finds the moved file at p, an absolute path or one in the
// folder of the brain own, among those of the brains ids (nil for all).
// It is nil for a file that is on disk or none of theirs.
func (s *vaultService) movedFile(ctx context.Context, run *vaultRun, ids []string, own, p string) (*movedFolder, string) {
	for _, m := range s.movedFolders(ctx, run, ids) {
		rel, ok := m.rel(own, p)
		if !ok {
			continue
		}
		if e, err := m.v.Stat(ctx, rel); err == nil && e.Tier == vault.TierCold {
			return m, rel
		}
	}
	return nil, ""
}

// rel is p in m's folder: an absolute path, or for the folder of the brain
// own one in it.
func (m *movedFolder) rel(own, p string) (string, bool) {
	if !filepath.IsAbs(p) {
		if m.id != own {
			return "", false
		}
		p = m.abs(p)
	}
	for _, dir := range []string{m.dir, fsx.Resolve(m.dir)} {
		if r, err := filepath.Rel(dir, filepath.Clean(p)); err == nil && filepath.IsLocal(r) {
			return strings.TrimPrefix(filepath.ToSlash(r), "./"), true
		}
	}
	return "", false
}

// getMoved brings a moved file back to its place.
func (s *vaultService) getMoved(ctx context.Context, run *vaultRun, m *movedFolder, rel string, opts vault.GetOptions) (string, error) {
	p, err := m.v.Get(ctx, rel, opts)
	if err != nil {
		return "", err
	}
	s.noteMoved(ctx, run, m)
	return p, nil
}

// movedIn lists what list finds in the folders of the brains ids, each by
// its place on disk, of the files that are in the cloud alone.
func (s *vaultService) movedIn(ctx context.Context, run *vaultRun, ids []string, list func(*movedFolder) ([]vault.Entry, error)) ([]vault.Entry, error) {
	var out []vault.Entry
	for _, m := range s.movedFolders(ctx, run, ids) {
		entries, err := list(m)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir || e.Tier == vault.TierCold {
				e.Path = m.abs(e.Path)
				out = append(out, e)
			}
		}
	}
	return out, nil
}

// movedExcludes are brain id's moved files as patterns of its Drive
// backup, which then neither takes them for deleted nor deletes its copies.
func (s *vaultService) movedExcludes(ctx context.Context, id string) []string {
	_, run, err := s.vault()
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range s.movedFolders(ctx, run, []string{id}) {
		files, err := m.v.ColdFiles(ctx)
		if err != nil {
			s.log.Warn("vault: reading what was moved", "brain", id, "err", err)
		}
		for _, f := range files {
			out = append(out, "/"+backup.Literal(f.Path))
		}
	}
	return out
}

// freeUp makes room by sending unused files to the cloud, in the
// background: hot bytes of the vault's own files, and folders bytes of
// the brain folders that on names.
func (s *vaultService) freeUp(hot, folders int64, on func(dir string) bool) {
	s.mu.Lock()
	m := s.status.Moved
	s.mu.Unlock()
	if m != nil && m.Last != nil && time.Since(m.Last.At) < moveEvery || hot <= 0 && folders <= 0 {
		return
	}
	err := s.startJob("move", func(ctx context.Context, run *vaultRun) error {
		rec := &moveRecord{At: time.Now().UTC()}
		var errs []error
		if hot > 0 {
			rep, err := run.v.EvictFor(ctx, min(hot, moveMost), moveHotIdle)
			s.recordEvict(ctx, rep, err)
			errs = append(errs, err)
		}
		var from map[string]int
		if folders > 0 {
			var err error
			from, err = s.moveIdle(ctx, run, min(folders, moveMost), on, rec)
			errs = append(errs, err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := errors.Join(errs...); err != nil && rec.Error == "" {
			rec.Error = err.Error()
		}
		s.mu.Lock()
		first := s.status.Moved == nil || s.status.Moved.Last == nil || s.status.Moved.Files == 0
		s.mu.Unlock()
		s.countMoved(ctx, run, rec)
		if rec.Files > 0 && (first || rec.Bytes >= moveNewsFrom) {
			s.tellOwner(outboundmsg.FilesMoved(slices.Sorted(maps.Keys(from)), rec.Files, disk.Size(uint64(rec.Bytes)), movedNoteName))
		}
		return nil
	})
	if err != nil {
		s.log.Info("vault: no files moved to the cloud now", "err", err)
	}
}

// moveIdle moves unused files of the brain folders until need bytes went,
// adds them to rec, and returns how many went by brain.
func (s *vaultService) moveIdle(ctx context.Context, run *vaultRun, need int64, on func(string) bool, rec *moveRecord) (map[string]int, error) {
	files, err := s.idleFiles(ctx, time.Now(), on)
	if err != nil {
		return nil, err
	}
	byBrain := map[string][]string{}
	for _, f := range files {
		if need <= 0 {
			break
		}
		need -= f.size
		byBrain[f.brain] = append(byBrain[f.brain], f.rel)
	}
	from := map[string]int{}
	dirs := s.currentLayout().absBrainDirs
	for _, id := range slices.Sorted(maps.Keys(byBrain)) {
		m, err := s.movedFolder(ctx, run, id, dirs[id], true)
		if err != nil {
			return from, err
		}
		rep, err := m.v.EvictPaths(ctx, byBrain[id], vault.ReasonDisk)
		for _, e := range rep.Evicted {
			rec.Files++
			rec.Bytes += e.Size
			from[id]++
		}
		for _, why := range []map[string]string{rep.NoSecond, rep.Failed} {
			for _, p := range slices.Sorted(maps.Keys(why)) {
				s.log.Warn("vault: a file stays on disk", "brain", id, "path", p, "err", why[p])
				rec.Error = cmp.Or(rec.Error, p+" stays on disk: "+why[p])
			}
		}
		if len(rep.Evicted) > 0 {
			s.log.Info("vault: moved unused files to the cloud", "brain", id, "files", len(rep.Evicted))
			err = errors.Join(err, m.v.FlushManifest(ctx, true))
			s.noteMoved(ctx, run, m)
		}
		if err != nil {
			return from, err
		}
	}
	return from, nil
}

// noteMoved writes the list of m's moved files into its folder, and takes
// it away once all are back.
func (s *vaultService) noteMoved(ctx context.Context, run *vaultRun, m *movedFolder) {
	files, err := m.v.ColdFiles(ctx)
	if err == nil {
		file := filepath.Join(m.dir, movedNoteName)
		if len(files) == 0 {
			if err = os.Remove(file); errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		} else {
			lines := make([]outboundmsg.MovedFile, 0, len(files))
			for _, f := range files {
				lines = append(lines, outboundmsg.MovedFile{Path: f.Path, Size: disk.Size(uint64(max(f.Size, 0))), Changed: f.ModTime.Format("2006-01-02")})
			}
			err = fsx.WriteFileAtomic(file, []byte(outboundmsg.MovedNote(lines)), 0o600, false)
		}
	}
	if err != nil && ctx.Err() == nil {
		s.log.Warn("vault: the list of moved files", "brain", m.id, "err", err)
	}
	s.countMoved(ctx, run, nil)
}

// countMoved brings the status's numbers up to date; rec is the round that
// just ended, nil for none.
func (s *vaultService) countMoved(ctx context.Context, run *vaultRun, rec *moveRecord) {
	st := &movedStatus{Last: rec}
	for _, m := range s.movedFolders(ctx, run, nil) {
		files, err := m.v.ColdFiles(ctx)
		if err != nil {
			s.log.Warn("vault: counting the moved files", "brain", m.id, "err", err)
		}
		for _, f := range files {
			st.Files++
			st.Bytes += f.Size
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.status.Moved; old != nil && rec == nil {
		st.Last = old.Last
	}
	if st.Files == 0 && st.Last == nil {
		st = nil
	}
	s.status.Moved = st
	s.saveLocked()
}

// leftOut returns what reports whether a snapshot taken with excludes
// lacks file on purpose: it was told to leave it out, or the file was
// moved to the cloud (vaultLayout.leftOutBy).
func (s *vaultService) leftOut(ctx context.Context, excludes []string) func(file string) bool {
	excluded := s.currentLayout().leftOutBy(excludes)
	_, run, err := s.vault()
	if err != nil {
		return excluded
	}
	// Asked only when files are missing, and then about each.
	moved := sync.OnceValue(func() map[string]bool {
		out := map[string]bool{}
		for _, m := range s.movedFolders(ctx, run, nil) {
			files, err := m.v.ColdFiles(ctx)
			if err != nil {
				s.log.Warn("vault: reading what was moved", "brain", m.id, "err", err)
			}
			for _, f := range files {
				out[m.abs(f.Path)] = true
			}
		}
		return out
	})
	return func(file string) bool { return excluded(file) || moved()[filepath.FromSlash(file)] }
}

// moveFiles has the vault make room on v, whose cleanup c left it short of
// some, as disk.move_files allows. A dry run lists all that could go.
func (d *diskService) moveFiles(ctx context.Context, now time.Time, v disk.Volume, c *disk.Cleanup, dry bool) {
	vs := d.b.vault
	if !d.b.cfgs.Get().Disk.MoveFiles || !v.Core || !vs.Running() {
		return
	}
	on := func(dir string) bool {
		total, free, err := d.space(dir)
		return err == nil && disk.SameSize(v.Space, disk.Space{Total: total, Free: free})
	}
	if dry {
		files, err := vs.idleFiles(ctx, now, on)
		if err != nil {
			c.Items = append(c.Items, disk.Item{What: "unused files, to the cloud", Cloud: true, Error: err.Error()})
			return
		}
		bytes := map[string]uint64{}
		for _, f := range files {
			bytes[f.brain] += uint64(f.size)
		}
		_, count := idleSum(files)
		for _, id := range slices.Sorted(maps.Keys(count)) {
			c.Items = append(c.Items, disk.Item{What: fmt.Sprintf("%d files of brain %s nobody used for 60 days, to the cloud", count[id], id), Bytes: bytes[id], Cloud: true})
		}
		return
	}
	goal, free := v.Limits.Goal(), cmp.Or(c.Free, v.Free)
	if free >= goal {
		return
	}
	need := int64(min(goal-free, math.MaxInt64))
	hot := int64(0)
	if v.Data {
		hot = need
	}
	vs.freeUp(hot, need, on)
}
