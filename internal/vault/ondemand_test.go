package vault

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Icewater1337/fridolin/internal/cloud"
)

// onDemand is a vault of a folder that is somebody's own.
func onDemand(t *testing.T) (*fixture, *cloud.Dir) {
	t.Helper()
	second, err := cloud.NewDir(filepath.Join(t.TempDir(), "second"))
	if err != nil {
		t.Fatal(err)
	}
	return newFixture(t, func(o *Options) {
		o.DBPath = filepath.Join(t.TempDir(), "main.db")
		o.OnDemand, o.NeedSecond = true, true
		o.Second = func() (cloud.ObjectStore, error) { return second, nil }
	}), second
}

func paths(entries []Entry) string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Path)
	}
	return strings.Join(out, " ")
}

func (f *fixture) coldFiles() string {
	f.t.Helper()
	list, err := f.v.ColdFiles(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return paths(list)
}

// TestEvictPathsTakesOnlyWhatItIsGiven: a new, active file goes when it is
// named, with both its copies, and nothing else of the folder is touched
// or known.
func TestEvictPathsTakesOnlyWhatItIsGiven(t *testing.T) {
	f, second := onDemand(t)
	f.write("scans/lease.pdf", "a lease", 0)
	f.write("scans/tax.pdf", "a tax return", nDays(300))
	f.write("notes.md", "notes", nDays(300))
	rep, err := f.v.EvictPaths(t.Context(), []string{"scans/lease.pdf", "scans/gone.pdf", "../out.pdf"}, ReasonDisk)
	if err != nil || len(rep.Evicted) != 1 || rep.Evicted[0].Path != "scans/lease.pdf" || rep.Evicted[0].Reason != ReasonDisk || len(rep.Failed) != 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if _, on := f.read("scans/lease.pdf"); on {
		t.Error("still on disk")
	}
	for _, rel := range []string{"scans/tax.pdf", "notes.md"} {
		if _, on := f.read(rel); !on {
			t.Errorf("%s is gone", rel)
		}
		if _, err := f.v.Stat(t.Context(), rel); err == nil {
			t.Errorf("%s is in the index", rel)
		}
	}
	for _, st := range []*cloud.Dir{f.cold, second} {
		if info, err := st.Stat(t.Context(), "scans/lease.pdf"); err != nil || info.Size != 7 {
			t.Errorf("a copy: %+v, %v", info, err)
		}
	}
	if got := f.coldFiles(); got != "scans/lease.pdf" {
		t.Errorf("cold: %q", got)
	}
	if _, err := f.v.Get(t.Context(), "scans/lease.pdf", GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.read("scans/lease.pdf"); got != "a lease" {
		t.Errorf("came back as %q", got)
	}
	if got := f.coldFiles(); got != "" {
		t.Errorf("cold: %q", got)
	}
}

func TestEvictPathsKeepsAFileWithoutBothCopies(t *testing.T) {
	f, second := onDemand(t)
	f.write("a.pdf", "aaa", nDays(300))
	second.Fail = func(string, string) error { return os.ErrPermission }
	rep, err := f.v.EvictPaths(t.Context(), []string{"a.pdf"}, ReasonDisk)
	if _, on := f.read("a.pdf"); err != nil || !on || len(rep.Evicted) != 0 || len(rep.NoSecond) != 1 {
		t.Errorf("on disk %v, %+v, %v", on, rep, err)
	}
	second.Fail = nil
	f.cold.Fail = second.Fail
	f.write("b.pdf", "bbb", 0)
	f.cold.Fail = func(op, key string) error { return os.ErrPermission }
	rep, err = f.v.EvictPaths(t.Context(), []string{"b.pdf"}, ReasonDisk)
	if _, on := f.read("b.pdf"); err != nil || !on || len(rep.Evicted) != 0 || rep.Failed["b.pdf"] == "" {
		t.Errorf("on disk %v, %+v, %v", on, rep, err)
	}
}

// TestRebuildOnDemand: a lost index knows again what was moved, and only
// that: a file that is on disk too counts as there.
func TestRebuildOnDemand(t *testing.T) {
	f, _ := onDemand(t)
	f.write("a.pdf", "aaa", nDays(300))
	f.write("b.pdf", "bbb", nDays(300))
	f.write("mine.pdf", "mine", nDays(300))
	if _, err := f.v.EvictPaths(t.Context(), []string{"a.pdf", "b.pdf"}, ReasonDisk); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Get(t.Context(), "b.pdf", GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.v.FlushManifest(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if err := f.v.Close(); err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(f.opts.DBPath + x)
	}
	f.open()
	rep, err := f.v.Rebuild(t.Context())
	if err != nil || rep.Rows != 2 || rep.Cold != 1 || rep.Both != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if got := f.coldFiles(); got != "a.pdf" {
		t.Errorf("cold: %q", got)
	}
	if p, err := f.v.Get(t.Context(), "a.pdf", GetOptions{}); err != nil || readAll(t, p) != "aaa" {
		t.Errorf("%s, %v", p, err)
	}
}

// TestRecoverOnDemandLooksOnlyBesideItsFiles: the folder may hold what the
// vault cannot read, and it puts back what a crash left all the same.
func TestRecoverOnDemandLooksOnlyBesideItsFiles(t *testing.T) {
	f, _ := onDemand(t)
	f.write("scans/a.pdf", "aaa", nDays(300))
	f.write("scans/b.pdf", "bbb", nDays(300))
	f.write("locked/x.pdf", "x", nDays(300))
	if _, err := f.v.SyncPaths(t.Context(), []string{"scans/a.pdf", "scans/b.pdf"}); err != nil {
		t.Fatal(err)
	}
	if err := f.v.Close(); err != nil {
		t.Fatal(err)
	}
	scans, locked := filepath.Join(f.root, "scans"), filepath.Join(f.root, "locked")
	if err := os.Rename(filepath.Join(scans, "a.pdf"), filepath.Join(scans, ".a.pdf.vault-evict-0011aa.tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	f.open()
	if got, _ := f.read("scans/a.pdf"); got != "aaa" {
		t.Errorf("a.pdf is %q", got)
	}
}

// TestEvictForGoesOnToRecentFiles: a disk that runs out takes active files
// too, those unused longest first and only until it has room.
func TestEvictForGoesOnToRecentFiles(t *testing.T) {
	f := newFixture(t)
	body := strings.Repeat("x", 100)
	f.write("documents/old.pdf", body, nDays(300))
	f.write("documents/a.pdf", body, nDays(30))
	f.write("documents/b.pdf", body, nDays(20))
	f.write("documents/c.pdf", body, nDays(16))
	f.write("documents/new.pdf", body, nDays(2))
	f.sync()
	rep, err := f.v.EvictFor(t.Context(), 250, nDays(14))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range rep.Evicted {
		got = append(got, e.Path+" "+e.Reason)
	}
	if len(got) != 3 || !strings.HasPrefix(got[0], "documents/old.pdf ") || !slices.Equal(got[1:], []string{"documents/a.pdf " + ReasonDisk, "documents/b.pdf " + ReasonDisk}) {
		t.Fatalf("evicted %q", got)
	}
	if rep, err = f.v.EvictFor(t.Context(), 1000, nDays(14)); err != nil || len(rep.Evicted) != 1 || rep.Evicted[0].Path != "documents/c.pdf" {
		t.Errorf("then %+v, %v", rep.Evicted, err)
	}
}

// TestRebuildLeavesTheBrainFoldersAlone: the cold tier also holds what was
// moved out of brain folders, which is not the main vault's.
func TestRebuildLeavesTheBrainFoldersAlone(t *testing.T) {
	f := newFixture(t)
	f.write("documents/a.pdf", "aaa", nDays(1))
	f.sync()
	moved := cloud.Under(f.cold, ".fridolin-vault/brains/main")
	if err := moved.Put(t.Context(), "scans/lease.pdf", strings.NewReader("a lease")); err != nil {
		t.Fatal(err)
	}
	rep, err := f.v.Rebuild(t.Context())
	if err != nil || rep.Rows != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	f.sync()
	f.evict()
	if _, err := moved.Stat(t.Context(), "scans/lease.pdf"); err != nil {
		t.Error(err)
	}
}
