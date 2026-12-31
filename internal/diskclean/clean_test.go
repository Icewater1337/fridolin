package diskclean

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

var now = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

// put writes a file of size bytes that was last written age ago.
func put(t *testing.T, path string, size int, age time.Duration) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
		t.Fatal(err)
	}
	return path
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// machine is a home folder of its own, with programs that answer from
// says and are noted in ran.
func machine(t *testing.T, says map[string]string) (Machine, *[]string) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ran := &[]string{}
	return Machine{
		Home: home, Cache: filepath.Join(home, "Library", "Caches"), Now: func() time.Time { return now },
		Find: func(p string) string {
			for call := range says {
				if strings.HasPrefix(call, p+" ") {
					return "/bin/" + p
				}
			}
			return ""
		},
		Run: func(_ context.Context, argv ...string) ([]byte, error) {
			call := strings.Join(append([]string{filepath.Base(argv[0])}, argv[1:]...), " ")
			*ran = append(*ran, call)
			out, ok := says[call]
			if !ok {
				return nil, errors.New("unexpected: " + call)
			}
			return []byte(out), nil
		},
		OpenFiles: func(context.Context) ([]string, error) { return nil, nil },
	}, ran
}

func TestCleanTakesOnlyWhatTheListNames(t *testing.T) {
	m, _ := machine(t, nil)
	hash := strings.Repeat("ab", 32)
	in := func(rel string) string { return filepath.Join(m.Home, rel) }
	old := put(t, in("Library/Caches/go-build/ab/"+hash+"-a"), 5000, 48*time.Hour)
	recent := put(t, in("Library/Caches/go-build/ab/"+hash+"-d"), 5000, 3*time.Hour)
	busy := put(t, in("Library/Caches/go-build/cd/"+hash+"-d"), 5000, time.Hour)
	corpus := put(t, in("Library/Caches/go-build/fuzz/example.com/FuzzX/"+hash), 5000, 1000*time.Hour)
	sandbox := put(t, in(".cache/fridolin-sbx/one/gobuild/ab/"+hash+"-a"), 5000, 48*time.Hour)
	npm := put(t, in(".npm/_cacache/content-v2/sha512/aa/bb/cc"), 5000, 3*time.Hour)
	models := put(t, in(".cache/huggingface/model.bin"), 5000, 1000*time.Hour)
	key := put(t, in(".ssh/id_ed25519"), 400, 1000*time.Hour)
	data := put(t, in(".fridolin/bridge.db"), 5000, 1000*time.Hour)
	outside := put(t, filepath.Join(t.TempDir(), hash+"-a"), 5000, 1000*time.Hour)
	if err := os.Symlink(filepath.Dir(outside), in("Library/Caches/go-build/ef")); err != nil {
		t.Fatal(err)
	}
	all := []string{old, recent, busy, corpus, sandbox, npm, models, key, data, outside}
	left := func() (out []string) {
		for _, p := range all {
			if exists(p) {
				out = append(out, p)
			}
		}
		return out
	}

	dry := m.Clean(t.Context(), nodeproto.DiskCleanParams{All: true, DryRun: true})
	if len(left()) != len(all) {
		t.Fatalf("a dry run deleted something, left: %v", left())
	}
	if len(dry) != 3 || dry[0].Bytes == 0 {
		t.Errorf("the dry run would delete %+v", dry)
	}
	m.Clean(t.Context(), nodeproto.DiskCleanParams{})
	if want := []string{recent, busy, corpus, npm, models, key, data, outside}; !slices.Equal(left(), want) {
		t.Errorf("after the first stage: %v, want %v", left(), want)
	}
	m.Clean(t.Context(), nodeproto.DiskCleanParams{All: true})
	if want := []string{busy, corpus, models, key, data, outside}; !slices.Equal(left(), want) {
		t.Errorf("after the second stage: %v, want %v", left(), want)
	}
}

