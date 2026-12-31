package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/Icewater1337/fridolin/internal/cloud"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/hostsecrets"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/platform"
	"github.com/Icewater1337/fridolin/internal/vault"
)

// What makes it safe to have a file only in the cloud (docs/VAULT.md,
// "The second copy"): a second copy of each cold file on Google Drive,
// which eviction waits for; a test each day that fetches a few cold files
// back from both places; and a restore drill each month.

// The rhythm of it.
const (
	vaultSecondEvery = 30 * time.Minute
	fetchTestEvery   = 24 * time.Hour
	drillEvery       = 30 * 24 * time.Hour
	drillRetry       = 24 * time.Hour // after one that failed
)

// What one fetch test takes at most: with 10 files a day, 500 cold files
// all come round in less than two months.
const (
	fetchTestFiles = 10
	fetchTestBytes = 500_000_000
)

// drillMargin is what a scheduled restore drill leaves free on the disk
// besides the room for what it restores.
const drillMargin = 10_000_000_000

// secondPath is the second copies' folder in the Drive remote.
const secondPath = "fridolin-vault-second"

// secondRemoteName is the crypt remote over it.
const secondRemoteName = "fridolinsecondcrypt"

// secondCopyRecord is what the last round of second copies did.
type secondCopyRecord struct {
	At     time.Time `json:"at,omitzero"`
	Copied int       `json:"copied"`
	Bytes  int64     `json:"bytes"`
	Failed int       `json:"failed,omitempty"`
	Error  string    `json:"error,omitempty"`
}

// secondStatus is the second copy's part of the status.
type secondStatus struct {
	Enabled bool `json:"enabled"`
	// Off says why there is no second copy.
	Off  string            `json:"off,omitempty"`
	Last *secondCopyRecord `json:"last,omitempty"`
	// Waiting are the files that are only in B2 still.
	Waiting int `json:"waiting"`
}

