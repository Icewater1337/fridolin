package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/Icewater1337/fridolin/internal/backup"
	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// oldFile writes a file of 300 KB to dir/rel that last changed 100 days
// ago, as far as the vault service of h is concerned: a test cannot set
// when a file's inode changed.
func (h *harness) oldFile(dir, rel string) string {
	h.t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	writeFile(h.t, p, rel+strings.Repeat(".", 300_000))
	old := time.Now().Add(-100 * 24 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		h.t.Fatal(err)
	}
	h.b.vault.changed = func(fi fs.FileInfo) time.Time { return fi.ModTime() }
	// The owner's sessions can be read, as on a Mac (#1181).
	if err := os.MkdirAll(filepath.Join(h.b.cfgs.Get().Home, ".claude", "projects"), 0o700); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func TestIdleFilesAreOnlyTheSafeOnes(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	dir := h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true},
		Backup: manifest.Backup{Enabled: true, Exclude: []string{"work_private/", "raw-*.wav"}}})
	home := h.AddBrain(manifest.Manifest{ID: "home", Name: "Home", Backup: manifest.Backup{Enabled: false, Exclude: []string{}}})
	h.oldFile(home, "not-backed-up.pdf")
	for _, rel := range []string{
		"scans/lease 2019.pdf", "talk.m4a", "scans/deep/er/x.zip", "Müller.pdf", // may go
		"notes.md", "data.sqlite", // other kinds
		".hidden/a.pdf", ".b.pdf", // hidden
		"skills/print/form.pdf", "memories/people/face.jpg",
		"site/logo.png", "site/img/deep.png", // beside code
		"clone/doc.pdf",       // a repository of its own
		"tracked.pdf",         // git has it
		"work_private/c.pdf",  // stays out of the cloud
		"raw-1.wav",           // the same
		"scans/Report Q3.pdf", // a run read it
		"scans/codex.pdf",     // the same, with Codex
		"scans/listed.pdf",    // may go: a listing named it, no call did
	} {
		h.oldFile(dir, rel)
	}
	writeFile(t, filepath.Join(dir, "site", "index.html"), "<p>")
	writeFile(t, filepath.Join(dir, "clone", ".git", "HEAD"), "ref: refs/heads/main")
	writeFile(t, filepath.Join(dir, "small.pdf"), "small")
	writeFile(t, filepath.Join(dir, "new.pdf"), strings.Repeat(".", 300_000))
	if err := os.Symlink(filepath.Join(dir, "talk.m4a"), filepath.Join(dir, "link.m4a")); err != nil {
		t.Fatal(err)
	}
	h.b.vault.gitFiles = func(_ context.Context, id, d string) ([]string, error) {
		if id != "main" || d != dir {
			t.Errorf("asked git about %s in %s", id, d)
		}
		return []string{"tracked.pdf", "notes.md"}, nil
	}
	st := brainStateOf(AbsPath(h.DataDir()), "main")
	writeFile(t, filepath.Join(st.claude, "projects", "-x", "a.jsonl"),
		`{"message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"/Users/you/main/scans/Report Q3.pdf"}}]}}`+"\n"+
			`{"message":{"content":[{"type":"tool_result","content":"scans/listed.pdf"}]}}`+"\n")
	writeFile(t, filepath.Join(st.codex, "sessions", "2026", "r.jsonl"),
		`{"payload":{"type":"function_call","arguments":"{\"cmd\":\"pdftotext 'scans/codex.pdf' -\"}"}}`+"\n")
	files, err := h.b.vault.idleFiles(t.Context(), time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		if f.brain != "main" || f.size < 300_000 {
			t.Errorf("%+v", f)
		}
		got = append(got, norm.NFC.String(f.rel))
	}
	slices.Sort(got)
	want := []string{"Müller.pdf", "scans/deep/er/x.zip", "scans/lease 2019.pdf", "scans/listed.pdf", "talk.m4a"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("may go: %q\nwant     %q", got, want)
	}

	// A folder git cannot answer for, a brain at work and a disk that has
	// room keep everything.
	h.b.vault.gitFiles = func(context.Context, string, string) ([]string, error) { return nil, fs.ErrPermission }
	if files, err := h.b.vault.idleFiles(t.Context(), time.Now(), nil); err != nil || len(files) != 0 {
		t.Errorf("without git: %v, %v", files, err)
	}
	h.b.vault.gitFiles = nil
	if files, err := h.b.vault.idleFiles(t.Context(), time.Now(), func(string) bool { return false }); err != nil || len(files) != 0 {
		t.Errorf("on another disk: %v, %v", files, err)
	}
	h.b.vault.busy = func(string) bool { return true }
	if files, err := h.b.vault.idleFiles(t.Context(), time.Now(), nil); err != nil || len(files) != 0 {
		t.Errorf("while it runs: %v, %v", files, err)
	}
}