func TestCleanKeepsTheImagesInUseAndTheNewestTwo(t *testing.T) {
	m, ran := machine(t, map[string]string{
		"docker image ls --format {{.ID}}\t{{.Repository}}:{{.Tag}}\t{{.Size}} fridolin-core": "a5\tfridolin-core:v5\t3.56GB\na4\tfridolin-core:v4\t3.56GB\n" +
			"a3\tfridolin-core:v3\t3.56GB\na2\tfridolin-core:v2\t3.5GB\na1\tfridolin-core:v1\t3.5GB\n",
		"docker ps --all --format {{.Image}}":                   "fridolin-core:v3\npostgres:17\n",
		"docker image rm fridolin-core:v2":                      "",
		"docker builder prune --all --force --filter until=24h": "ID\tRECLAIMABLE\tSIZE\nx\ttrue\t2.5GB\nTotal:\t2.5GB\n",
		"brew cleanup": "==> This operation has freed approximately 331.4MB of disk space.\n",
	})
	items := m.Clean(t.Context(), nodeproto.DiskCleanParams{})
	if len(items) != 4 {
		t.Fatalf("items: %+v", items)
	}
	if it := items[0]; it.What != "the core's old image fridolin-core:v2" || it.Bytes != 3.5e9 || it.Error != "" {
		t.Errorf("v2: %+v", it)
	}
	// The one docker refuses to remove is reported, and the rest goes on.
	if it := items[1]; !strings.Contains(it.Error, "unexpected: docker image rm fridolin-core:v1") || it.Bytes != 0 {
		t.Errorf("v1: %+v", it)
	}
	if items[2].Bytes != 2.5e9 || items[3].Bytes != 331.4e6 {
		t.Errorf("the build cache and Homebrew: %+v", items[2:])
	}
	for _, call := range *ran {
		if strings.Contains(call, "rm fridolin-core:v3") || strings.Contains(call, "rm fridolin-core:v4") || strings.Contains(call, "rm fridolin-core:v5") {
			t.Errorf("ran %q", call)
		}
	}
}

func TestDryRunRunsNothingThatDeletes(t *testing.T) {
	m, ran := machine(t, map[string]string{
		"docker image ls --format {{.ID}}\t{{.Repository}}:{{.Tag}}\t{{.Size}} fridolin-core": "a3\tfridolin-core:v3\t3GB\na2\tfridolin-core:v2\t3GB\na1\tfridolin-core:v1\t3GB\n",
		"docker ps --all --format {{.Image}}":                                                 "",
		"docker system df --format {{.Type}}\t{{.Reclaimable}}":                               "Images\t12GB (50%)\nBuild Cache\t5.1GB\n",
		"brew cleanup --prune=all --dry-run":                                                  "==> This operation would free approximately 10MB of disk space.\n",
		"uv cache prune":                                                                      "",
	})
	items := m.Clean(t.Context(), nodeproto.DiskCleanParams{All: true, DryRun: true})
	if len(items) != 3 || items[0].Bytes != 3e9 || items[1].Bytes != 5.1e9 || items[2].Bytes != 10e6 {
		t.Errorf("items: %+v", items)
	}
	for _, call := range *ran {
		if strings.Contains(call, " rm ") || strings.Contains(call, "prune --") || strings.HasPrefix(call, "uv") {
			t.Errorf("a dry run ran %q", call)
		}
	}
}

// repos sets up a home folder with repositories, and git for real.
func repos(t *testing.T) (m Machine, in func(string) string) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	m, _ = machine(t, nil)
	m.Find = func(p string) string {
		if p == "git" {
			return git
		}
		return ""
	}
	m.Run = host{environ: os.Environ()}.run
	in = func(rel string) string { return filepath.Join(m.Home, rel) }
	for repo, ignore := range map[string]string{"os": "out/\nold.txt\n", "work/app": "/build\n", ".hidden/repo": "out/\n"} {
		put(t, in(repo+"/.gitignore"), 0, 0)
		if err := os.WriteFile(in(repo+"/.gitignore"), []byte(ignore), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(git, "init", "-q", in(repo)).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
	}
	return m, in
}

