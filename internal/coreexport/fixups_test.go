package coreexport

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
)

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const nativeConfig = `{
  "data_dir": "~/.fridolin",
  "claude_path": "~/private/claude-wrapper.sh",
  "codex_path": "codex",
  "agent_provider": "codex",
  "brain_dirs": [{"path": "~/Personal", "approved": {"id": "personal"}}],
  "sandbox": {"enabled": true, "credentials_dir": "~/.secrets", "allow_paths": ["~/shared"]},
  "plaud": {"enabled": true, "cli_path": "/Users/you/.nvm/versions/node/v24/bin/plaud", "brain_access": true},
  "backup": {"enabled": true, "root": "fridolin-backup"},
  "unknown_setting": {"kept": 1}
}`

func TestFixupsOfAMoveFromANativeInstall(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.json", nativeConfig, 0o600)
	notes, err := ResetProgramPaths(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 || !strings.Contains(notes[0], "claude_path was ~/private/claude-wrapper.sh, a program of the Mac: now /usr/local/bin/claude") {
		t.Errorf("notes %q", notes)
	}
	notes, err = AddAllowPaths(dir, []string{"~/private", "~/shared"})
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "~/private") {
		t.Fatalf("allow paths: %q %v", notes, err)
	}
	c := readJSON(t, filepath.Join(dir, "config.json"))
	if c["claude_path"] != "/usr/local/bin/claude" {
		t.Errorf("claude_path %v, want the image's", c["claude_path"])
	}
	if c["codex_path"] != "codex" {
		t.Error("a bare program name was removed")
	}
	plaud := c["plaud"].(map[string]any)
	if _, ok := plaud["cli_path"]; ok || plaud["brain_access"] != true {
		t.Errorf("plaud %v", plaud)
	}
	sb := c["sandbox"].(map[string]any)
	if got := sb["allow_paths"].([]any); len(got) != 2 || got[1] != "~/private" || sb["credentials_dir"] != "~/.secrets" {
		t.Errorf("sandbox %v", sb)
	}
	if c["unknown_setting"] == nil {
		t.Error("a setting this version does not know was dropped")
	}
	// Nothing to do the second time: the file stays as it is.
	before, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if notes, _ := ResetProgramPaths(dir); len(notes) != 0 {
		t.Errorf("second run: %q", notes)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(after) != string(before) {
		t.Error("a run that changed nothing rewrote the file")
	}

	// The way back takes the Mac's values from the native config again.
	if _, err := FixDataDir(dir, ""); err != nil {
		t.Fatal(err)
	}
	notes, err = RestoreHostKeys(dir, []byte(nativeConfig))
	if err != nil {
		t.Fatal(err)
	}
	c = readJSON(t, filepath.Join(dir, "config.json"))
	if c["data_dir"] != "~/.fridolin" || c["claude_path"] != "~/private/claude-wrapper.sh" || c["plaud"].(map[string]any)["cli_path"] == nil {
		t.Errorf("not restored (%q): %v", notes, c)
	}
	if got := c["sandbox"].(map[string]any)["allow_paths"].([]any); len(got) != 1 {
		t.Errorf("allow_paths %v", got)
	}
}

// The live bug: the Mac's codex_path was removed, and the sandbox was
// handed the bare "codex", which bubblewrap refuses. The agent CLIs now
// get the image's absolute paths, as container/Dockerfile installs them.
func TestResetProgramPathsGivesTheAgentsTheImagesPaths(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.json", `{"claude_path": "/Users/you/bin/claude", "codex_path": "/Users/you/.nvm/versions/node/v24/bin/codex", "backup": {"rclone_path": "/opt/homebrew/bin/rclone"}}`, 0o600)
	notes, err := ResetProgramPaths(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"claude_path was /Users/you/bin/claude, a program of the Mac: now /usr/local/bin/claude, the image's own",
		"codex_path was /Users/you/.nvm/versions/node/v24/bin/codex, a program of the Mac: now /usr/local/bin/codex, the image's own",
		"backup.rclone_path was /opt/homebrew/bin/rclone, a program of the Mac: removed, so the bridge runs the image's own from its PATH",
	}
	if strings.Join(notes, "\n") != strings.Join(want, "\n") {
		t.Errorf("notes\n%s\nwant\n%s", strings.Join(notes, "\n"), strings.Join(want, "\n"))
	}
	c := readJSON(t, filepath.Join(dir, "config.json"))
	if c["claude_path"] != "/usr/local/bin/claude" || c["codex_path"] != "/usr/local/bin/codex" {
		t.Errorf("agents %v %v", c["claude_path"], c["codex_path"])
	}
	if _, ok := c["backup"].(map[string]any)["rclone_path"]; ok {
		t.Error("rclone_path stayed")
	}
	if notes, _ := ResetProgramPaths(dir); len(notes) != 0 {
		t.Errorf("second run: %q", notes)
	}
	dockerfile, err := os.ReadFile(filepath.Join("..", "..", "container", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ImagePrograms {
		if !strings.Contains(string(dockerfile), " "+p+" ") && !strings.Contains(string(dockerfile), " "+p+"\n") {
			t.Errorf("container/Dockerfile does not install %s", p)
		}
	}
}

func TestForRehearsal(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.json", nativeConfig, 0o600)
	if _, err := ForRehearsal(dir); err != nil {
		t.Fatal(err)
	}
	c := readJSON(t, filepath.Join(dir, "config.json"))
	if c["claude_path"] != "/usr/bin/false" || c["codex_path"] != "/usr/bin/false" {
		t.Errorf("agents %v %v", c["claude_path"], c["codex_path"])
	}
	if c["plaud"].(map[string]any)["enabled"] != false || c["backup"].(map[string]any)["enabled"] != false {
		t.Error("plaud or the backup stayed on")
	}
	if _, ok := c["vault"]; ok {
		t.Error("a section that was not there was added")
	}
}

func TestFixupsWithoutAConfig(t *testing.T) {
	if notes, err := ResetProgramPaths(t.TempDir()); err != nil || notes != nil {
		t.Errorf("%q %v", notes, err)
	}
}

// A native install's export carries media/ and its Codex state's SQLite
// databases, consistently, and leaves its own migration/ snapshots out.
func TestExportOfANativeInstall(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.json", nativeConfig, 0o600)
	write(t, dir, "media/plaud/rec.m4a", "audio", 0o600)
	write(t, dir, "migration/bridge.db.pre-move", "old", 0o600)
	write(t, dir, "migration/old/bridge.db", "not a database", 0o600)
	if err := os.MkdirAll(filepath.Join(dir, "brains", "personal", "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	liveDB(t, filepath.Join(dir, "brains", "personal", "codex", "state_5.sqlite"), "codex-thread")
	write(t, dir, "brains/personal/codex/auth.json", "{}", 0o600)
	st := newMemStore()
	id := identity(t)
	res, err := Export(context.Background(), dir, []age.Recipient{id.Recipient()}, st, ExportOptions{
		DB: sqliteDB{}, IncludeMedia: true, TempDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.Manifest.Databases, "brains/personal/codex/state_5.sqlite") {
		t.Errorf("databases %q", res.Manifest.Databases)
	}
	if _, err := os.Stat(filepath.Join(dir, "core")); err == nil {
		t.Error("the export wrote core/ into the data dir it read")
	}
	staging := filepath.Join(t.TempDir(), "s")
	if _, err := Import(context.Background(), st, []age.Identity{id}, staging, ImportOptions{DB: sqliteDB{}}); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]bool{"media/plaud/rec.m4a": true, "brains/personal/codex/auth.json": true, "migration": false} {
		if _, err := os.Stat(filepath.Join(staging, rel)); (err == nil) != want {
			t.Errorf("%s in the import: %v, want %v", rel, err == nil, want)
		}
	}
}

func TestActivateWithAsideAndKeep(t *testing.T) {
	noLock := func(string) (func(), error) { return func() {}, nil }
	target := t.TempDir()
	write(t, target, "bridge.db", "old", 0o600)
	write(t, target, "migration/earlier/x", "kept", 0o600)
	staged := filepath.Join(target, "migration", "now", "staged")
	write(t, staged, "bridge.db", "new", 0o600)
	aside := filepath.Join(target, "migration", "now", "replaced")
	if err := ActivateWith(staged, target, ActivateOptions{Force: true, Now: t0, Lock: noLock, Aside: aside, Keep: []string{"migration"}}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(aside, "bridge.db")); string(data) != "old" {
		t.Error("the old bridge.db is not aside")
	}
	if data, _ := os.ReadFile(filepath.Join(target, "bridge.db")); string(data) != "new" {
		t.Error("the new bridge.db is not in place")
	}
	if data, _ := os.ReadFile(filepath.Join(target, "migration", "earlier", "x")); string(data) != "kept" {
		t.Error("migration/ moved")
	}
}

func TestFixDataDirBrainObjects(t *testing.T) {
	dir := t.TempDir()
	present := t.TempDir()
	write(t, dir, "config.json", `{"data_dir": "/old", "brain_dirs": [{"path": "/nowhere/brain"}, {"path": "`+present+`"}, "/nowhere/other"]}`, 0o600)
	warnings, err := FixDataDir(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "/nowhere/brain") || !strings.Contains(joined, "/nowhere/other") || strings.Contains(joined, present) {
		t.Errorf("warnings %q", warnings)
	}
}

// TestFixDataDirFollows: what lay below the data dir of the machine the
// export comes from is below this one's, in both directions, and what
// lay elsewhere keeps its path.
func TestFixDataDirFollows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, "config.json", `{"data_dir": "/data", "db_path": "/data/bridge.db", "media_dir": "/database/media",
		"brain_dirs": [{"path": "/data/brains-folders/main", "approved": {"id": "main"}, "moved_from": "~/main"}, "/data/brains-folders/b", "~/c"],
		"sandbox": {"allow_paths": ["/data/shared", "/opt/tools"], "mode": "on"}}`, 0o600)
	warnings, err := FixDataDir(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		DataDir string            `json:"data_dir"`
		DB      string            `json:"db_path"`
		Media   string            `json:"media_dir"`
		Brains  []json.RawMessage `json:"brain_dirs"`
		Sandbox struct {
			Allow []string `json:"allow_paths"`
			Mode  string   `json:"mode"`
		} `json:"sandbox"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.DataDir != dir || got.DB != filepath.Join(dir, "bridge.db") || got.Media != "/database/media" {
		t.Errorf("data_dir %q, db_path %q, media_dir %q", got.DataDir, got.DB, got.Media)
	}
	var ref struct {
		Path      string         `json:"path"`
		Approved  map[string]any `json:"approved"`
		MovedFrom string         `json:"moved_from"`
	}
	if err := json.Unmarshal(got.Brains[0], &ref); err != nil {
		t.Fatal(err)
	}
	if ref.Path != filepath.Join(dir, "brains-folders", "main") || ref.Approved["id"] != "main" || ref.MovedFrom != "~/main" {
		t.Errorf("the first brain: %s", got.Brains[0])
	}
	if want, _ := json.Marshal(filepath.Join(dir, "brains-folders", "b")); string(got.Brains[1]) != string(want) || string(got.Brains[2]) != `"~/c"` {
		t.Errorf("the other brains: %s, %s", got.Brains[1], got.Brains[2])
	}
	if got.Sandbox.Allow[0] != filepath.Join(dir, "shared") || got.Sandbox.Allow[1] != "/opt/tools" || got.Sandbox.Mode != "on" {
		t.Errorf("sandbox: %+v", got.Sandbox)
	}
	if w := strings.Join(warnings, "\n"); strings.Contains(w, "db_path") || strings.Contains(w, "brains-folders") || !strings.Contains(w, "media_dir") {
		t.Errorf("warnings %q", warnings)
	}
}
