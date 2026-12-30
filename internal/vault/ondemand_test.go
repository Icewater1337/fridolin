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
	rep, err := f.v.EvictPaths(t.Context(), []string{"scans/lease.pdf", "scans/gone.pdf", "../out.pdf"}, ReasonDisk, nil)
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
	rep, err := f.v.EvictPaths(t.Context(), []string{"a.pdf"}, ReasonDisk, nil)
	if _, on := f.read("a.pdf"); err != nil || !on || len(rep.Evicted) != 0 || len(rep.NoSecond) != 1 {
		t.Errorf("on disk %v, %+v, %v", on, rep, err)
	}
	second.Fail = nil
	f.cold.Fail = second.Fail
	f.write("b.pdf", "bbb", 0)
	f.cold.Fail = func(op, key string) error { return os.ErrPermission }
	rep, err = f.v.EvictPaths(t.Context(), []string{"b.pdf"}, ReasonDisk, nil)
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
	if _, err := f.v.EvictPaths(t.Context(), []string{"a.pdf", "b.pdf"}, ReasonDisk, nil); err != nil {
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

// moved evicts rel, just written, from an OnDemand vault.
func (f *fixture) moved(rels ...string) {
	f.t.Helper()
	for _, rel := range rels {
		f.write(rel, rel, nDays(300))
	}
	rep, err := f.v.EvictPaths(f.t.Context(), rels, ReasonDisk, nil)
	if err != nil || len(rep.Evicted) != len(rels) {
		f.t.Fatalf("%+v, %v", rep, err)
	}
	if err := f.v.FlushManifest(f.t.Context(), true); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) reopen() {
	f.t.Helper()
	if err := f.v.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.open()
}

// TestSettleAfterACrashMidMove: the file is deleted, the index still says
// it is on disk. The list beside it tells that from a file its owner
// deleted.
func TestSettleAfterACrashMidMove(t *testing.T) {
	f, _ := onDemand(t)
	f.moved("scans/lease.pdf", "scans/other.pdf")
	if _, err := f.v.Get(t.Context(), "scans/other.pdf", GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.root, "scans", "other.pdf")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.db.Exec(`UPDATE files SET tier = 'both'`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	if got := f.coldFiles(); got != "scans/lease.pdf" {
		t.Errorf("cold: %q", got)
	}
	if p, err := f.v.Get(t.Context(), "scans/lease.pdf", GetOptions{}); err != nil || readAll(t, p) != "scans/lease.pdf" {
		t.Errorf("%s, %v", p, err)
	}
}

// TestSettleAFilePutBackByHand: it is no longer in the cloud alone, no
// list names it, and it may go again with its new content.
func TestSettleAFilePutBackByHand(t *testing.T) {
	f, _ := onDemand(t)
	f.moved("report.pdf")
	f.write("report.pdf", "a new report", 0)
	if got := f.coldFiles(); got != "" {
		t.Errorf("cold: %q", got)
	}
	if _, err := os.Stat(filepath.Join(f.root, ".cold.json")); !os.IsNotExist(err) {
		t.Errorf("the listing is left: %v", err)
	}
	if got, _ := f.read("report.pdf"); got != "a new report" {
		t.Errorf("%q", got)
	}
	rep, err := f.v.EvictPaths(t.Context(), []string{"report.pdf"}, ReasonDisk, nil)
	if err != nil || len(rep.Evicted) != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if p, err := f.v.Get(t.Context(), "report.pdf", GetOptions{}); err != nil || readAll(t, p) != "a new report" {
		t.Errorf("%s, %v", p, err)
	}
}

// TestBehindTheColdTier: an index that is empty or older than the manifest
// says so, and one that knows all does not.
func TestBehindTheColdTier(t *testing.T) {
	f, _ := onDemand(t)
	check := func(what string, behind, empty bool) {
		t.Helper()
		b, e, err := f.v.Behind(t.Context())
		if err != nil || b != behind || e != empty {
			t.Errorf("%s: behind %v, empty %v, %v", what, b, e, err)
		}
	}
	check("nothing moved", false, true)
	f.moved("a.pdf")
	check("up to date", false, false)
	f.moved("b.pdf")
	if _, err := f.v.db.Exec(`DELETE FROM files WHERE path = 'b.pdf'`); err != nil {
		t.Fatal(err)
	}
	check("an old index", true, false)
	if _, err := f.v.db.Exec(`DELETE FROM files`); err != nil {
		t.Fatal(err)
	}
	check("an empty index", true, true)
	if _, err := f.v.Rebuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("rebuilt", false, false)
	if got := f.coldFiles(); got != "a.pdf b.pdf" {
		t.Errorf("cold: %q", got)
	}
}

// TestEvictPathsAsksBeforeEachStep: no longer idle, a file is neither
// uploaded nor, once uploaded, deleted.
func TestEvictPathsAsksBeforeEachStep(t *testing.T) {
	f, _ := onDemand(t)
	f.write("a.pdf", "aaa", nDays(300))
	for _, yes := range []int{0, 1} {
		asked := 0
		rep, err := f.v.EvictPaths(t.Context(), []string{"a.pdf"}, ReasonDisk, func(string) bool { asked++; return asked <= yes })
		if _, on := f.read("a.pdf"); err != nil || !on || len(rep.Evicted)+len(rep.Failed) != 0 || asked != yes+1 {
			t.Errorf("after %d yes: on disk %v, asked %d, %+v, %v", yes, on, asked, rep, err)
		}
		if _, err := f.cold.Stat(t.Context(), "a.pdf"); (err == nil) != (yes > 0) {
			t.Errorf("after %d yes: the upload: %v", yes, err)
		}
	}
}

// TestAnUnreadableFolderHidesNothingElse: a link that took the place of a
// folder with moved files leads out of the vault's folder.
func TestAnUnreadableFolderHidesNothingElse(t *testing.T) {
	f, _ := onDemand(t)
	f.moved("scans/a.pdf", "docs/b.pdf")
	if err := os.Rename(filepath.Join(f.root, "scans"), filepath.Join(t.TempDir(), "scans")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(f.root, "scans")); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	if p, err := f.v.Get(t.Context(), "docs/b.pdf", GetOptions{}); err != nil || readAll(t, p) != "docs/b.pdf" {
		t.Errorf("%s, %v", p, err)
	}
}

// TestForgetOnDemand: one file, a folder or all; copies go, files stay.
func TestForgetOnDemand(t *testing.T) {
	f, second := onDemand(t)
	f.moved("scans/passport.pdf", "scans/deep/x.pdf", "a.pdf", "b.pdf")
	if _, err := f.v.Get(t.Context(), "scans/passport.pdf", GetOptions{}); err != nil {
		t.Fatal(err)
	}
	gone := func(rel string) {
		t.Helper()
		for _, st := range []*cloud.Dir{f.cold, second} {
			if _, err := st.Stat(t.Context(), rel); err == nil {
				t.Errorf("a copy of %s is left", rel)
			}
		}
	}
	rep, err := f.v.Forget(t.Context(), "scans/passport.pdf")
	if _, on := f.read("scans/passport.pdf"); err != nil || rep.Forgotten != 1 || !on {
		t.Fatalf("on disk %v, %+v, %v", on, rep, err)
	}
	gone("scans/passport.pdf")
	if rep, err := f.v.Forget(t.Context(), "scans"); err != nil || rep.Forgotten != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	gone("scans/deep/x.pdf")
	if _, err := os.Stat(filepath.Join(f.root, "scans", "deep", ".cold.json")); !os.IsNotExist(err) {
		t.Errorf("the listing is left: %v", err)
	}
	// Not even a new index knows them again.
	if _, err := f.v.Rebuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.coldFiles(); strings.Contains(got, "scans") {
		t.Errorf("cold: %q", got)
	}
	if rep, err := f.v.Forget(t.Context(), "."); err != nil || rep.Forgotten != 2 {
		t.Fatalf("%+v, %v", rep, err)
	}
	gone("a.pdf")
	gone("b.pdf")
	if _, on := f.read("scans/passport.pdf"); !on {
		t.Error("a file on disk went")
	}
}
