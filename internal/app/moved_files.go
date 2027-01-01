package app

import (
	"bytes"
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

	"golang.org/x/text/unicode/norm"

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

// movedDirName is the folder of the indexes in core/.
const movedDirName = "moved"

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
	// moveMostFailed ends a round in which so many files in a row did not
	// go: then it is not the files.
	moveMostFailed = 20
)

// movedNoteName is the list of the moved files at the top of a brain
// folder, for the people who open it: .cold.json is hidden.
const movedNoteName = "Files in the cloud.md"

// movedStatus is what lies in the cloud alone of the brain folders.
type movedStatus struct {
	Files int         `json:"files"`
	Bytes int64       `json:"bytes"`
	Last  *moveRecord `json:"last,omitempty"`
	// Disks are the disks a round moved files from in the last moveEvery:
	// what spaces the rounds, across restarts. Never nil once written
	// ("[]"), so that a missing one tells a status from before it (#1204).
	Disks []movedDisk `json:"disks"`
}

// movedDisk is a disk a round moved files from, and when: enough of its
// disk.Volume for Volume.Was to know it again under another ID.
type movedDisk struct {
	ID    string    `json:"id"`
	Core  bool      `json:"core,omitempty"`
	Total uint64    `json:"total,omitempty"`
	At    time.Time `json:"at"`
}

func (d movedDisk) volume() disk.Volume {
	return disk.Volume{ID: d.ID, Core: d.Core, Space: disk.Space{Total: d.Total}}
}

// movedLately reports whether a round moved files from vol in the last
// moveEvery; the caller holds mu.
func (s *vaultService) movedLately(vol disk.Volume) bool {
	m := s.status.Moved
	if m == nil {
		return false
	}
	if m.Disks == nil {
		// Saved before the rounds were kept by disk: a round of the last
		// moveEvery may have been on any.
		return m.Last != nil && time.Since(m.Last.At) < moveEvery
	}
	return slices.ContainsFunc(m.Disks, func(d movedDisk) bool { return vol.Was(d.volume()) && time.Since(d.At) < moveEvery })
}

