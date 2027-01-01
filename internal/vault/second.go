package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Icewater1337/fridolin/internal/cloud"
)

// The second copy and the fetch test (docs/VAULT.md, "The second copy").
// Once evicted, a file is only in the cold tier: when its object there is
// lost or damaged, so is the file. So Evict first puts it in a second
// store, somewhere else, and Verify fetches a few files back, over and
// over, to show that both copies still give the bytes that went up, and
// mends the one that does not from the one that does.

// secondStore is where second copies go, nil when there is none now. An
// error says it exists but cannot be used at the moment.
func (v *Vault) secondStore() (cloud.ObjectStore, error) {
	if v.opts.Second == nil {
		return nil, nil
	}
	return v.opts.Second()
}

// hasSecond reports whether the second store holds r's cold bytes, as far
// as the index knows.
func (r row) hasSecond() bool { return r.ColdSHA256 != "" && r.SecondSHA256 == r.ColdSHA256 }

// secondPending is a row's second_sha256 from just before an upload to the
// second store until put says it went: the store may hold some object
// under its key, so Forget, with no second store now, keeps the row.
const secondPending = "pending"

// errNoSecondNow says that a row's second copy could not be fetched because
// there is no second store now.
var errNoSecondNow = errors.New("the second copy could not be checked: no second store now")

// CopyReport says what one CopySecond did.
type CopyReport struct {
	Copied  int               `json:"copied"`
	Bytes   int64             `json:"bytes"`
	Waiting int               `json:"waiting"` // still without a second copy
	Failed  map[string]string `json:"failed,omitempty"`
}

// copyFailures is how many second copies may fail in a row of files before
// the rest wait for the next round: the store itself is then most likely
// down.
const copyFailures = 5

// CopySecond copies the files that are only in the cold tier, and not in
// the second store, there. It takes them one at a time, so uploads and
// evictions go on between two.
func (v *Vault) CopySecond(ctx context.Context) (CopyReport, error) {
	var rep CopyReport
	second, err := v.secondStore()
	if err != nil || second == nil {
		return rep, err
	}
	rows, err := queryRows(ctx, v.db, `WHERE tier = 'cold' AND second_sha256 != cold_sha256 ORDER BY path`)
	if err != nil {
		return rep, err
	}
	rep.Waiting = len(rows)
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if len(rep.Failed) >= copyFailures {
			break
		}
		n, err := v.copyCold(ctx, second, r)
		if err != nil {
			if rep.Failed == nil {
				rep.Failed = map[string]string{}
			}
			rep.Failed[r.Path] = err.Error()
			continue
		}
		rep.Copied++
		rep.Bytes += n
		rep.Waiting--
	}
	return rep, nil
}

// copyCold gives the second store its copy of r, a file CopySecond found.
func (v *Vault) copyCold(ctx context.Context, second cloud.ObjectStore, r row) (int64, error) {
	v.jobMu.Lock()
	defer v.jobMu.Unlock()
	cur, ok, err := getRow(ctx, v.db, r.Path)
	if err != nil {
		return 0, err
	}
	if !ok || cur.ColdSHA256 != r.ColdSHA256 || cur.hasSecond() {
		return 0, nil // forgotten, uploaded anew or copied meanwhile
	}
	return v.copySecond(ctx, second, cur)
}

// copySecond gives the second store the cold bytes of r: from the file on
// disk when it is there, else from the cold tier. The caller holds jobMu.
func (v *Vault) copySecond(ctx context.Context, second cloud.ObjectStore, r row) (int64, error) {
	var src io.ReadCloser
	var err error
	if r.Tier == TierBoth {
		src, err = v.root.Open(filepath.FromSlash(r.Path))
	} else {
		src, err = v.opts.Store.Get(ctx, r.ColdKey)
	}
	if err != nil {
		return 0, fmt.Errorf("second copy: %w", err)
	}
	// From here the object may hold other bytes, until put says it has r's.
	if err := v.setSecond(ctx, r, secondPending); err != nil {
		return 0, errors.Join(err, src.Close())
	}
	n, err := put(ctx, second, src, r)
	if err != nil {
		return 0, fmt.Errorf("second copy: %w", err)
	}
	return n, v.setSecond(ctx, r, r.ColdSHA256)
}

