package vault

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Icewater1337/fridolin/internal/cloud"
)

// errSecondOffForget says why Forget keeps a row that may have a second
// copy while there is no second store to delete it from.
var errSecondOffForget = errors.New("its second copy on Google Drive cannot be deleted while Drive is not connected (or vault.single_copy is on): the file stays in the vault; forget it again once Drive is back")

// forgetBatch is how many files Forget drops from the index in one
// transaction: an interrupted forget keeps what it finished, and the next
// one goes on from there.
const forgetBatch = 200

// ForgetReport says what one Forget did.
type ForgetReport struct {
	Prefix string `json:"prefix"`
	// Forgotten counts the files whose row and cold copy are gone, Bytes
	// their size as the index had it.
	Forgotten int   `json:"forgotten"`
	Bytes     int64 `json:"bytes"`
	// Orphans counts cold objects below the prefix that no row named,
	// deleted as well.
	Orphans int `json:"orphans,omitempty"`
	// Kept are the paths below the prefix that are on disk: Forget leaves
	// them, and the vault goes on keeping them.
	Kept   []string          `json:"kept,omitempty"`
	Failed map[string]string `json:"failed,omitempty"`
}

func (r *ForgetReport) fail(rel string, err error) {
	if r.Failed == nil {
		r.Failed = map[string]string{}
	}
	r.Failed[rel] = err.Error()
}

// Forget drops what the vault holds below prefix, a folder that is no
// longer part of the hot root (a brain folder a core move had in the data
// dir and brought home again, docs/VAULT.md "Forgetting a folder"): each
// file's second and cold copies are deleted, then its row, in batches, and the folder's
// .cold.json listings go. A file below prefix that is on disk stays,
// row, cold copy and all, and is reported in Kept: Forget never takes the
// only copy of something. Cold objects below prefix that no row names go
// too. The manifest is written again afterwards.
//
// In an OnDemand vault prefix may also be one file, or "." for all of them,
// and what is on disk is its owner's own: there the copies go, and the file
// stays.
func (v *Vault) Forget(ctx context.Context, prefix string) (ForgetReport, error) {
	prefix = strings.TrimSuffix(prefix, "/")
	rep := ForgetReport{Prefix: prefix}
	all := v.opts.OnDemand && prefix == "."
	if _, err := cleanStrict(prefix); err != nil && !all {
		return rep, err
	}
	if own := path.Dir(ManifestKey); prefix == own || strings.HasPrefix(prefix, own+"/") || strings.HasPrefix(own, prefix+"/") {
		return rep, fmt.Errorf("vault: %s holds the vault's own manifest", prefix)
	}
	v.jobMu.Lock()
	defer v.jobMu.Unlock()
	second, err := v.secondStore()
	if err != nil {
		return rep, fmt.Errorf("vault: the second copies cannot be deleted now: %w", err)
	}
	where, args := `WHERE path = ? OR path LIKE ? ESCAPE '\' ORDER BY path`, []any{prefix, likeEscape(prefix) + "/%"}
	if all {
		where, args, prefix = `ORDER BY path`, nil, ""
	}
	rows, err := queryRows(ctx, v.db, where, args...)
	if err != nil {
		return rep, err
	}
	dirs := map[string]bool{}
	file := false // prefix is one
	var gone []row
	for _, r := range rows {
		file = file || r.Path == prefix
		if v.keeps(r.Path) {
			rep.Kept = append(rep.Kept, r.Path)
			continue
		}
		gone = append(gone, r)
		dirs[dirOf(r.Path)] = true
	}
	for len(gone) > 0 {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		n := min(forgetBatch, len(gone))
		if err := v.forgetBatch(ctx, second, gone[:n], &rep); err != nil {
			return rep, err
		}
		gone = gone[n:]
	}
	// The rows left, kept or failed, name their objects; the forgotten
	// ones no longer do.
	if rows, err = queryRows(ctx, v.db, where, args...); err != nil {
		return rep, err
	}
	named := map[string]bool{}
	for _, r := range rows {
		named[r.ColdKey] = true
		named[r.Path] = true
	}
	// One file has no orphans: its row's delete above took the only
	// object under its name. (A prefix no row names is listed.)
	if !file {
		if err := v.forgetOrphans(ctx, second, prefix, named, &rep); err != nil {
			return rep, err
		}
	}
	if !v.opts.OnDemand {
		if err := v.dropColdListings(prefix, dirs); err != nil {
			v.log.Warn("vault: removing the cold listings below a forgotten folder", "prefix", prefix, "err", err)
		}
	}
	if rep.Forgotten+rep.Orphans > 0 {
		v.manifestDue = true
		if err := v.flushManifestLocked(ctx); err != nil {
			rep.fail(ManifestKey, err)
		}
	}
	return rep, nil
}

