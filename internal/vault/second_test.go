package vault

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/cloud"
)

// withSecond gives a fixture a second store.
func withSecond(t *testing.T) (*fixture, *cloud.Dir) {
	t.Helper()
	second, err := cloud.NewDir(filepath.Join(t.TempDir(), "second"))
	if err != nil {
		t.Fatal(err)
	}
	return newFixture(t, func(o *Options) { o.Second = func() (cloud.ObjectStore, error) { return second, nil } }), second
}

func (f *fixture) copySecond() CopyReport {
	f.t.Helper()
	rep, err := f.v.CopySecond(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return rep
}

func damage(t *testing.T, d *cloud.Dir, key, content string) {
	t.Helper()
	p := filepath.Join(d.Root, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEvictMakesTheSecondCopyFirst(t *testing.T) {
	f, second := withSecond(t)
	f.write("vault/old.pdf", "an old file", nDays(200))
	f.write("vault/new.pdf", "a new file", 0)
	f.sync()
	second.Fail = func(op, key string) error { return errors.New("no answer") }
	if rep := f.evict(); len(rep.Evicted) != 0 || !strings.Contains(rep.NoSecond["vault/old.pdf"], "no answer") {
		t.Fatalf("evicted without a second copy: %+v", rep)
	}
	second.Fail = nil
	if rep := f.evict(); len(rep.Evicted) != 1 || len(rep.NoSecond) != 0 {
		t.Fatalf("not evicted: %+v", rep)
	}
	if _, on := f.read("vault/old.pdf"); on {
		t.Error("still on disk")
	}
	// Only what leaves the disk is copied.
	if list, err := second.List(t.Context(), ""); err != nil || len(list) != 1 || list[0].Key != "vault/old.pdf" {
		t.Errorf("second copies: %+v, %v", list, err)
	}
	// Back on disk, and its second copy lost meanwhile: the index alone
	// does not count, and it is copied again.
	if _, err := f.v.Get(t.Context(), "vault/old.pdf", GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := second.Delete(t.Context(), "vault/old.pdf"); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(nDays(400))
	f.evict()
	if info, err := second.Stat(t.Context(), "vault/old.pdf"); err != nil || info.Size != 11 {
		t.Errorf("evicted without its second copy: %+v, %v", info, err)
	}
}

func TestNoEvictionWithoutASecondStoreWhenOneIsNeeded(t *testing.T) {
	var off bool
	f := newFixture(t, func(o *Options) {
		o.NeedSecond = true
		o.Second = func() (cloud.ObjectStore, error) {
			if off {
				return nil, nil
			}
			return nil, errors.New("no answer")
		}
	})
	f.write("vault/old.pdf", "an old file", nDays(200))
	f.sync()
	for _, off = range []bool{false, true} {
		if rep := f.evict(); len(rep.Evicted) != 0 || len(rep.NoSecond) != 1 {
			t.Errorf("off %v: %+v", off, rep)
		}
	}
}

func TestSecondCopyOfFilesThatAreAlreadyCold(t *testing.T) {
	f, second := withSecond(t)
	f.opts.Second = nil
	_ = f.v.Close()
	f.open()
	f.write("vault/old.pdf", "an old file", nDays(200))
	f.sync()
	if rep := f.evict(); len(rep.Evicted) != 1 {
		t.Fatalf("not evicted: %+v", rep)
	}
	_ = f.v.Close()
	f.opts.Second = func() (cloud.ObjectStore, error) { return second, nil }
	f.open()
	if n, err := f.v.SecondWaiting(t.Context()); err != nil || n != 1 {
		t.Fatalf("waiting: %d, %v", n, err)
	}
	// Damaged in the cold tier: that makes no second copy.
	damage(t, f.cold, "vault/old.pdf", "an odd file")
	if rep := f.copySecond(); rep.Copied != 0 || rep.Waiting != 1 || !strings.Contains(rep.Failed["vault/old.pdf"], "sha256") {
		t.Fatalf("copied damaged bytes: %+v", rep)
	}
	damage(t, f.cold, "vault/old.pdf", "an old file")
	if rep := f.copySecond(); rep.Copied != 1 {
		t.Fatalf("copy: %+v", rep)
	}
	if n, err := f.v.SecondWaiting(t.Context()); err != nil || n != 0 {
		t.Errorf("waiting: %d, %v", n, err)
	}
	if rep := f.copySecond(); rep.Copied != 0 || rep.Waiting != 0 {
		t.Errorf("copied again: %+v", rep)
	}
}

func TestGetTakesTheSecondCopy(t *testing.T) {
	for name, harm := range map[string]func(t *testing.T, f *fixture){
		"cold copy gone": func(t *testing.T, f *fixture) {
			if err := f.cold.Delete(t.Context(), "vault/old.pdf"); err != nil {
				t.Fatal(err)
			}
		},
		"cold copy damaged": func(t *testing.T, f *fixture) { damage(t, f.cold, "vault/old.pdf", "an odd file") },
	} {
		t.Run(name, func(t *testing.T) {
			f, second := withSecond(t)
			f.write("vault/old.pdf", "an old file", nDays(200))
			f.sync()
			f.evict()
			harm(t, f)
			if _, err := f.v.Get(t.Context(), "vault/old.pdf", GetOptions{}); err != nil {
				t.Fatal(err)
			}
			if got, _ := f.read("vault/old.pdf"); got != "an old file" {
				t.Errorf("came back as %q", got)
			}
			// Both bad: an error, and nothing on disk.
			f.clock.Advance(nDays(400))
			damage(t, f.cold, "vault/old.pdf", "an old file")
			if rep := f.evict(); len(rep.Evicted) != 1 {
				t.Fatalf("not evicted again: %+v", rep)
			}
			damage(t, f.cold, "vault/old.pdf", "an odd file")
			damage(t, second, "vault/old.pdf", "a bad file!")
			if _, err := f.v.Get(t.Context(), "vault/old.pdf", GetOptions{}); !errors.Is(err, ErrHashMismatch) {
				t.Errorf("both copies bad: %v", err)
			}
			if _, on := f.read("vault/old.pdf"); on {
				t.Error("bad bytes on disk")
			}
		})
	}
}

func TestVerifyComesRoundAndMendsDamage(t *testing.T) {
	f, second := withSecond(t)
	names := []string{"vault/a.pdf", "vault/b.pdf", "vault/c.pdf"}
	for _, n := range names {
		f.write(n, "content of "+n, nDays(200))
	}
	f.sync()
	f.evict()
	verify := func(files int, bytes int64) VerifyReport {
		t.Helper()
		f.clock.Advance(nDays(1))
		rep, err := f.v.Verify(t.Context(), files, bytes)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	holds := func(d *cloud.Dir, key string) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(d.Root, filepath.FromSlash(key))); err != nil || string(got) != "content of "+key {
			t.Errorf("%s holds %q, %v", key, got, err)
		}
	}
	damage(t, second, "vault/c.pdf", "content of vault/x.pdf")
	if rep := verify(2, 1000); rep.Files != 2 || len(rep.Failed)+len(rep.Mended) != 0 {
		t.Errorf("a and b: %+v", rep)
	}
	// One at least, however few bytes; c is the one never checked.
	if rep := verify(2, 1); rep.Files != 0 || len(rep.Failed) != 0 || !strings.Contains(rep.Mended["vault/c.pdf"], "the second copy") {
		t.Errorf("c: %+v", rep)
	}
	holds(second, "vault/c.pdf")
	if rep := verify(1, 1000); rep.Files != 1 {
		t.Errorf("c again: %+v", rep)
	}
	// The cold copy is mended from the second one as well.
	if err := f.cold.Delete(t.Context(), "vault/a.pdf"); err != nil {
		t.Fatal(err)
	}
	if rep := verify(1, 1000); len(rep.Mended) != 1 || rep.Mended["vault/a.pdf"] == "" {
		t.Errorf("a: %+v", rep)
	}
	holds(f.cold, "vault/a.pdf")
	// Both bad: nothing to mend it from, and neither is written over.
	damage(t, f.cold, "vault/a.pdf", "bad")
	damage(t, second, "vault/a.pdf", "worse")
	if rep := verify(1, 1000); len(rep.Mended) != 0 || !strings.Contains(rep.Failed["vault/a.pdf"], "sha256") {
		t.Errorf("a, both bad: %+v", rep)
	}
	if got, err := os.ReadFile(filepath.Join(second.Root, "vault", "a.pdf")); err != nil || string(got) != "worse" {
		t.Errorf("written over: %q, %v", got, err)
	}
	if _, on := f.read("vault/a.pdf"); on {
		t.Error("a check put the file on disk")
	}
}

func TestForgetDeletesTheSecondCopies(t *testing.T) {
	f, second := withSecond(t)
	f.write("visitor/old.pdf", "an old file", nDays(200))
	f.write("vault/stays.pdf", "stays", nDays(200))
	f.sync()
	f.evict()
	damage(t, second, "visitor/orphan.pdf", "no row names it")
	rep, err := f.v.Forget(t.Context(), "visitor")
	if err != nil || rep.Forgotten != 1 || len(rep.Failed) != 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	left, err := second.List(t.Context(), "")
	if err != nil || len(left) != 1 || left[0].Key != "vault/stays.pdf" {
		t.Errorf("second copies left: %+v, %v", left, err)
	}
}

func TestRebuildKnowsTheSecondCopies(t *testing.T) {
	f, _ := withSecond(t)
	f.write("vault/old.pdf", "an old file", nDays(200))
	f.sync()
	f.evict()
	if err := f.v.FlushManifest(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Rebuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n, err := f.v.SecondWaiting(t.Context()); err != nil || n != 0 {
		t.Errorf("waiting after a rebuild: %d, %v", n, err)
	}
}

// TestIndexOfBeforeTheSecondCopy: a vault.db from before the second copy
// gets the new columns and keeps its rows, and the build from then still
// opens it.
func TestIndexOfBeforeTheSecondCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.db")
	db, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`CREATE TABLE vault_version (version INTEGER NOT NULL)`, `INSERT INTO vault_version VALUES (1)`, migrations[0],
		`INSERT INTO files (path, size, mtime_ns, tier, last_access, cold_key, cold_sha256, updated_at) VALUES ('a', 3, 1, 'cold', 1, 'a', 'x', 1)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = openDB(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	r, ok, err := getRow(context.Background(), db, "a")
	if err != nil || !ok || r.ColdSHA256 != "x" || r.SecondSHA256 != "" || r.hasSecond() {
		t.Errorf("%+v, %v, %v", r, ok, err)
	}
	var version int
	if err := db.QueryRow(`SELECT version FROM vault_version`).Scan(&version); err != nil || version != 1 {
		t.Errorf("version %d, %v: an older build opens up to 1", version, err)
	}
	// As that build writes a row.
	if _, err := db.Exec(`INSERT OR REPLACE INTO files (path, size, mtime_ns, tier, last_access, updated_at) VALUES ('a', 3, 1, 'hot', 1, 1)`); err != nil {
		t.Error(err)
	}
	if err := migrate(db); err != nil {
		t.Errorf("opening it again: %v", err)
	}
}

// withDrive gives a fixture a second store that is there only while *on.
func withDrive(t *testing.T) (*fixture, *cloud.Dir, *bool) {
	t.Helper()
	second, err := cloud.NewDir(filepath.Join(t.TempDir(), "second"))
	if err != nil {
		t.Fatal(err)
	}
	on := new(bool)
	f := newFixture(t, func(o *Options) {
		o.Second = func() (cloud.ObjectStore, error) {
			if !*on {
				return nil, nil // Drive not connected
			}
			return second, nil
		}
	})
	return f, second, on
}

// TestForgetFindsEverySecondCopy (#1183): a second copy whose check failed
// after the upload, and one while Drive is not connected, are not left on
// Drive with no row naming them.
func TestForgetFindsEverySecondCopy(t *testing.T) {
	f, second, on := withDrive(t)
	f.write("visitor/a.pdf", "a file", nDays(200))
	f.write("visitor/b.pdf", "b file", nDays(200))
	f.sync()
	if rep := f.evict(); len(rep.Evicted) != 2 {
		t.Fatalf("not evicted: %+v", rep)
	}
	*on = true
	// The uploads go through, the checks after them fail.
	second.Fail = func(op, key string) error {
		if op == "stat" {
			return errors.New("no answer")
		}
		return nil
	}
	if rep := f.copySecond(); rep.Copied != 0 || len(rep.Failed) != 2 {
		t.Fatalf("copy: %+v", rep)
	}
	second.Fail = nil
	if rep, err := f.v.Forget(t.Context(), "visitor/a.pdf"); err != nil || rep.Forgotten != 1 || len(rep.Failed) != 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if _, err := second.Stat(t.Context(), "visitor/a.pdf"); !errors.Is(err, cloud.ErrNotFound) {
		t.Errorf("a's second copy is left: %v", err)
	}
	// Drive not connected: b, whose upload may be on Drive, stays.
	*on = false
	rep, err := f.v.Forget(t.Context(), "visitor")
	if err != nil || rep.Forgotten != 0 || !strings.Contains(rep.Failed["visitor/b.pdf"], "Google Drive") {
		t.Fatalf("forgotten while Drive is off: %+v, %v", rep, err)
	}
	if _, ok, err := getRow(t.Context(), f.v.db, "visitor/b.pdf"); err != nil || !ok {
		t.Fatalf("b's row went: %v, %v", ok, err)
	}
	*on = true
	if rep, err := f.v.Forget(t.Context(), "visitor"); err != nil || rep.Forgotten != 1 || len(rep.Failed) != 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if left, err := second.List(t.Context(), ""); err != nil || len(left) != 0 {
		t.Errorf("second copies left: %+v, %v", left, err)
	}
	// A second copy no row names goes too, also asked for by its name.
	damage(t, second, "visitor/c.pdf", "no row names it")
	if _, err := f.v.Forget(t.Context(), "visitor/c.pdf"); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Stat(t.Context(), "visitor/c.pdf"); !errors.Is(err, cloud.ErrNotFound) {
		t.Errorf("c's second copy is left: %v", err)
	}
}

// TestVerifyWithoutTheSecondStore (#1185, #1203): while the second copy
// cannot be fetched, a file is not counted as checked, but the rotation
// moves on to the others; once the second store is back, the files whose
// second copy's check is owed come first.
func TestVerifyWithoutTheSecondStore(t *testing.T) {
	f, _, on := withDrive(t)
	*on = true
	f.write("vault/a.pdf", "an old file", nDays(200))
	f.write("vault/b.pdf", "another old file", nDays(200))
	f.sync()
	if rep := f.evict(); len(rep.Evicted) != 2 {
		t.Fatalf("not evicted: %+v", rep)
	}
	*on = false
	for _, want := range []string{"vault/a.pdf", "vault/b.pdf"} {
		f.clock.Advance(nDays(1))
		rep, err := f.v.Verify(t.Context(), 1, 1000)
		if err != nil || rep.Files != 0 || len(rep.Skipped) != 1 || !strings.Contains(rep.Skipped[want], "no second store") || len(rep.Failed) != 0 {
			t.Fatalf("want %s skipped: %+v, %v", want, rep, err)
		}
	}
	// As if the rotation had checked a long ago: b's owed check still
	// comes first once Drive is back.
	if _, err := f.v.db.Exec(`UPDATE files SET second_owed = 0, verified_at = 1 WHERE path = 'vault/a.pdf'`); err != nil {
		t.Fatal(err)
	}
	*on = true
	f.clock.Advance(nDays(1))
	rep, err := f.v.Verify(t.Context(), 1, 1000)
	if err != nil || rep.Files != 1 || len(rep.Skipped) != 0 {
		t.Fatalf("with Drive back: %+v, %v", rep, err)
	}
	if r, _, err := getRow(t.Context(), f.v.db, "vault/b.pdf"); err != nil || r.SecondOwed || r.VerifiedAt != ms(f.clock.Now()) {
		t.Errorf("b was not checked first: %+v, %v", r, err)
	}
}