// TestGitFilesOf asks the real git, which must not fall over a repository
// that somebody else owns or a hook of the brain's.
func TestGitFilesOf(t *testing.T) {
	t.Parallel()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	h := newHarness(t, "")
	dir := h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	if list, err := h.b.gitFilesOf(t.Context(), "main", dir); err != nil || len(list) != 0 {
		t.Fatalf("no repository: %q, %v", list, err)
	}
	h.oldFile(dir, "a b/ü.pdf")
	h.oldFile(dir, "not.pdf")
	for _, args := range [][]string{{"init", "-q"}, {"add", "a b"}} {
		if out, err := exec.Command(git, append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v %s", args, err, out)
		}
	}
	list, err := h.b.gitFilesOf(t.Context(), "main", dir)
	if err != nil || len(list) != 1 || norm.NFC.String(list[0]) != "a b/ü.pdf" {
		t.Errorf("%q, %v", list, err)
	}
	// Broken, it says so, and nothing goes.
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("nonsense"), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := h.b.gitFilesOf(t.Context(), "main", dir); err == nil {
		t.Errorf("a broken repository: %q", list)
	}
}

// TestFilesMoveWhenTheDiskRunsLow goes the whole way: a low disk sends the
// unused file of a brain folder to both stores, the folder and the owner
// are told, the backups do not take it for deleted, a run finds it and
// brings it back, and a lost index does not lose it.
func TestFilesMoveWhenTheDiskRunsLow(t *testing.T) {
	t.Parallel()
	local := t.TempDir()
	setenv(t, vaultLocalEnv, local)
	h, d, c := withCleaner(t, `{"vault": {"enabled": true, "hot_budget_gb": 3}, "disk": {"dry_run": false}}`, 30*testGB)
	dir := filepath.Join(h.home, "main")
	file := h.oldFile(dir, "scans/lease [2019].pdf")
	h.oldFile(dir, "scans/tax.md")
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	h.startVault()
	now := time.Now()
	moveOn := func(dry bool) {
		t.Helper()
		if _, err := h.b.cfgs.Update("", func(c *config.File) error { c.Disk.DryRun, c.Disk.MoveFiles = &dry, true; return nil }); err != nil {
			t.Fatal(err)
		}
	}

	// Off, nothing moves and nothing says it would.
	c.look(t, d, now)
	if st := h.vaultStatus(); st.Job != "" || st.Moved != nil {
		t.Fatalf("moved while off: %+v", st.Moved)
	}
	moveOn(true)
	view, err := d.CleanNow(t.Context(), true, true)
	if err != nil {
		t.Fatal(err)
	}
	var would []disk.Item
	for _, v := range view.Volumes {
		if v.Cleaned != nil {
			would = append(would, slices.DeleteFunc(slices.Clone(v.Cleaned.Items), func(it disk.Item) bool { return !it.Cloud })...)
		}
	}
	if len(would) != 1 || !strings.Contains(would[0].What, "1 files of brain main") || would[0].Bytes != uint64(len(want)) {
		t.Fatalf("a dry run says %+v", would)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}

	moveOn(false)
	c.look(t, d, now.Add(7*time.Hour))
	st := h.vaultWait("the move", func(st vaultStatus) bool { return st.Moved != nil && st.Moved.Last != nil && st.Job == "" })
	if st.Moved.Files != 1 || st.Moved.Bytes != int64(len(want)) || st.Moved.Last.Error != "" {
		t.Fatalf("moved %+v, %+v", st.Moved, st.Moved.Last)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("still on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "scans", "tax.md")); err != nil {
		t.Error(err)
	}
	for _, store := range []string{"cold-sealed", "second"} {
		raw, err := os.ReadFile(filepath.Join(local, store, ".fridolin-vault", "brains", "main", "scans", "lease [2019].pdf"))
		if err != nil || !strings.HasPrefix(string(raw), "FRDSEAL1") {
			t.Errorf("%s: %v %.20q", store, err, raw)
		}
	}
	note, err := os.ReadFile(filepath.Join(dir, movedNoteName))
	if err != nil || !strings.Contains(string(note), "| scans/lease [2019].pdf | 0 MB | ") {
		t.Errorf("the note: %v\n%s", err, note)
	}
	if got := strings.Join(updateTexts(h), "\n"); !strings.Contains(got, "moved a file") || !strings.Contains(got, "from: main") {
		t.Errorf("told: %s", got)
	}

	// The backups know that it is not deleted.
	if gone := h.b.vault.leftOut(t.Context(), nil); !gone(filepath.ToSlash(file)) || gone(filepath.ToSlash(filepath.Join(dir, "scans", "tax.md"))) {
		t.Error("the snapshots' guard takes it for deleted, or another file for moved")
	}
	drive := withoutMoved(h.b.vault, BackupTargets(h.b.brainMgr.Brains(), nil))
	if s := drive[0].Settings(); !slices.Equal(s.Keep, []string{`/scans/lease \[2019\].pdf`}) || slices.Contains(s.Exclude, s.Keep[0]) {
		t.Errorf("the Drive backup keeps %q, excludes %q", s.Keep, s.Exclude)
	}

	// The index goes; the next start makes it again from the cold tier.
	h.b.vault.Stop()
	for _, x := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(filepath.Join(h.DataDir(), "core", "moved", "main.db"+x))
	}
	h.startVault()

	caller := h.errandCaller("main", chat.Inbound{JID: harnessDM, Source: chat.SourceWhatsApp})
	call := func(tool string, args map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(args)
		fn := map[string]func() (string, bool){
			"ls": func() (string, bool) {
				r, _ := h.b.callVaultLs(t.Context(), caller, raw)
				return r.Content[0].Text, r.IsError
			},
			"search": func() (string, bool) {
				r, _ := h.b.callVaultSearch(t.Context(), caller, raw)
				return r.Content[0].Text, r.IsError
			},
			"get": func() (string, bool) {
				r, _ := h.b.callVaultGet(t.Context(), caller, raw)
				return r.Content[0].Text, r.IsError
			},
		}[tool]
		text, failed := fn()
		if failed {
			t.Fatalf("vault_%s %s: %s", tool, raw, text)
		}
		return text
	}
	if got := call("search", map[string]any{"query": "lease"}); !strings.Contains(got, `/main/scans/lease [2019].pdf"`) || !strings.Contains(got, `"cold"`) {
		t.Errorf("vault_search: %s", got)
	}
	if got := call("ls", map[string]any{"path": filepath.Join(dir, "scans")}); !strings.Contains(got, "lease [2019].pdf") || strings.Contains(got, "tax.md") {
		t.Errorf("vault_ls: %s", got)
	}
	if got := call("get", map[string]any{"path": "scans/lease [2019].pdf"}); !strings.Contains(got, `/main/scans/lease [2019].pdf"`) {
		t.Errorf("vault_get: %s", got)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != string(want) {
		t.Errorf("came back with %d bytes, %v", len(got), err)
	}
	for _, rel := range []string{movedNoteName, "scans/.cold.json"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("%s is left: %v", rel, err)
		}
	}
	if st := h.vaultStatus(); st.Moved == nil || st.Moved.Files != 0 {
		t.Errorf("still counted: %+v", st.Moved)
	}
}