// forgetOrphans deletes the objects below the folder prefix no row names:
// an earlier forget stopped between the object and the row, or an index was
// rebuilt without them. named are those that rows name.
func (v *Vault) forgetOrphans(ctx context.Context, second cloud.ObjectStore, prefix string, named map[string]bool, rep *ForgetReport) error {
	objects, err := v.opts.Store.List(ctx, prefix)
	if err != nil {
		return fmt.Errorf("vault: listing %s in the cold tier: %w", prefix, err)
	}
	for _, o := range objects {
		if named[o.Key] || o.Key == ManifestKey || v.keeps(o.Key) {
			continue
		}
		if err := v.opts.Store.Delete(ctx, o.Key); err != nil {
			rep.fail(o.Key, err)
			continue
		}
		rep.Orphans++
	}
	if second != nil {
		// Second copies whose cold object is gone.
		copies, err := second.List(ctx, prefix)
		if err != nil {
			return fmt.Errorf("vault: listing %s among the second copies: %w", prefix, err)
		}
		for _, o := range copies {
			if named[o.Key] || v.keeps(o.Key) {
				continue
			}
			if err := second.Delete(ctx, o.Key); err != nil {
				rep.fail(o.Key, err)
			}
		}
	}
	return nil
}

// keeps reports whether Forget leaves rel alone because it is on disk.
func (v *Vault) keeps(rel string) bool { return !v.opts.OnDemand && v.onDisk(rel) }

// onDisk reports whether rel is a regular file in the hot tier.
func (v *Vault) onDisk(rel string) bool {
	fi, err := v.lstat(rel)
	return err == nil && fi.Mode().IsRegular()
}

// forgetBatch deletes the cold copies of rows, then drops the rows whose
// copy went, in one transaction.
func (v *Vault) forgetBatch(ctx context.Context, second cloud.ObjectStore, rows []row, rep *ForgetReport) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	tx, err := v.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var done []row
	for _, r := range rows {
		if v.keeps(r.Path) {
			rep.Kept = append(rep.Kept, r.Path) // came back meanwhile
			continue
		}
		if r.ColdKey != "" {
			switch {
			case second != nil:
				// Also without second_sha256: an upload whose check failed
				// may have left its object. Not found counts as deleted.
				if err := second.Delete(ctx, r.ColdKey); err != nil {
					rep.fail(r.Path, err)
					continue
				}
			case r.SecondSHA256 != "" && v.opts.Second != nil:
				rep.fail(r.Path, errSecondOffForget)
				continue
			}
			if err := v.opts.Store.Delete(ctx, r.ColdKey); err != nil {
				rep.fail(r.Path, err)
				continue
			}
		}
		if err := deleteRow(ctx, tx, r.Path); err != nil {
			return errors.Join(err, tx.Rollback())
		}
		done = append(done, r)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, r := range done {
		rep.Forgotten++
		rep.Bytes += r.Size
		if v.opts.OnDemand {
			if err := v.removeColdListing(r.Path); err != nil {
				v.log.Warn("vault: updating .cold.json for a forgotten file", "path", r.Path, "err", err)
			}
		}
	}
	return nil
}

// dropColdListings removes every .cold.json at or below prefix, and the
// folders that leaves empty, deepest first. A folder with anything else
// in it stays.
func (v *Vault) dropColdListings(prefix string, dirs map[string]bool) error {
	var errs []error
	err := fs.WalkDir(v.root.FS(), filepath.FromSlash(prefix), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			dirs[filepath.ToSlash(p)] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	list := make([]string, 0, len(dirs))
	for d := range dirs {
		if d == prefix || strings.HasPrefix(d, prefix+"/") {
			list = append(list, d)
		}
	}
	// Deepest first, so a parent is empty by the time it comes.
	sort.Slice(list, func(i, j int) bool { return strings.Count(list[i], "/") > strings.Count(list[j], "/") })
	for _, d := range list {
		if err := v.writeColdListing(d, nil); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		_ = v.root.Remove(filepath.FromSlash(d)) // only an empty folder goes
	}
	return errors.Join(errs...)
}
