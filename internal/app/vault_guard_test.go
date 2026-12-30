package app

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/snapshot"
)

// TestGuardAndLeftOutFiles takes nightly snapshots with the real restic
// while a brain folder changes: files left out of the backups do not count
// as deleted, the rest does as before, and a whole brain folder that stays
// out still holds pruning.
func TestGuardAndLeftOutFiles(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs restic")
	}
	bin := findVaultTool("restic")
	if bin == "" {
		t.Skip("restic is not installed")
	}
	const clone, notes = "projects/clone", "memories"
	all := manifest.Backup{Enabled: true}
	exclude := func(x ...string) manifest.Backup { return manifest.Backup{Enabled: true, Exclude: x} }
	fill := func(t *testing.T, dir string, n int) {
		for i := range n {
			writeFile(t, filepath.Join(dir, strconv.Itoa(i%7), strconv.Itoa(i)+".md"), dir+strconv.Itoa(i))
		}
	}
	remove := func(t *testing.T, dir string) {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	type step struct {
		do   func(t *testing.T, brain string)
		held bool // whether pruning is on hold after the next snapshot
	}
	set := func(b manifest.Backup) func(*testing.T, string) {
		return func(t *testing.T, brain string) { writeBrainJSON(t, brain, "notes", b) }
	}
	gone := func(t *testing.T, brain string) { remove(t, filepath.Join(brain, clone)) }
	for name, steps := range map[string][]step{
		"a folder is left out": {{set(exclude("/" + clone + "/")), false}},
		"left out by a pattern, and gone as well": {{func(t *testing.T, brain string) {
			set(exclude("clone/"))(t, brain)
			gone(t, brain)
		}, false}},
		"other files go at the same time, and come back": {
			{func(t *testing.T, brain string) {
				set(exclude("/"+clone+"/"))(t, brain)
				remove(t, filepath.Join(brain, notes))
			}, true},
			{func(*testing.T, string) {}, true},
			{func(t *testing.T, brain string) { fill(t, filepath.Join(brain, notes), 40) }, false},
		},
		"left out once it was gone":    {{gone, true}, {set(exclude("/" + clone + "/")), false}},
		"another folder is left out":   {{gone, true}, {set(exclude("/projects/other/")), true}},
		"the brain.json breaks":        {{func(t *testing.T, brain string) { writeFile(t, filepath.Join(brain, manifest.File), "{") }, true}, {set(all), false}},
		"the backup is off":            {{set(manifest.Backup{}), true}},
		"an exclude is not understood": {{set(exclude("{{x}}")), true}},
		"files become links": {{func(t *testing.T, brain string) {
			for i := range 100 {
				p := filepath.Join(brain, clone, strconv.Itoa(i%7), strconv.Itoa(i)+".md")
				remove(t, p)
				if err := os.Symlink("x", p); err != nil {
					t.Fatal(err)
				}
			}
			set(exclude("*.log"))(t, brain)
		}, true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			data, brain := filepath.Join(home, "data"), filepath.Join(home, "notes")
			fill(t, filepath.Join(brain, notes), 40)
			fill(t, filepath.Join(brain, clone), 100)
			writeFile(t, filepath.Join(brain, "run.log"), "log")
			fill(t, filepath.Join(data, "audit"), 5)
			m := writeBrainJSON(t, brain, "notes", all)
			writeFile(t, filepath.Join(home, "config.json"), `{"data_dir": "`+filepath.ToSlash(data)+`"}`)
			cfgs, err := config.Open(filepath.Join(home, "config.json"), config.Options{GOOS: runtime.GOOS,
				Paths: config.Paths{Home: home, DefaultDataDir: data}, Getenv: func(string) string { return "" }})
			if err != nil {
				t.Fatal(err)
			}
			v := newVaultService(cfgs, envOf(t), false, slog.New(slog.DiscardHandler),
				func() []vaultBrain { return []vaultBrain{{ID: "notes", Dir: brain, Manifest: m}} }, nil)
			vs := newVaultSnapshots(v, &vaultRun{b: vaultBackends{restic: &snapshot.Restic{Binary: bin, Repo: filepath.Join(home, "repo"),
				Env: []string{"RESTIC_PASSWORD=x", "HOME=" + home, "PATH=/usr/bin:/bin"}}}}, cfgs.Get())
			vs.snapshotLocked(context.Background(), snapshotNightly)
			for i, s := range append([]step{{func(*testing.T, string) {}, false}}, steps...) {
				before := vs.state().LastPrune
				s.do(t, brain)
				vs.snapshotLocked(context.Background(), snapshotNightly)
				st := vs.state()
				if st.Last.Error != "" || st.LastPrune == nil || st.LastPrune.Error != "" {
					t.Fatalf("step %d: snapshot %+v, prune %+v", i, st.Last, st.LastPrune)
				}
				if held, pruned := st.DeletionHold != nil, st.LastPrune != before; held != s.held || pruned == held {
					t.Fatalf("step %d: held %v, want %v; pruned %v; %d files", i, held, s.held, pruned, st.Last.Files)
				}
			}
		})
	}
}

// TestLeftOutBy: what a snapshot is told to leave out counts as left out,
// except a whole brain folder.
func TestLeftOutBy(t *testing.T) {
	t.Parallel()
	l := vaultLayout{backups: map[string]brainBackup{"/b/notes": {}, "/b/off": {Skip: "its backup is off"}}}
	excludes := []string{"/b/notes/**/node_modules", "/b/notes/tmp", "/b/off", "*.lock", "/data/core/drill-*"}
	leftOut := l.leftOutBy(excludes)
	for file, want := range map[string]bool{
		"/b/notes/tmp/a": true, "/b/notes/x/node_modules/y/z.js": true, "/data/x/y.lock": true, "/data/core/drill-1/a": true,
		"/b/notes/a.md": false, "/b/notes/x/tmp/a": false, "/b/off/a.md": false, "/b/off/tmp/a": false, "/data/config.json": false,
	} {
		if got := leftOut(file); got != want {
			t.Errorf("leftOut(%q) = %v, want %v", file, got, want)
		}
	}
	if !slices.Contains(excludes, "/b/off") {
		t.Error("it changed the excludes")
	}
}