func candidates(t *testing.T, m Machine) []string {
	t.Helper()
	var got []string
	err := m.eachCandidate(t.Context(), func(repo, path string) error {
		if f, err := m.inspect(t.Context(), repo, path); err == nil {
			rel, _ := filepath.Rel(m.Home, path)
			got = append(got, rel)
			if f.Repo != repo {
				t.Errorf("%s: repo %s", path, f.Repo)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	return got
}

func TestFoldersAreOnlyIgnoredBuildOutput(t *testing.T) {
	m, in := repos(t)
	put(t, in("os/out/disk.img"), 9000, 72*time.Hour)
	put(t, in("os/out/vm/id_ed25519"), 400, 72*time.Hour)
	put(t, in("os/out/vm/id_ed25519.pub"), 100, 72*time.Hour)
	put(t, in("os/build/not-ignored"), 10, 0)
	put(t, in("os/data/big"), 10, 0)
	put(t, in("work/app/build/app.apk"), 10, 0)
	put(t, in("out/no-repo"), 10, 0)
	put(t, in(".hidden/repo/out/x"), 10, 0)
	put(t, in("Documents/repo/out/x"), 10, 0)
	if got, want := candidates(t, m), []string{"os/out", "work/app/build"}; !slices.Equal(got, want) {
		t.Fatalf("candidates %v, want %v", got, want)
	}
	f, err := m.inspect(t.Context(), in("os"), in("os/out"))
	if err != nil || f.Bytes < 9000 || !f.Changed.Equal(now.Add(-72*time.Hour)) || !slices.Equal(f.Keys, []string{"vm/id_ed25519"}) {
		t.Errorf("os/out: %+v, %v", f, err)
	}
	// A file git tracks in it, or a repository of its own, keeps a folder.
	if out, err := exec.Command("git", "-C", in("work/app"), "add", "-f", "build/app.apk").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	put(t, in("os/out/src/.git/HEAD"), 10, 0)
	if got := candidates(t, m); len(got) != 0 {
		t.Errorf("candidates %v, want none", got)
	}
}

func TestRemoveLooksAgain(t *testing.T) {
	m, in := repos(t)
	put(t, in("os/out/disk.img"), 9000, 72*time.Hour)
	put(t, in("os/src/main.go"), 10, 0)
	inUse := []string{in("os/out/disk.img")}
	m.OpenFiles = func(context.Context) ([]string, error) { return inUse, nil }
	if _, err := m.Remove(t.Context(), in("os/out")); err == nil || !strings.Contains(err.Error(), "using it") {
		t.Errorf("in use: %v", err)
	}
	inUse = []string{in("os/output/x")}
	for _, path := range []string{in("os/src"), in("os"), in("os/out/../src"), m.Home, "/", in(".hidden/repo/out"), "os/out"} {
		if _, err := m.Remove(t.Context(), path); !errors.Is(err, ErrNotAFolder) {
			t.Errorf("Remove(%s): %v", path, err)
		}
	}
	m.OpenFiles = func(context.Context) ([]string, error) { return nil, errors.New("no lsof here") }
	if _, err := m.Remove(t.Context(), in("os/out")); err == nil {
		t.Error("removed a folder without knowing whether it is in use")
	}
	m.OpenFiles = func(context.Context) ([]string, error) { return inUse, nil }
	n, err := m.Remove(t.Context(), in("os/out"))
	if err != nil || n < 9000 || exists(in("os/out")) || !exists(in("os/src/main.go")) {
		t.Errorf("Remove = %d, %v; out %v, src %v", n, err, exists(in("os/out")), exists(in("os/src/main.go")))
	}
}

func TestOpenFilesSeesThisTest(t *testing.T) {
	f, err := os.Open("clean_test.go")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	open, err := host{environ: os.Environ()}.openFiles(t.Context())
	if err != nil {
		t.Skipf("this machine cannot tell: %v", err)
	}
	if !slices.Contains(open, filepath.Join(dir, "clean_test.go")) {
		t.Errorf("the open file is not among the %d open ones", len(open))
	}
}

func TestSweepEntriesTakesWholeOldEntries(t *testing.T) {
	dir := t.TempDir()
	in := func(rel string) string { return filepath.Join(dir, rel) }
	put(t, in("old/a/b"), 5000, 200*time.Hour)
	put(t, in("mixed/old"), 5000, 200*time.Hour)
	put(t, in("mixed/new"), 5000, time.Hour)
	put(t, in("old-file"), 5000, 200*time.Hour)
	outside := put(t, filepath.Join(t.TempDir(), "kept"), 10, 200*time.Hour)
	if err := os.Symlink(filepath.Dir(outside), in("link")); err != nil {
		t.Fatal(err)
	}
	// Folders were made just now; only what the files say counts here.
	changed := func(fi os.FileInfo) time.Time {
		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return now.Add(-300 * time.Hour)
		}
		return fi.ModTime()
	}
	for _, dry := range []bool{true, false} {
		n, err := SweepEntries(t.Context(), dir, now.Add(-7*24*time.Hour), changed, dry)
		if err != nil || n < 10000 || n > 100000 {
			t.Errorf("dry %v: %d, %v", dry, n, err)
		}
		if exists(in("old/a/b")) != dry || exists(in("old-file")) != dry || !exists(in("mixed/old")) || !exists(outside) {
			t.Errorf("dry %v: old %v, old-file %v, mixed %v, outside %v", dry, exists(in("old")), exists(in("old-file")), exists(in("mixed/old")), exists(outside))
		}
	}
}

// An lsof that was killed or failed otherwise may have listed only part of
// the open files: that counts as not knowing, exit 1 alone does not.
func TestOpenFilesTrustsOnlyLsofsExitOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell script for lsof")
	}
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir()) // so that find takes the fake in ~/.local/bin
	for script, ok := range map[string]bool{
		"echo n/other/file; exit 1":     true,
		"echo n/other/file; exit 2":     false,
		"echo n/other/file; kill -9 $$": false,
	} {
		lsof := put(t, filepath.Join(home, ".local/bin/lsof"), 0, 0)
		if err := os.WriteFile(lsof, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lsof, 0o700); err != nil {
			t.Fatal(err)
		}
		open, err := host{home: home}.openFiles(t.Context())
		if got := err == nil && slices.Equal(open, []string{"/other/file"}); got != ok {
			t.Errorf("%s: openFiles = %v, %v", script, open, err)
		}
	}
}