// movedDisks are old with vol moved from at: the ones of the last
// moveEvery, never nil.
func movedDisks(old []movedDisk, vol disk.Volume, at time.Time) []movedDisk {
	out := []movedDisk{{ID: vol.ID, Core: vol.Core, Total: vol.Total, At: at}}
	for _, d := range old {
		if !vol.Was(d.volume()) && time.Since(d.At) < moveEvery {
			out = append(out, d)
		}
	}
	return out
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
// before or create is set; else nil. The cold tier knows them too, in its
// manifest: an index that lacks some of those, because it is new, came back
// from an old backup or was not made to the end, is made again from there.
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
	db := s.movedIndex(id)
	cold := cloud.Under(run.cold, movedPrefix+id)
	if _, err := os.Stat(db); errors.Is(err, fs.ErrNotExist) && !create {
		if _, err := cold.Stat(ctx, vault.ManifestKey); errors.Is(err, cloud.ErrNotFound) {
			run.moved[id] = nil
			return nil, nil
		} else if err != nil {
			return nil, fmt.Errorf("asking the cold tier for the moved files of %s: %w", id, err)
		}
	}
	if _, err := config.EnsureDir(filepath.Dir(db)); err != nil {
		return nil, err
	}
	second := secondStoreOf(run.b)
	v, err := vault.New(vault.Options{Root: dir, DBPath: db, Store: cold, OnDemand: true, NeedSecond: true, FreeSpace: freeSpace, Logger: s.log,
		ManifestEvery: vaultManifestEvery,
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
	behind, empty, err := v.Behind(ctx)
	if behind {
		_, err = v.Rebuild(ctx)
	}
	if err != nil {
		err = fmt.Errorf("reading what was moved of %s: %w", id, err)
		if behind || empty || create {
			// It would not know all that was moved, and a move would then
			// write a manifest without the rest.
			return nil, errors.Join(err, v.Close())
		}
		// The cold tier is out of reach. The index still says what lies
		// there; the next caller asks again.
		s.log.Warn("vault: the index of moved files could not be compared with the cold tier", "brain", id, "err", err)
		run.movedOpen = append(run.movedOpen, v)
		return &movedFolder{id: id, dir: dir, v: v}, nil
	}
	m := &movedFolder{id: id, dir: dir, v: v}
	run.moved[id] = m
	run.movedOpen = append(run.movedOpen, v)
	return m, nil
}

// movedIndex is the index of brain id's moved files.
func (s *vaultService) movedIndex(id string) string {
	return filepath.Join(s.cfgs.Boot().Layout().Core(), movedDirName, id+".db")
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
		files, err := m.v.ColdFiles(ctx)
		if err != nil {
			s.log.Warn("vault: reading what was moved", "brain", m.id, "err", err)
		}
		if rel, ok := sameName(files, rel); ok {
			return m, rel
		}
	}
	return nil, ""
}

// movedAt finds the file at the absolute path p that was ever moved and
// still has its copies, whether or not it is back, or the folder at p that
// has such files.
func (s *vaultService) movedAt(ctx context.Context, run *vaultRun, p string) (*movedFolder, string) {
	for _, m := range s.movedFolders(ctx, run, nil) {
		rel, ok := m.rel("", p)
		if !ok {
			continue
		}
		files, err := m.v.Entries(ctx)
		if err != nil {
			s.log.Warn("vault: reading what was moved", "brain", m.id, "err", err)
			continue
		}
		if name, ok := sameName(files, rel); ok {
			return m, name
		}
		if slices.ContainsFunc(files, func(f vault.Entry) bool { return rel == "." || strings.HasPrefix(f.Path, rel+"/") }) {
			return m, rel
		}
	}
	return nil, ""
}

// sameName finds rel among files as the Mac's file system would: exactly,
// or else in another spelling of its accents or in another case, when only
// one file answers to that.
func sameName(files []vault.Entry, rel string) (string, bool) {
	found, n := "", 0
	for _, f := range files {
		if f.Path == rel {
			return rel, true
		}
		if foldPath(f.Path) == foldPath(rel) {
			found, n = f.Path, n+1
		}
	}
	return found, n == 1
}

func foldPath(p string) string { return strings.ToLower(norm.NFC.String(p)) }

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
		if r, err := filepath.Rel(foldPath(dir), foldPath(filepath.Clean(p))); err == nil && filepath.IsLocal(r) {
			return filepath.ToSlash(r), true // sameName finds the file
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
		if err := m.v.Settle(ctx); err != nil {
			return nil, err
		}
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

// movedExcludes are the moved files of brain id, whose folder is dir, as
// patterns of its Drive backup, which then neither takes them for deleted
// nor deletes its copies. known is false when it cannot be told which files
// were moved. The vault need not run for it.
func (s *vaultService) movedExcludes(ctx context.Context, id, dir string) (patterns []string, known bool) {
	files, err := s.movedNow(ctx, id, dir)
	if err != nil {
		s.log.Warn("vault: what was moved is not known, so the Drive backup deletes nothing", "brain", id, "err", err)
		return nil, false
	}
	for _, f := range files {
		patterns = append(patterns, "/"+backup.Literal(f.Path))
	}
	return patterns, true
}

// movedNow lists brain id's moved files: from its vault, or from the index
// alone while that does not run.
func (s *vaultService) movedNow(ctx context.Context, id, dir string) ([]vault.Entry, error) {
	var unopened error
	if _, run, err := s.vault(); err == nil {
		d, ok := s.currentLayout().absBrainDirs[id]
		if !ok {
			return nil, nil
		}
		m, err := s.movedFolder(ctx, run, id, d, false)
		if err == nil && m == nil {
			return nil, nil
		}
		if err == nil {
			return m.v.ColdFiles(ctx)
		}
		unopened = err
	}
	files, err := vault.ColdIn(ctx, s.movedIndex(id))
	if errors.Is(err, fs.ErrNotExist) {
		if unopened == nil && fsx.Exists(filepath.Join(dir, movedNoteName)) {
			unopened = errors.New("the folder has files in the cloud, and this machine has no list of them while the vault is off")
		}
		return nil, unopened
	}
	return slices.DeleteFunc(files, func(f vault.Entry) bool { return fsx.Exists(filepath.Join(dir, filepath.FromSlash(f.Path))) }), err
}

// freeUp makes room on the disk vol by sending unused files to the cloud,
// in the background: hot bytes of the vault's own files, and folders bytes
// of the brain folders that on names. Each disk gets a round a day at most,
// counted from one that moved something: one refused because another job
// ran, or that found nothing, is tried again at the next check.
func (s *vaultService) freeUp(vol disk.Volume, hot, folders int64, on func(dir string) bool) {
	s.mu.Lock()
	lately := s.movedLately(vol)
	s.mu.Unlock()
	if lately || hot <= 0 && folders <= 0 {
		return
	}
	err := s.startJob("move", func(ctx context.Context, run *vaultRun) error {
		rec := &moveRecord{At: time.Now().UTC()}
		s.mu.Lock()
		first := s.status.Moved == nil || s.status.Moved.Files == 0
		s.mu.Unlock()
		var errs []error
		// left is what the round may still move: moveMost in all.
		left, evicted := cmp.Or(s.roundMost, moveMost), int64(0)
		if hot > 0 {
			rep, err := run.v.EvictFor(ctx, min(hot, left), moveHotIdle)
			s.recordEvict(ctx, rep, err)
			errs = append(errs, err)
			for _, e := range rep.Evicted {
				evicted += e.Size
			}
			left -= evicted
			// Both lie on the disk that needs the room.
			folders -= evicted
		}
		var from map[string]int
		if folders > 0 && left > 0 {
			var err error
			from, err = s.moveIdle(ctx, run, min(folders, left), on, rec)
			errs = append(errs, err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := errors.Join(errs...); err != nil && rec.Error == "" {
			rec.Error = err.Error()
		}
		s.countMoved(ctx, run, rec, func(old []movedDisk) []movedDisk {
			if evicted > 0 || rec.Files > 0 {
				return movedDisks(old, vol, rec.At)
			}
			return append([]movedDisk{}, old...) // non-nil: this round is not one from before #1204
		})
		if rec.Files > 0 && (first || rec.Bytes >= moveNewsFrom) {
			s.tellOwner(outboundmsg.FilesMoved(slices.Sorted(maps.Keys(from)), rec.Files, disk.Size(uint64(rec.Bytes)), movedNoteName))
		}
		return nil
	})
	if err != nil {
		s.log.Info("vault: no files moved to the cloud now", "disk", vol.ID, "err", err)
	}
}

// moveIdle moves unused files of the brain folders until need bytes went,
// adds them to rec, and returns how many went by brain. One file goes after
// the other, for a round may take an hour: each only while its brain is not
// at work and it is still as it was listed.
func (s *vaultService) moveIdle(ctx context.Context, run *vaultRun, need int64, on func(string) bool, rec *moveRecord) (map[string]int, error) {
	files, err := s.idleFiles(ctx, time.Now(), on)
	if err != nil {
		return nil, err
	}
	from, touched, broken := map[string]int{}, map[string]*movedFolder{}, map[string]bool{}
	dirs := s.currentLayout().absBrainDirs
	var errs []error
	for failed, i := 0, 0; i < len(files) && need > 0 && failed < moveMostFailed && ctx.Err() == nil; i++ {
		f := files[i]
		if broken[f.brain] {
			continue
		}
		m, err := s.movedFolder(ctx, run, f.brain, dirs[f.brain], true)
		if err != nil {
			errs, broken[f.brain] = append(errs, err), true
			continue
		}
		rep, err := m.v.EvictPaths(ctx, []string{f.rel}, vault.ReasonDisk, func(string) bool { return s.stillIdle(m, f) })
		if err != nil {
			errs, broken[f.brain] = append(errs, err), true
		}
		for _, e := range rep.Evicted {
			failed, touched[f.brain] = 0, m
			need -= e.Size
			rec.Files++
			rec.Bytes += e.Size
			from[f.brain]++
		}
		for _, why := range []map[string]string{rep.NoSecond, rep.Failed} {
			for p, text := range why {
				failed++
				s.log.Warn("vault: a file stays on disk", "brain", f.brain, "path", p, "err", text)
				rec.Error = cmp.Or(rec.Error, p+" stays on disk: "+text)
			}
		}
		_ = m.v.FlushManifest(ctx, false) // it logs what goes wrong
	}
	for _, id := range slices.Sorted(maps.Keys(touched)) {
		s.log.Info("vault: moved unused files to the cloud", "brain", id, "files", from[id])
		errs = append(errs, touched[id].v.FlushManifest(ctx, true))
		s.noteMoved(ctx, run, touched[id])
	}
	return from, errors.Join(errs...)
}

// stillIdle reports whether f, a file of m's folder, may go as it could
// when idleFiles listed it.
func (s *vaultService) stillIdle(m *movedFolder, f idleFile) bool {
	if s.busy != nil && s.busy(f.brain) {
		return false
	}
	fi, err := os.Lstat(m.abs(f.rel))
	return err == nil && fi.Mode().IsRegular() && fi.Size() == f.size && s.lastChange(fi).Equal(f.last)
}

// noteMoved writes the list of m's moved files into its folder, and takes
// it away once all are back.
func (s *vaultService) noteMoved(ctx context.Context, run *vaultRun, m *movedFolder) {
	s.writeMovedNote(ctx, m)
	s.countMoved(ctx, run, nil, nil)
}

// noteAllMoved brings all the lists up to date: files also come back by
// hand, and a stop may have come between a move and its list.
func (s *vaultService) noteAllMoved(ctx context.Context, run *vaultRun) {
	for _, m := range s.movedFolders(ctx, run, nil) {
		s.writeMovedNote(ctx, m)
	}
	s.countMoved(ctx, run, nil, nil)
}

func (s *vaultService) writeMovedNote(ctx context.Context, m *movedFolder) {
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
			note := []byte(outboundmsg.MovedNote(lines))
			if old, rerr := os.ReadFile(file); rerr != nil || !bytes.Equal(old, note) {
				err = fsx.WriteFileAtomic(file, note, 0o600, false)
			}
		}
	}
	if err != nil && ctx.Err() == nil {
		s.log.Warn("vault: the list of moved files", "brain", m.id, "err", err)
	}
}

// countMoved brings the status's numbers up to date; rec is the round that
// just ended, nil for none.
// disks, when set, makes the disks moved from out of the old ones.
func (s *vaultService) countMoved(ctx context.Context, run *vaultRun, rec *moveRecord, disks func([]movedDisk) []movedDisk) {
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
	if old := s.status.Moved; old != nil {
		if rec == nil {
			st.Last = old.Last
		}
		st.Disks = old.Disks
	}
	if disks != nil {
		st.Disks = disks(st.Disks)
	}
	if st.Files == 0 && st.Last == nil && len(st.Disks) == 0 {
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
		size := map[string]uint64{}
		for _, f := range files {
			size[f.brain] += uint64(f.size)
		}
		_, count := idleSum(files)
		for _, id := range slices.Sorted(maps.Keys(count)) {
			c.Items = append(c.Items, disk.Item{What: fmt.Sprintf("%d files of brain %s nobody used for 60 days, to the cloud", count[id], id), Bytes: size[id], Cloud: true})
		}
		return
	}
	goal, free := v.Limits.Goal(), cmp.Or(c.Free, v.Free)
	if free >= goal {
		return
	}
	need := int64(min(goal-free, math.MaxInt64))
	hot, folders := int64(0), need
	if v.Data {
		hot = need
	}
	if v.Node != "" && c.Error != "" {
		// The caches come first. Until its node can delete those, the
		// owner's own files stay.
		folders = 0
	}
	vs.freeUp(v, hot, folders, on)
}