// setSecond records what the second store has of r.
func (v *Vault) setSecond(ctx context.Context, r row, sum string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, err := v.db.ExecContext(ctx, `UPDATE files SET second_sha256 = ? WHERE path = ? AND cold_sha256 = ?`, sum, r.Path, r.ColdSHA256)
	v.manifestDue = true
	return err
}

// put stores what src gives as r's object in st, closes src, and fails
// unless those were r's cold bytes and st has as many.
func put(ctx context.Context, st cloud.ObjectStore, src io.ReadCloser, r row) (int64, error) {
	h, n := sha256.New(), &countingWriter{}
	err := st.Put(ctx, r.ColdKey, io.TeeReader(src, io.MultiWriter(h, n)))
	if err = errors.Join(err, src.Close()); err != nil {
		return 0, err
	}
	if sum := hex.EncodeToString(h.Sum(nil)); sum != r.ColdSHA256 {
		return 0, &HashMismatchError{Path: r.Path, Want: r.ColdSHA256, Got: sum}
	}
	info, err := st.Stat(ctx, r.ColdKey)
	if err != nil {
		return 0, err
	}
	if info.Size != n.n {
		return 0, fmt.Errorf("the object has %d bytes, sent %d", info.Size, n.n)
	}
	return n.n, nil
}

// ensureSecond makes sure, before r leaves the disk, that the second store
// has its bytes, shown by their size now, and copies them there when it
// does not. It says why r has to stay, nil when it may go: also when there
// is no second store and none is required. The caller holds jobMu.
func (v *Vault) ensureSecond(ctx context.Context, r row) error {
	second, err := v.secondStore()
	switch {
	case err != nil:
		return fmt.Errorf("the second copy's store: %w", err)
	case second == nil && v.opts.NeedSecond:
		return errors.New("there is nowhere to keep a second copy")
	case second == nil:
		return nil
	}
	if r.hasSecond() {
		info, err := second.Stat(ctx, r.ColdKey)
		if err == nil && info.Size == r.Size {
			return nil
		}
		if err != nil && !errors.Is(err, cloud.ErrNotFound) {
			return fmt.Errorf("checking the second copy: %w", err)
		}
	}
	_, err = v.copySecond(ctx, second, r)
	return err
}

// fetch downloads r's bytes to the hot temp file tmp from the cold tier
// or, when that fails or gives other bytes, from the second copy, and
// checks their hash.
func (v *Vault) fetch(ctx context.Context, r row, tmp string) (string, int64, error) {
	sum, n, err := v.download(ctx, v.opts.Store, r.ColdKey, tmp)
	if err == nil && r.ColdSHA256 != "" && sum != r.ColdSHA256 {
		err = &HashMismatchError{Path: r.Path, Want: r.ColdSHA256, Got: sum}
	}
	if err == nil || ctx.Err() != nil || !r.hasSecond() {
		return sum, n, err
	}
	second, serr := v.secondStore()
	if serr != nil || second == nil {
		return "", 0, errors.Join(err, serr)
	}
	v.log.Warn("vault: the cold copy of a file is no good; taking the second copy", "path", r.Path, "err", err)
	if rerr := v.root.Remove(filepath.FromSlash(tmp)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return "", 0, errors.Join(err, rerr)
	}
	sum, n, serr = v.download(ctx, second, r.ColdKey, tmp)
	if serr == nil && sum != r.ColdSHA256 {
		serr = &HashMismatchError{Path: r.Path, Want: r.ColdSHA256, Got: sum}
	}
	if serr != nil {
		return "", 0, errors.Join(err, fmt.Errorf("the second copy: %w", serr))
	}
	return sum, n, nil
}

// VerifyReport says what one Verify found.
type VerifyReport struct {
	Files int   `json:"files"` // fetched, and as they went up
	Bytes int64 `json:"bytes"`
	// Mended are the files one of whose copies was no good and was
	// replaced from the other, and what was wrong with it. The next Verify
	// takes them again.
	Mended map[string]string `json:"mended,omitempty"`
	// Failed are the files with a copy that is no good still, and why.
	Failed map[string]string `json:"failed,omitempty"`
	// Skipped are the files whose second copy could not be fetched now, as
	// while Drive is not connected, and why. Their cold copy was checked,
	// so the rotation moves on; the first Verify with the second store
	// back takes them before any other.
	Skipped map[string]string `json:"skipped,omitempty"`
}

