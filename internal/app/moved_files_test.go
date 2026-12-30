package app

import (
	"context"
	"encoding/json"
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
	"github.com/Icewater1337/fridolin/internal/manifest"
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
	h.b.vault.freeUp(0, 1, nil)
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

func TestNamesInToolCalls(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	writeFile(t, p, strings.Join([]string{
		`{"message":{"content":[{"type":"tool_use","input":{"command":"cp 'My Scan (2).PDF' /tmp/out.zip; ls *.jpg"}}]}}`,
		`{"message":{"content":[{"type":"text","text":"see only-said.pdf"}]}}`,
		`{"message":{"content":[{"type":"tool_use","input":{"file_path":"/x/Mu` + "\u0308" + `ller.pdf."}}]}}`,
		`{"payload":{"type":"function_call","arguments":"{\"command\":[\"open\",\"a/b.docx\"]}"}}`,
		`{"half":"type":"tool_use`,
	}, "\n"))
	used := map[string]bool{}
	if err := namedIn(p, used); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"My Scan (2).pdf", "out.zip", "Müller.pdf", "b.docx"} {
		if !used[fileWord(name)] {
			t.Errorf("%s (%s) does not count as used: %v", name, fileWord(name), used)
		}
	}
	for _, name := range []string{"only-said.pdf", "Scan.pdf"} {
		if used[fileWord(name)] {
			t.Errorf("%s counts as used", name)
		}
	}
}

func TestDriveFilterKeepsAMovedFileOnly(t *testing.T) {
	t.Parallel()
	got := backup.BrainFilter([]string{"tmp/", "/" + backup.Literal(`a [b] {c}*?\.pdf`)}, true)
	if want := "- tmp/**\n- /a \\[b\\] \\{c\\}\\*\\?\\\\.pdf\n"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}