// TestMovedFileOverTheAPI: fridolin vault get takes the full path, and a
// brain sees only its own moved files.
func TestMovedFileOverTheAPI(t *testing.T) {
	t.Parallel()
	setenv(t, vaultLocalEnv, t.TempDir())
	h := newHarness(t, vaultConfig)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	other := h.AddBrain(manifest.Manifest{ID: "other", Name: "Other"})
	file := h.oldFile(other, "lease.pdf")
	h.startVault()
	h.b.vault.freeUp(disk.Volume{ID: "core:main"}, 0, 1, nil)
	h.vaultWait("the move", func(st vaultStatus) bool { return st.Moved != nil && st.Moved.Files == 1 && st.Job == "" })
	raw, _ := json.Marshal(map[string]string{"path": file})
	r, err := h.b.callVaultGet(t.Context(), h.errandCaller("main", chat.Inbound{JID: harnessDM, Source: chat.SourceWhatsApp}), raw)
	if err != nil || !r.IsError {
		t.Errorf("another brain got it: %+v, %v", r, err)
	}
	if w := h.Do(http.MethodPost, "/api/vault/get", map[string]any{"path": file}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "lease.pdf") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(file); err != nil {
		t.Error(err)
	}
}

func TestDriveFilterKeepsAMovedFileOnly(t *testing.T) {
	t.Parallel()
	got := backup.BrainFilter([]string{"tmp/", "/" + backup.Literal(`a [b] {c}*?\.pdf`)}, true)
	if want := "- tmp/**\n- /a \\[b\\] \\{c\\}\\*\\?\\\\.pdf\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// idleRels are the files of brain id that may go now.
func (h *harness) idleRels(id string) []string {
	h.t.Helper()
	files, err := h.b.vault.idleFiles(h.t.Context(), time.Now(), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	out := []string{}
	for _, f := range files {
		if f.brain == id {
			out = append(out, f.rel)
		}
	}
	slices.Sort(out)
	return out
}

// TestIdleFilesLeaveWhatIsUsedInOtherWays: use that no transcript of the
// brain shows.
func TestIdleFilesLeaveWhatIsUsedInOtherWays(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	dir := h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	h.b.vault.gitFiles = nil
	for _, rel := range []string{
		"talk.key/Data/photo.jpg", "Photos Library.photoslibrary/originals/a.jpg", // in packages
		"hero.jpg",               // beside code at the top
		"img/logo.png",           // the page at the top names it
		"templates/invoice.docx", // a script names it
		"templates/letter.docx",  // a skill in a repository of its own does
		"templates/monthly.xlsx", // a scheduled agent does
		"docs/own-session.pdf",   // the owner's own Claude Code read it
		"docs/price-list.pdf",    // someone opened it on the site
		"docs/moved-here.pdf",    // someone moved it on the Files page
		"docs/only-listed.pdf",   // may go: a search named it
		"docs/in-the-list.pdf",   // may go: the list of moved files is no use
		"3. Bills/2019.pdf",      // may go
		"v1.2/old.zip",           // may go
	} {
		h.oldFile(dir, rel)
	}
	writeFile(t, filepath.Join(dir, "index.html"), `<img src="img/logo.png?v=2">`)
	writeFile(t, filepath.Join(dir, "tools", "invoice.py"), `open(f"{HERE}/../templates/invoice.docx")`)
	writeFile(t, filepath.Join(dir, "skills", ".git", "HEAD"), "ref: refs/heads/main")
	writeFile(t, filepath.Join(dir, "skills", "letter", "SKILL.md"), "Start from `templates/letter.docx`.")
	writeFile(t, filepath.Join(dir, "schedules", "month.md"), "Fill in templates/monthly.xlsx")
	writeFile(t, filepath.Join(dir, movedNoteName), "| docs/in-the-list.pdf |")
	writeFile(t, filepath.Join(h.b.cfgs.Get().Home, ".claude", "projects", "-x", "a.jsonl"),
		`{"message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"docs/own-session.pdf"}}]}}`+"\n")
	view := func(action, p string, change bool) {
		h.b.auditFile(httpapi.FileAudit{By: "site:alex", Brain: "main", Root: "brain:main", Action: action, Path: p, Outcome: "ok", Change: change})
	}
	view("open", "docs/price-list.pdf", false)
	view("search", "docs ?only-listed.pdf", false)
	view("move", "old.pdf -> docs/moved-here.pdf", true)
	want := []string{"3. Bills/2019.pdf", "docs/in-the-list.pdf", "docs/only-listed.pdf", "v1.2/old.zip"}
	if got := h.idleRels("main"); !slices.Equal(got, want) {
		t.Errorf("may go: %q\nwant     %q", got, want)
	}
}

func TestPackageName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{"talk.key": true, "Photos Library.photoslibrary": true, "X.app": true,
		"docs": false, "3. Bills": false, "v1.2": false, "St. Gallen": false, ".claude": false, "end.": false} {
		if packageName(name) != want {
			t.Errorf("%q: %v", name, !want)
		}
	}
}

// moveHarness is a bridge whose vault runs on local folders, with brain
// main and its folder.
func moveHarness(t *testing.T) (h *harness, dir, local string) {
	t.Helper()
	local = t.TempDir()
	setenv(t, vaultLocalEnv, local)
	h = newHarness(t, vaultConfig)
	dir = h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	return h, dir, local
}

// free has the vault free bytes of the brain folders and waits for it.
func (h *harness) free(bytes int64) *movedStatus {
	h.t.Helper()
	h.b.vault.mu.Lock()
	if m := h.b.vault.status.Moved; m != nil {
		m.Last, m.Disks = nil, []movedDisk{} // a new day
	}
	h.b.vault.mu.Unlock()
	h.b.vault.freeUp(disk.Volume{ID: "core:main"}, 0, bytes, nil)
	return h.vaultWait("the move", func(st vaultStatus) bool { return st.Moved != nil && st.Moved.Last != nil && st.Job == "" }).Moved
}

func onDisk(p string) bool { _, err := os.Lstat(p); return err == nil }

// TestAMoveStopsForWork: a brain that starts to work keeps the rest, and a
// file that changed since it was listed stays.
func TestAMoveStopsForWork(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	file := h.oldFile(dir, "docs/budget.xlsx")
	h.startVault()
	asked := 0
	h.b.vault.busy = func(string) bool { asked++; return asked > 1 } // idle when listed
	if m := h.free(1); m.Files != 0 || m.Last.Error != "" || !onDisk(file) {
		t.Errorf("while it works: %+v, %+v", m, m.Last)
	}
	asked = 0
	h.b.vault.busy = func(string) bool {
		if asked++; asked == 2 {
			writeFile(t, file, "the owner saved it")
		}
		return false
	}
	if m := h.free(1); m.Files != 0 || m.Last.Error != "" || !onDisk(file) {
		t.Errorf("after an edit: %+v, %+v", m, m.Last)
	}
}

// TestOneBadFileDoesNotBlockTheMove: what counts is what went, and the
// owner hears of the first file even after a round without one.
func TestOneBadFileDoesNotBlockTheMove(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	h.startVault()
	if m := h.free(1); m.Files != 0 {
		t.Fatalf("%+v", m)
	}
	bad := h.oldFile(dir, "docs/bad.pdf")
	older := time.Now().Add(-200 * 24 * time.Hour)
	if err := errors.Join(os.Chtimes(bad, older, older), os.Chmod(bad, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(bad); err == nil {
		t.Skip("this user reads every file")
	}
	good, spare := h.oldFile(dir, "docs/good.pdf"), h.oldFile(dir, "docs/spare.pdf")
	m := h.free(1)
	if m.Files != 1 || !strings.Contains(m.Last.Error, "docs/bad.pdf stays on disk") || !onDisk(bad) || onDisk(good) == onDisk(spare) {
		t.Errorf("%+v, %+v", m, m.Last)
	}
	if got := strings.Join(updateTexts(h), "\n"); !strings.Contains(got, "moved a file") {
		t.Errorf("told: %s", got)
	}
}

// TestNoMoveWhileTheCleanupCannotRun: the caches come first.
func TestNoMoveWhileTheCleanupCannotRun(t *testing.T) {
	t.Parallel()
	setenv(t, vaultLocalEnv, t.TempDir())
	h, d, c := withCleaner(t, `{"vault": {"enabled": true, "hot_budget_gb": 3}, "disk": {"dry_run": false, "move_files": true}}`, 30*testGB)
	c.disks.views[0].Effective.DiskClean = nil
	file := h.oldFile(filepath.Join(h.home, "main"), "docs/a.pdf")
	h.startVault()
	c.look(t, d, time.Now())
	if st := h.vaultStatus(); st.Job != "" || st.Moved != nil || !onDisk(file) {
		t.Errorf("moved: %+v, job %q", st.Moved, st.Job)
	}
}

// TestMovedFilesAreFoundInAnySpelling, on the Files page too, where a
// moved file is listed and opening it brings it back.
func TestMovedFilesAreFoundInAnySpelling(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	h.oldFile(dir, "docs/"+norm.NFD.String("Müller.pdf"))
	h.oldFile(dir, "docs/plan.pdf")
	h.startVault()
	if m := h.free(1e6); m.Files != 2 {
		t.Fatalf("%+v, %+v", m, m.Last)
	}
	if w := h.Do(http.MethodPost, "/api/vault/get", map[string]any{"path": filepath.Join(dir, "docs", norm.NFC.String("müller.PDF"))}); w.Code != http.StatusOK {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	list := h.Do(http.MethodGet, "/api/files/list?root=brain:main&path=docs", nil).Body.String()
	if strings.Count(list, `"cloud":true`) != 1 || !strings.Contains(list, `"name":"plan.pdf"`) {
		t.Errorf("the folder: %s", list)
	}
	if got := h.Do(http.MethodGet, "/api/files/search?root=brain:main&path=&q=PLAN", nil).Body.String(); !strings.Contains(got, `"docs/plan.pdf"`) {
		t.Errorf("the search: %s", got)
	}
	if w := h.Do(http.MethodGet, "/api/files/view?root=brain:main&path=docs/plan.pdf", nil); w.Code != http.StatusOK || !onDisk(filepath.Join(dir, "docs", "plan.pdf")) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := h.Do(http.MethodGet, "/api/files/view?root=brain:main&path=docs/none.pdf", nil); w.Code != http.StatusNotFound {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// TestTheDriveBackupKnowsWhatMovedWithoutTheVault: from the index, or not
// at all, and then it deletes nothing. A file put back by hand is backed up.
func TestTheDriveBackupKnowsWhatMovedWithoutTheVault(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	h.oldFile(dir, "docs/a.pdf")
	h.oldFile(dir, "docs/b.pdf")
	h.startVault()
	if m := h.free(1e6); m.Files != 2 {
		t.Fatalf("%+v, %+v", m, m.Last)
	}
	check := func(what string, unknown bool, keep ...string) {
		t.Helper()
		s := withoutMoved(h.b.vault, BackupTargets(h.b.brainMgr.Brains(), nil))[0].Settings()
		if !slices.Equal(s.Keep, keep) || s.DeleteNothing != unknown {
			t.Errorf("%s: keeps %q, unknown %v", what, s.Keep, s.DeleteNothing)
		}
	}
	check("running", false, "/docs/a.pdf", "/docs/b.pdf")
	writeFile(t, filepath.Join(dir, "docs", "a.pdf"), "back by hand")
	check("one is back", false, "/docs/b.pdf")
	h.b.vault.Stop()
	check("stopped", false, "/docs/b.pdf")
	for _, x := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(h.b.vault.movedIndex("main") + x)
	}
	check("no index", true)
	if err := os.Remove(filepath.Join(dir, movedNoteName)); err != nil {
		t.Fatal(err)
	}
	check("nothing was moved", false)
}

// TestAnOldOrEmptyIndexIsMadeAgain: one that an interrupted start left
// empty, or that came back from a backup. The snapshots leave it out.
func TestAnOldOrEmptyIndexIsMadeAgain(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	h.oldFile(dir, "docs/a.pdf")
	h.startVault()
	h.free(1e6)
	db := h.b.vault.movedIndex("main")
	h.b.vault.Stop()
	old, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	h.startVault()
	h.oldFile(dir, "docs/b.pdf")
	h.free(1e6)
	for name, index := range map[string][]byte{"old": old, "empty": nil} {
		h.b.vault.Stop()
		for _, x := range []string{"-wal", "-shm"} {
			_ = os.Remove(db + x)
		}
		if err := os.WriteFile(db, index, 0o600); err != nil {
			t.Fatal(err)
		}
		h.startVault()
		_, run, err := h.b.vault.vault()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"docs/a.pdf", "docs/b.pdf"} {
			if m, _ := h.b.vault.movedFile(t.Context(), run, nil, "main", f); m == nil {
				t.Errorf("%s index: %s is lost", name, f)
			}
		}
	}
	if ex := dataDirExcludes(h.DataDir(), nil); !slices.Contains(ex, filepath.Dir(db)) {
		t.Errorf("the snapshots take the index: %q", ex)
	}
}

// TestForgetAMovedFile deletes both its copies, also of one that is back.
func TestForgetAMovedFile(t *testing.T) {
	t.Parallel()
	h, dir, local := moveHarness(t)
	file := h.oldFile(dir, "docs/passport.pdf")
	h.oldFile(dir, "docs/b.pdf")
	h.startVault()
	h.free(1e6)
	if w := h.Do(http.MethodPost, "/api/vault/get", map[string]any{"path": file}); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := h.Do(http.MethodPost, "/api/vault/forget", map[string]any{"prefix": filepath.Join(dir, "docs", "none.pdf")}); w.Code != http.StatusNotFound {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	copies := func() (n int) {
		for _, store := range []string{"cold-sealed", "second"} {
			for _, f := range []string{"passport.pdf", "b.pdf"} {
				if onDisk(filepath.Join(local, store, ".fridolin-vault", "brains", "main", "docs", f)) {
					n++
				}
			}
		}
		return n
	}
	for i, p := range []string{file, dir} {
		if w := h.Do(http.MethodPost, "/api/vault/forget", map[string]any{"prefix": p}); w.Code != http.StatusAccepted {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		st := h.vaultWait("forgotten", func(st vaultStatus) bool { return st.Job == "" && st.LastForget != nil && st.LastForget.Prefix == p })
		if st.LastForget.Forgotten != 1 || st.LastForget.Error != "" || copies() != 2-2*i {
			t.Errorf("%s: %+v, %d copies left", p, st.LastForget, copies())
		}
	}
	if !onDisk(file) || onDisk(filepath.Join(dir, movedNoteName)) {
		t.Error("the file went, or the list stays")
	}
}

// TestAMoveStopsAtWhatTheVaultFreed: on one disk, what the vault's own
// files gave is not taken from the brain folders again.
func TestAMoveStopsAtWhatTheVaultFreed(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	file := h.oldFile(dir, "docs/a.pdf")
	own := h.oldFile(h.DataDir(), "vault/documents/main/rec.pdf")
	recent := time.Now().Add(-20 * 24 * time.Hour) // too new for the vault's own policy
	if err := os.Chtimes(own, recent, recent); err != nil {
		t.Fatal(err)
	}
	h.startVault()
	if err := h.b.vault.Sync(); err != nil {
		t.Fatal(err)
	}
	h.vaultWait("the sync", func(st vaultStatus) bool { return st.Job == "" })
	if !onDisk(own) {
		t.Fatal("the vault evicted it by itself")
	}
	h.b.vault.freeUp(disk.Volume{ID: "core:data"}, 200_000, 200_000, nil)
	h.vaultWait("the move", func(st vaultStatus) bool { return st.Moved != nil && st.Moved.Last != nil && st.Job == "" })
	if onDisk(own) || !onDisk(file) {
		t.Errorf("on disk: the vault's own %v, the brain's %v", onDisk(own), onDisk(file))
	}
}

// TestNothingMovesWhileTheOwnersSessionsCannotBeRead (#1181): in the
// container without a node on the machine, or without ~/.claude/projects
// and ~/.codex/sessions, whether the owner used a file cannot be judged,
// and every file stays.
func TestNothingMovesWhileTheOwnersSessionsCannotBeRead(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	dir := h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	h.oldFile(dir, "contract.pdf")
	if files, err := h.b.vault.idleFiles(t.Context(), time.Now(), nil); err != nil || len(files) != 1 {
		t.Fatalf("with the sessions: %v, %v", files, err)
	}
	h.b.vault.container = true
	if files, err := h.b.vault.idleFiles(t.Context(), time.Now(), nil); !errors.Is(err, errOwnerSessionsUnknown) || len(files) != 0 {
		t.Errorf("in the container: %v, %v", files, err)
	}
	h.b.vault.container = false
	if err := os.RemoveAll(filepath.Join(h.b.cfgs.Get().Home, ".claude")); err != nil {
		t.Fatal(err)
	}
	if files, err := h.b.vault.idleFiles(t.Context(), time.Now(), nil); !errors.Is(err, errOwnerSessionsUnknown) || len(files) != 0 {
		t.Errorf("without ~/.claude: %v, %v", files, err)
	}
}

// containerCore is a core in its container, on a machine whose node cleans
// up and reads its owner's sessions, with a disk that is low and two files
// nobody used as far as the core can tell.
func containerCore(t *testing.T, dry bool) (h *harness, d *diskService, c *fakeCleaner, lease, scan string) {
	t.Helper()
	setenv(t, vaultLocalEnv, t.TempDir())
	h, d, c = withCleaner(t, fmt.Sprintf(`{"vault": {"enabled": true, "hot_budget_gb": 3}, "disk": {"dry_run": %v, "move_files": true}}`, dry), 30*testGB)
	dir := filepath.Join(h.home, "main")
	lease, scan = h.oldFile(dir, "docs/Lease 2019.pdf"), h.oldFile(dir, "docs/scan.jpg")
	// The harness's own ~/.claude/projects says nothing about the owner.
	h.b.vault.container = true
	h.startVault()
	return h, d, c, lease, scan
}

// TestTheNodeSaysWhatTheOwnersSessionsUsed: the core in its container asks
// the node on its machine, about its own files only, and what the owner
// used stays.
func TestTheNodeSaysWhatTheOwnersSessionsUsed(t *testing.T) {
	t.Parallel()
	h, d, c, lease, scan := containerCore(t, false)
	c.used = []string{"2019.pdf", "something-else.pdf"}
	c.look(t, d, time.Now())
	h.vaultWait("the move", func(st vaultStatus) bool { return st.Moved != nil && st.Moved.Last != nil && st.Job == "" })
	if !onDisk(lease) || onDisk(scan) {
		t.Errorf("on disk: the file the owner used %v, the other %v", onDisk(lease), onDisk(scan))
	}
	i := slices.IndexFunc(c.called(), func(s string) bool { return strings.HasPrefix(s, "aaa disk.sessions ") })
	if i < 0 {
		t.Fatalf("calls: %q", c.called())
	}
	var asked nodeproto.DiskSessionsParams
	if err := json.Unmarshal([]byte(strings.TrimPrefix(c.called()[i], "aaa disk.sessions ")), &asked); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked.Names, []string{"2019.pdf", "scan.jpg"}) || !slices.Equal(asked.Folders, []string{filepath.Join(h.home, "main")}) || time.Since(asked.Since).Round(time.Hour) != idleFileFor {
		t.Errorf("asked %+v", asked)
	}
}

// TestTheDryRunAsksTheNodeToo, and moves nothing.
func TestTheDryRunAsksTheNodeToo(t *testing.T) {
	t.Parallel()
	h, d, c, lease, scan := containerCore(t, true)
	report := func() string {
		t.Helper()
		c.look(t, d, time.Now().Add(24*time.Hour))
		var out []string
		for _, v := range d.volumes() {
			if v.Cleaned == nil {
				continue
			}
			for _, it := range v.Cleaned.Items {
				if it.Cloud {
					out = append(out, it.What+" "+it.Error)
				}
			}
		}
		return strings.Join(out, "\n")
	}
	c.used = []string{"2019.pdf"}
	if got := report(); !strings.HasPrefix(got, "1 files of brain main") {
		t.Errorf("reported: %s", got)
	}
	if st := h.vaultStatus(); st.Job != "" || st.Moved != nil || !onDisk(lease) || !onDisk(scan) {
		t.Errorf("a dry run moved: %+v, job %q", st.Moved, st.Job)
	}
}

// TestNothingMovesUntilTheNodeMayReadTheSessions: an approval of the
// cleanup from before does not say so, and neither does a node that has
// another disk just like the core's.
func TestNothingMovesUntilTheNodeMayReadTheSessions(t *testing.T) {
	t.Parallel()
	h, d, c, lease, scan := containerCore(t, true)
	d.Look(t.Context(), time.Now())
	find := func() (int, error) {
		files, err := h.b.vault.idleFiles(t.Context(), time.Now(), nil)
		return len(files), err
	}
	if n, err := find(); n != 2 || err != nil {
		t.Fatalf("approved: %d, %v", n, err)
	}
	refused := func(what, why string) {
		t.Helper()
		if n, err := find(); n != 0 || !errors.Is(err, errOwnerSessionsUnknown) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %d, %v", what, n, err)
		}
	}
	mac := &c.disks.views[0]
	mac.Effective.DiskClean = &nodeproto.DiskCleanCap{}
	refused("not approved", "mac-mini: reading your sessions waits for your approval")
	mac.Declared.DiskClean = &nodeproto.DiskCleanCap{}
	refused("an older node", "mac-mini: the node does not offer reading your sessions")
	mac.Declared.DiskClean, mac.Effective.DiskClean = &nodeproto.DiskCleanCap{Sessions: true}, &nodeproto.DiskCleanCap{Sessions: true}
	mac.Online = false
	refused("offline", "mac-mini: the node is offline")
	mac.Online = true
	c.lacks = "aaa"
	refused("another machine", "is not on this machine")

	// Next to the wrong one, the right one still answers.
	twin := *mac
	node := *mac.Node
	node.ID, node.Name = "bbb", "twin"
	twin.Node = &node
	c.disks.views = append(c.disks.views, twin)
	d.mu.Lock()
	v := d.st.Volumes[slices.IndexFunc(d.st.Volumes, func(v disk.Volume) bool { return v.Node == "aaa" })]
	v.ID, v.Node, v.Name = "node:bbb", "bbb", "twin"
	d.st.Volumes = append(d.st.Volumes, v)
	d.mu.Unlock()
	if n, err := find(); n != 2 || err != nil {
		t.Errorf("with the right node too: %d, %v", n, err)
	}
	if !onDisk(lease) || !onDisk(scan) {
		t.Error("something moved")
	}
}

// TestEachDiskGetsItsRound (#1186): a round on one disk does not hold
// another back, and a round that moved nothing holds back none.
func TestEachDiskGetsItsRound(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	h.startVault()
	round := func(vol string) {
		t.Helper()
		h.b.vault.freeUp(disk.Volume{ID: vol}, 0, 1, nil)
		h.vaultWait("the round", func(st vaultStatus) bool { return st.Job == "" })
	}
	round("core:main") // nothing to move yet
	a := h.oldFile(dir, "docs/a.pdf")
	if round("core:main"); onDisk(a) {
		t.Fatal("a round that moved nothing held the disk back")
	}
	b := h.oldFile(dir, "docs/b.pdf")
	if round("core:main"); !onDisk(b) {
		t.Error("the same disk got a second round the same day")
	}
	if round("core:data"); onDisk(b) {
		t.Error("another disk waits for the first one's day")
	}
}

// TestTheDayHoldsAcrossRestarts (#1204): a disk's round is kept with the
// saved status, so neither a restart nor the core's disk changing from its
// node's ID to the core's own gives it a second one the same day.
func TestTheDayHoldsAcrossRestarts(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	h.startVault()
	asNode := disk.Volume{ID: "node:aaa", Core: true, Space: disk.Space{Total: 500_000_000_000}}
	asCore := asNode
	asCore.ID = "core:main"
	round := func(vol disk.Volume) {
		t.Helper()
		h.b.vault.freeUp(vol, 0, 1, nil)
		h.vaultWait("the round", func(st vaultStatus) bool { return st.Job == "" })
	}
	a := h.oldFile(dir, "docs/a.pdf")
	if round(asNode); onDisk(a) {
		t.Fatal("nothing moved")
	}
	vs := h.b.vault
	restarted := newVaultService(vs.cfgs, vs.env, vs.container, vs.log, vs.brains, vs.openMedia)
	for _, vol := range []disk.Volume{asNode, asCore} {
		if !restarted.movedLately(vol) {
			t.Errorf("after a restart, %s may have another round", vol.ID)
		}
	}
	b := h.oldFile(dir, "docs/b.pdf")
	if round(asCore); !onDisk(b) {
		t.Error("the disk got a second round under the core's ID")
	}
	other := disk.Volume{ID: "node:bbb", Core: true, Space: disk.Space{Total: 2_000_000_000_000}}
	if round(other); onDisk(b) {
		t.Error("another disk waits for the first one's day")
	}
}

// TestAnOldStatusHoldsEveryDisk (#1204): a status saved before the rounds
// were kept by disk holds every disk back on the day of its last round.
func TestAnOldStatusHoldsEveryDisk(t *testing.T) {
	t.Parallel()
	h, _, _ := moveHarness(t)
	vs := h.b.vault
	file := vs.statusPath()
	for at, want := range map[time.Time]bool{time.Now().Add(-time.Hour): true, time.Now().Add(-25 * time.Hour): false} {
		old := fmt.Sprintf(`{"enabled":true,"moved":{"files":3,"bytes":30,"last":{"at":%q,"files":3,"bytes":30}}}`, at.UTC().Format(time.RFC3339))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, file, old)
		loaded := newVaultService(vs.cfgs, vs.env, vs.container, vs.log, vs.brains, vs.openMedia)
		if m := loaded.status.Moved; m == nil || m.Files != 3 {
			t.Fatalf("the old status did not load: %+v", m)
		}
		for _, id := range []string{"core:main", "node:aaa"} {
			if got := loaded.movedLately(disk.Volume{ID: id, Core: true}); got != want {
				t.Errorf("a round %s ago: %s held back %v", time.Since(at).Round(time.Hour), id, got)
			}
		}
	}
}

// TestOneRoundMovesItsMostInAll (#1187): what the vault's own files gave
// counts toward the round's bound.
func TestOneRoundMovesItsMostInAll(t *testing.T) {
	t.Parallel()
	h, dir, _ := moveHarness(t)
	file := h.oldFile(dir, "docs/a.pdf")
	own := h.oldFile(h.DataDir(), "vault/documents/main/rec.pdf")
	recent := time.Now().Add(-20 * 24 * time.Hour)
	if err := os.Chtimes(own, recent, recent); err != nil {
		t.Fatal(err)
	}
	h.startVault()
	if err := h.b.vault.Sync(); err != nil {
		t.Fatal(err)
	}
	h.vaultWait("the sync", func(st vaultStatus) bool { return st.Job == "" })
	h.b.vault.roundMost = 300_000 // the vault's own file alone
	h.b.vault.freeUp(disk.Volume{ID: "core:data"}, 10_000_000, 10_000_000, nil)
	h.vaultWait("the move", func(st vaultStatus) bool { return st.Moved != nil && st.Moved.Last != nil && st.Job == "" })
	if onDisk(own) || !onDisk(file) {
		t.Errorf("on disk: the vault's own %v, the brain's %v", onDisk(own), onDisk(file))
	}
}