// Verify fetches cold files back, those whose second copy's check is owed
// (when the second store is there now) and then those not checked for the
// longest time first, up to files of them and maxBytes (but at least one), and compares
// each copy's bytes with the hash from its upload. A copy that fails is
// replaced from the other one when that is good: had only the connection
// broken off, that changes nothing. Nothing on disk changes.
func (v *Vault) Verify(ctx context.Context, files int, maxBytes int64) (VerifyReport, error) {
	var rep VerifyReport
	order := `verified_at, path`
	if second, err := v.secondStore(); err == nil && second != nil {
		order = `second_owed DESC, ` + order
	}
	rows, err := queryRows(ctx, v.db, `WHERE tier = 'cold' AND cold_sha256 != '' ORDER BY `+order+` LIMIT ?`, files)
	if err != nil {
		return rep, err
	}
	note := func(m *map[string]string, r row, err error) {
		if *m == nil {
			*m = map[string]string{}
		}
		(*m)[r.Path] = err.Error()
	}
	for i, r := range rows {
		if i > 0 && rep.Bytes+r.Size > maxBytes {
			break
		}
		wrong, err := v.checkCopies(ctx, r)
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		rep.Bytes += r.Size
		owed := false
		switch {
		case errors.Is(err, errNoSecondNow):
			// The cold copy is good: move it to the back of the rotation,
			// but do not count the second copy as checked (#1185, #1203).
			note(&rep.Skipped, r, err)
			owed = true
		case err != nil:
			note(&rep.Failed, r, err)
			continue
		case wrong != nil:
			note(&rep.Mended, r, wrong)
			continue
		}
		if !owed {
			rep.Files++
		}
		v.mu.Lock()
		_, err = v.db.ExecContext(ctx, `UPDATE files SET verified_at = ?, second_owed = ? WHERE path = ?`, ms(v.now()), owed, r.Path)
		v.mu.Unlock()
		if err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// checkCopies fetches both copies of r. mended is what was wrong with the
// one it replaced from the other, err what is wrong still.
func (v *Vault) checkCopies(ctx context.Context, r row) (mended, err error) {
	cold := v.verifyCopy(ctx, v.opts.Store, r)
	if !r.hasSecond() {
		return nil, cold
	}
	second, err := v.secondStore()
	switch {
	case err != nil:
		return nil, errors.Join(cold, err)
	case second == nil && cold == nil:
		return nil, errNoSecondNow
	case second == nil:
		return nil, cold
	}
	other := v.verifyCopy(ctx, second, r)
	if other != nil {
		other = fmt.Errorf("the second copy: %w", other)
	}
	if (cold == nil) == (other == nil) || ctx.Err() != nil {
		return nil, errors.Join(cold, other)
	}
	from, to, wrong := v.opts.Store, second, other
	if cold != nil {
		from, to, wrong = second, v.opts.Store, cold
	}
	v.jobMu.Lock()
	defer v.jobMu.Unlock()
	if cur, ok, err := getRow(ctx, v.db, r.Path); err != nil || !ok || cur.ColdSHA256 != r.ColdSHA256 {
		return nil, err // forgotten or uploaded anew meanwhile
	}
	src, err := from.Get(ctx, r.ColdKey)
	if err == nil {
		_, err = put(ctx, to, src, r)
	}
	if err != nil {
		return nil, errors.Join(wrong, fmt.Errorf("replacing it: %w", err))
	}
	v.log.Warn("vault: replaced a copy of a cold file that was no good", "path", r.Path, "err", wrong)
	return wrong, nil
}

// SecondWaiting counts the files that are only in the cold tier.
func (v *Vault) SecondWaiting(ctx context.Context) (int, error) {
	var n int
	err := v.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM files WHERE tier = 'cold' AND second_sha256 != cold_sha256`).Scan(&n)
	return n, err
}
