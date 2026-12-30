package vault

import (
	"context"
	"errors"
	"io/fs"
	"os"

	"github.com/Icewater1337/fridolin/internal/cloud"
)

// What a vault of somebody's own folder (Options.OnDemand) needs because
// nobody syncs it: its index is brought up to date when it is asked.

// Settle makes the index of an OnDemand vault agree with the disk. A file
// that is there again under the name of a cold one is its owner's and no
// longer cold. One the index has as on disk, that is not there and that
// .cold.json lists, was evicted when something stopped the vault between
// deleting it and noting that: it is cold. One that is gone and not listed
// was deleted by its owner, and stays as it is.
func (v *Vault) Settle(ctx context.Context) error {
	rows, err := queryRows(ctx, v.db, `WHERE tier IN ('cold', 'both') ORDER BY path`)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := v.settle(ctx, r.Path); err != nil {
			return err
		}
	}
	return nil
}

func (v *Vault) settle(ctx context.Context, rel string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	r, ok, err := getRow(ctx, v.db, rel)
	if err != nil || !ok {
		return err
	}
	switch _, err := v.lstat(rel); {
	case r.Tier == TierCold && err == nil:
		// Its cold copies stay, and its next eviction uploads what differs.
		r.Tier, r.SHA256 = TierHot, ""
		if err := v.removeColdListing(rel); err != nil {
			v.log.Warn("vault: updating .cold.json for a file that is back", "path", rel, "err", err)
		}
	case r.Tier == TierBoth && errors.Is(err, fs.ErrNotExist) && v.listedCold(r):
		r.Tier, r.SHA256 = TierCold, r.ColdSHA256
	default:
		return nil
	}
	r.UpdatedAt = ms(v.now())
	return putRow(ctx, v.db, r)
}

// listedCold reports whether r's folder lists it as cold, with the bytes
// the cold tier has.
func (v *Vault) listedCold(r row) bool {
	l, err := v.ReadColdListing(dirOf(r.Path))
	if err != nil {
		return false
	}
	want := coldFileOf(r)
	for _, f := range l.Files {
		if f.Name == want.Name && f.SHA256 != "" && f.SHA256 == want.SHA256 {
			return true
		}
	}
	return false
}

// Behind reports whether the cold tier's manifest names files the index
// does not know: it is empty, or older than what was uploaded, and needs a
// Rebuild. empty says that the index knows no file at all.
func (v *Vault) Behind(ctx context.Context) (behind, empty bool, err error) {
	rows, err := queryRows(ctx, v.db, ``)
	if err != nil {
		return false, false, err
	}
	known := make(map[string]bool, len(rows))
	for _, r := range rows {
		known[r.Path] = true
	}
	man, err := v.readManifest(ctx)
	if errors.Is(err, cloud.ErrNotFound) {
		return false, len(rows) == 0, nil
	}
	if err != nil {
		return false, len(rows) == 0, err
	}
	for p := range man {
		if !known[p] {
			return true, len(rows) == 0, nil
		}
	}
	return false, len(rows) == 0, nil
}

// Entries lists all files the index knows, by path.
func (v *Vault) Entries(ctx context.Context) ([]Entry, error) {
	rows, err := queryRows(ctx, v.db, `ORDER BY path`)
	if err != nil {
		return nil, err
	}
	return entriesOf(rows), nil
}

func entriesOf(rows []row) []Entry {
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.entry())
	}
	return out
}

// ColdIn lists the files that the index at dbPath has only in the cold
// tier, for when no vault runs on it.
func ColdIn(ctx context.Context, dbPath string) ([]Entry, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	db, err := openDB(dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	rows, err := queryRows(ctx, db, `WHERE tier = 'cold' ORDER BY path`)
	if err != nil {
		return nil, err
	}
	return entriesOf(rows), nil
}