// fetchTestRecord is the last test that fetched cold files back.
type fetchTestRecord struct {
	At    time.Time `json:"at,omitzero"`
	OK    bool      `json:"ok"`
	Files int       `json:"files"`
	Bytes int64     `json:"bytes"`
	// Mended are the files whose bad copy was replaced from the good one,
	// Failed those with a bad copy still, and why; Told those of Failed
	// the owner heard about. Skipped are those with a copy that could not
	// be fetched now (Drive not connected).
	Mended  map[string]string `json:"mended,omitempty"`
	Failed  map[string]string `json:"failed,omitempty"`
	Skipped map[string]string `json:"skipped,omitempty"`
	Told    []string          `json:"told,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// These say why the cold files have no second copy.
var (
	errSecondOff      = errors.New("vault.single_copy is on")
	errSecondOneLayer = errors.New("it needs both layers, and the inner one has no key: " + hostsecrets.VaultSealKey + " (fridolin core start makes it)")
)

// driveSecondStore is the second copies' store: a folder on Google Drive
// through the remote the Drive backup connected, behind the cold tier's
// two layers, with its keys. It fails with errDriveNotConnected while
// Drive is not connected. Each operation runs an rclone of its own, which
// reads the Drive sign-in from the bridge's rclone.conf: a new sign-in
// counts at once.
func driveSecondStore(cfg *config.Settings, rclone string, base []string, c vaultCreds) func() (cloud.ObjectStore, error) {
	return func() (cloud.ObjectStore, error) {
		if c.VaultSealKey == "" {
			return nil, errSecondOneLayer
		}
		conf, remote := cfg.Boot.Layout().RcloneConf(), cmp.Or(cfg.Backup.Remote, "brain-gdrive")
		if !rcloneHasRemote(conf, remote) {
			return nil, errDriveNotConnected
		}
		crypt, err := cloud.CryptEnv(secondRemoteName, remote+":"+secondPath, c.CryptPassword, c.CryptSalt)
		if err != nil {
			return nil, err
		}
		return cloud.NewSealed(&cloud.Rclone{Binary: rclone, Remote: secondRemoteName + ":", Config: conf,
			Env: append(slices.Clone(base), crypt...), Secrets: c.secrets()}, c.VaultSealKey)
	}
}

// secondOff reports whether err says that there is no second store, as
// opposed to one that fails now.
func secondOff(err error) bool {
	return errors.Is(err, errSecondOff) || errors.Is(err, errSecondOneLayer) || errors.Is(err, errDriveNotConnected)
}

// secondStoreOf is vault.Options.Second: b's second store, none while
// there is nothing to keep one in (eviction then goes on with the copy in
// B2 alone, as before).
func secondStoreOf(b vaultBackends) func() (cloud.ObjectStore, error) {
	return func() (cloud.ObjectStore, error) {
		st, err := b.secondStore()
		if err != nil && secondOff(err) {
			return nil, nil
		}
		return st, err
	}
}

func (b vaultBackends) secondStore() (cloud.ObjectStore, error) {
	if b.second == nil {
		return nil, errSecondOff
	}
	return b.second()
}

// tend looks after the cold files for as long as ctx lasts: the second
// copies and the fetch test, one after the other, beside the vault's loop,
// which neither may hold up.
func (s *vaultService) tend(ctx context.Context, run *vaultRun) {
	tick := time.NewTicker(cmp.Or(s.tick, defaultWaits().vaultTick))
	defer tick.Stop()
	s.noteAllMoved(ctx, run)
	for {
		s.mu.Lock()
		second, test := s.status.Second, s.status.LastFetchTest
		s.mu.Unlock()
		now := time.Now()
		if second == nil || second.Last == nil || second.Last.At.Before(s.startedAt()) || now.Sub(second.Last.At) >= vaultSecondEvery {
			s.copySecond(ctx, run)
			s.noteAllMoved(ctx, run)
		}
		if r := s.reachNow(); r != nil && r.OK && (test == nil || now.Sub(test.At) >= fetchTestEvery) {
			s.fetchTest(ctx, run)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *vaultService) startedAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status.StartedAt
}

// copySecond brings the second copies up to date.
func (s *vaultService) copySecond(ctx context.Context, run *vaultRun) {
	st := &secondStatus{Enabled: true, Last: &secondCopyRecord{At: time.Now().UTC()}}
	if _, err := run.b.secondStore(); err != nil && secondOff(err) {
		st.Enabled, st.Off = false, err.Error()
	} else {
		rep, err := run.v.CopySecond(ctx) // the brain folders' files go only with both copies
		st.Last.Copied, st.Last.Bytes, st.Last.Failed = rep.Copied, rep.Bytes, len(rep.Failed)
		for _, p := range slices.Sorted(maps.Keys(rep.Failed)) {
			st.Last.Error = p + ": " + rep.Failed[p]
			break
		}
		if err != nil {
			st.Last.Error = err.Error()
		}
	}
	if ctx.Err() != nil {
		return
	}
	if st.Last.Error != "" {
		s.log.Warn("vault: second copies", "copied", st.Last.Copied, "failed", st.Last.Failed, "err", st.Last.Error)
	}
	st.Waiting, _ = run.v.SecondWaiting(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Second = st
	s.saveLocked()
}

// fetchTest fetches a few cold files back and compares their bytes with
// what went up. The owner hears of a file once it failed two tests in a
// row: a line that broke off once is none of their business.
func (s *vaultService) fetchTest(ctx context.Context, run *vaultRun) {
	rep, err := run.v.Verify(ctx, fetchTestFiles, fetchTestBytes)
	for _, m := range s.movedFolders(ctx, run, nil) {
		r, merr := m.v.Verify(ctx, fetchTestFiles, fetchTestBytes)
		rep.Files, rep.Bytes, err = rep.Files+r.Files, rep.Bytes+r.Bytes, errors.Join(err, merr)
		rep.Mended, rep.Failed, rep.Skipped = m.addAbs(rep.Mended, r.Mended), m.addAbs(rep.Failed, r.Failed), m.addAbs(rep.Skipped, r.Skipped)
	}
	if ctx.Err() != nil {
		return
	}
	s.recordFetchTest(rep, err, time.Now().UTC())
}

// addAbs adds what is said of files of m's folder to all, by their place
// on disk.
func (m *movedFolder) addAbs(all, of map[string]string) map[string]string {
	if all == nil && len(of) > 0 {
		all = map[string]string{}
	}
	for rel, why := range of {
		all[m.abs(rel)] = why
	}
	return all
}

func (s *vaultService) recordFetchTest(rep vault.VerifyReport, err error, now time.Time) {
	rec := &fetchTestRecord{At: now, OK: err == nil && len(rep.Failed) == 0, Files: rep.Files, Bytes: rep.Bytes, Mended: rep.Mended, Failed: rep.Failed, Skipped: rep.Skipped}
	if err != nil {
		rec.Error = err.Error()
	}
	s.mu.Lock()
	var news []string
	if prev := s.status.LastFetchTest; prev != nil {
		for _, p := range slices.Sorted(maps.Keys(rep.Failed)) {
			switch _, before := prev.Failed[p]; {
			case slices.Contains(prev.Told, p):
				rec.Told = append(rec.Told, p)
			case before:
				rec.Told = append(rec.Told, p)
				news = append(news, p)
			}
		}
	}
	s.status.LastFetchTest = rec
	s.saveLocked()
	s.mu.Unlock()
	if !rec.OK {
		s.log.Warn("vault: fetching cold files back", "files", rec.Files, "failed", len(rec.Failed), "err", rec.Error)
	}
	if len(news) > 0 {
		s.tellOwner(outboundmsg.ColdFilesDamaged(news, rep.Failed[news[0]]))
	}
}

// drillDue reports whether the restore drill is due at now: the last one,
// whoever asked for it, is a month old, or a day when it failed; there is a
// nightly snapshot to restore; and there is room for it. What a drill that
// is due waits for goes into the status.
func (vs *vaultSnapshots) drillDue(now time.Time) bool {
	vs.s.mu.Lock()
	last, nightly := vs.s.status.LastDrill, vs.s.status.Snapshots.LastNightly
	vs.s.mu.Unlock()
	if last != nil && now.Sub(last.At) < drillEvery && (last.OK || now.Sub(last.At) < drillRetry) {
		return false
	}
	waits := ""
	if nightly == nil || nightly.Error != "" || nightly.Bytes == 0 {
		waits = "a nightly snapshot"
	} else if free, err := vs.s.room(); err != nil {
		waits = "knowing how much disk space is free: " + err.Error()
	} else if need := uint64(nightly.Bytes) + drillMargin; free < need {
		waits = fmt.Sprintf("disk space: %s free, and it wants %s", gib(int64(min(free, 1<<62))), gib(int64(need)))
	}
	vs.s.mu.Lock()
	vs.s.status.DrillWaits = waits
	vs.s.mu.Unlock()
	return waits == ""
}

// scheduledDrillLocked runs the monthly restore drill, and tells the owner
// when it fails and the one before did not; the caller holds vs.mu.
func (vs *vaultSnapshots) scheduledDrillLocked(ctx context.Context) {
	last := func() *drillRecord {
		vs.s.mu.Lock()
		defer vs.s.mu.Unlock()
		return vs.s.status.LastDrill
	}
	before := last()
	vs.drillLocked(ctx)
	rec := last()
	if ctx.Err() != nil || rec == nil || rec == before || rec.OK || (before != nil && !before.OK) {
		return
	}
	why := rec.Detail
	for _, c := range rec.Checks {
		if !c.OK {
			why = c.Name + ": " + c.Detail
			break
		}
	}
	vs.s.tellOwner(outboundmsg.RestoreDrillFailed(why))
}

// room is how much is free where a restore drill would restore to, and on
// the machine's own disk, which in the container is another.
func (s *vaultService) room() (uint64, error) {
	free, err := platform.FreeBytes(os.TempDir())
	if err != nil {
		return 0, err
	}
	if s.coreFree != nil {
		if n, ok := s.coreFree(); ok {
			free = min(free, n)
		}
	}
	return free, nil
}
