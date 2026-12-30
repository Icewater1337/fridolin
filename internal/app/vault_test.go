package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/cloud"
	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/snapshot"
	"github.com/Icewater1337/fridolin/internal/testutil"
	"github.com/Icewater1337/fridolin/internal/vault"
)

// vaultConfig turns the vault on with a small budget.
const vaultConfig = `{"vault": {"enabled": true, "hot_budget_gb": 3}}`

// vaultConfigRclone is vaultConfig with the rclone of this machine, which
// the tests' empty HOME hides from the helper path: with it the dev
// stand-ins put the restic repositories behind rclone crypt, as on B2.
// "" when there is none.
func vaultConfigRclone(t *testing.T) string {
	p, err := exec.LookPath("rclone")
	if err != nil {
		return ""
	}
	return `{"vault": {"enabled": true, "hot_budget_gb": 3}, "backup": {"rclone_path": "` + filepath.ToSlash(p) + `"}}`
}

// startVault starts the harness's vault, as App.Start does, with the cold
// tier, the restic repositories and Litestream in local folders under
// local (FRIDOLIN_VAULT_LOCAL), and waits until it runs.
func (h *harness) startVault() {
	h.t.Helper()
	h.b.vault.Start(context.Background())
	h.vaultWait("the vault runs", func(st vaultStatus) bool {
		if st.State == vaultError {
			h.t.Fatalf("the vault failed: %s", st.Error)
		}
		return st.State == vaultRunning
	})
}

// vaultStatus is GET /api/vault/status.
func (h *harness) vaultStatus() vaultStatus {
	h.t.Helper()
	w := h.Do("GET", "/api/vault/status", nil)
	if w.Code != http.StatusOK {
		h.t.Fatalf("GET /api/vault/status: %d %s", w.Code, w.Body.String())
	}
	var st vaultStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *harness) vaultWait(what string, cond func(vaultStatus) bool) vaultStatus {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		st := h.vaultStatus()
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			data, _ := json.MarshalIndent(st, "", "  ")
			h.t.Fatalf("waiting for %s: status\n%s", what, data)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// vaultJob starts a vault job through the API and waits until it is over.
func (h *harness) vaultJob(path string, body any) vaultStatus {
	h.t.Helper()
	w := h.Do("POST", path, body)
	if w.Code != http.StatusAccepted {
		h.t.Fatalf("POST %s: %d %s", path, w.Code, w.Body.String())
	}
	return h.vaultWait("POST "+path+" to end", func(st vaultStatus) bool { return st.Job == "" })
}

func writeSized(t *testing.T, path string, size int64) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = byte(i * 7)
	}
	for written := int64(0); written < size; written += int64(len(chunk)) {
		chunk[0]++
		if _, err := io.MultiWriter(f, h).Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestVaultGate is M3's gate (docs/PLAN.md): a large recording goes cold
// once its transcript exists, while the transcript stays hot; vault_get
// brings it back for the brain's run; a fresh data dir rebuilds its hot
// tier from the cold tier within the budget, and answers. The recording
// is 64 MB here; the 2 GB case is a manual step (docs/VAULT.md),
// FRIDOLIN_GATE_RECORDING_MB=2048.
func TestVaultGate(t *testing.T) {
	t.Parallel()
	local := t.TempDir()
	setenv(t, vaultLocalEnv, local)
	setenv(t, "FRIDOLIN_FAKE_MCP", `[{"tool":"vault_get","args":{"path":"media/main/recording.m4a"}}]`)
	h := newServedHarness(t, vaultConfig)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	data := h.DataDir()
	inbox := filepath.Join(data, "media", "main")
	rec := filepath.Join(inbox, "recording.m4a")
	size := int64(64)
	if mb, err := strconv.Atoi(os.Getenv("FRIDOLIN_GATE_RECORDING_MB")); err == nil && mb > 0 {
		size = int64(mb) // the 2 GB run by hand: FRIDOLIN_GATE_RECORDING_MB=2048
	}
	sum := writeSized(t, rec, size<<20)
	writeFile(t, filepath.Join(data, "secrets", "calendar.age"), "age-encrypted")
	month := time.Now().Format("2006-01")
	writeFile(t, filepath.Join(data, "audit", month+".jsonl"), `{"kind":"test"}`+"\n")
	writeFile(t, filepath.Join(data, "vault", "documents", "main", "lease.pdf"), "%PDF-1.7 a lease")
	// Not vault files: the brains' own state and the dashboard's token.
	writeFile(t, filepath.Join(data, "brains", "main", "tmp", "scratch.bin"), "scratch")

	h.startVault()
	st := h.vaultWait("the first upload", func(st vaultStatus) bool { return st.Files.Both >= 4 && st.LastSync != nil })
	if st.Files.Hot != 0 {
		t.Errorf("files still waiting for their upload: %+v", st.Files)
	}
	// The cold tier is the sealed one (docs/VAULT.md, "Encryption").
	cold, err := os.ReadDir(filepath.Join(local, "cold-sealed"))
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(local, "cold-sealed", "vault", "documents", "main", "lease.pdf")); err != nil || !strings.HasPrefix(string(raw), "FRDSEAL1") {
		t.Errorf("the cold copy is not sealed: %v %.20q", err, raw)
	}
	var top []string
	for _, e := range cold {
		if !strings.HasPrefix(e.Name(), ".cloud") { // the fake's own staging
			top = append(top, e.Name())
		}
	}
	if strings.Join(top, ",") != ".fridolin-vault,audit,media,secrets,vault" {
		t.Errorf("the cold tier's top folders are %v", top)
	}

	// Without a transcript the recording stays hot: markdown-first.
	h.vaultJob("/api/vault/evict", nil)
	if _, err := os.Stat(rec); err != nil {
		t.Fatalf("the recording went cold before its transcript existed: %v", err)
	}

	// The transcript exists: the recording goes cold, the transcript stays.
	transcript := filepath.Join(inbox, "recording.transcript.md")
	writeFile(t, transcript, "# Recording\n\nWhat was said.\n")
	h.vaultJob("/api/vault/sync", nil)
	st = h.vaultJob("/api/vault/evict", nil)
	if _, err := os.Stat(rec); !os.IsNotExist(err) {
		t.Fatalf("the recording is still hot after its transcript came: %v", err)
	}
	if _, err := os.Stat(transcript); err != nil {
		t.Fatalf("the transcript went cold: %v", err)
	}
	if len(st.Evictions) != 1 || st.Evictions[0].Path != "media/main/recording.m4a" || st.Evictions[0].Reason != vault.ReasonTranscribed {
		t.Errorf("eviction log: %+v", st.Evictions)
	}
	listing, err := os.ReadFile(filepath.Join(inbox, ".cold.json"))
	if err != nil || !strings.Contains(string(listing), `"recording.m4a"`) {
		t.Fatalf(".cold.json does not list the recording: %v %s", err, listing)
	}

	// The brain's run brings it back with vault_get, and reads it where it
	// is: in its own inbox.
	reply := h.Answer(inbound{JID: harnessDM, Text: "Play the recording #mcp"})
	if !strings.Contains(reply, "[main:vault_get] {") {
		t.Fatalf("vault_get in the run:\n%s", reply)
	}
	if got := fileSHA(t, rec); got != sum {
		t.Fatalf("the recording came back with sha256 %s, want %s", got, sum)
	}
	h.Shutdown()

	// A fresh core: an empty data dir, the same cold tier. Rebuild brings
	// back the pinned files within the budget; the rest stays cold until
	// asked for, and it answers.
	h2 := newServedHarness(t, vaultConfig)
	h2.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	h2.startVault()
	st = h2.vaultJob("/api/vault/rebuild", nil)
	data2 := h2.DataDir()
	for _, p := range []string{filepath.Join("secrets", "calendar.age"), filepath.Join("audit", month+".jsonl")} {
		if _, err := os.Stat(filepath.Join(data2, p)); err != nil {
			t.Errorf("pinned %s did not come back: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(data2, "media", "main", "recording.m4a")); !os.IsNotExist(err) {
		t.Errorf("the recording came back without being asked for: %v", err)
	}
	if st.HotBytes > st.TargetBytes || st.Files.Cold < 3 {
		t.Errorf("after the rebuild: hot %d of target %d, files %+v", st.HotBytes, st.TargetBytes, st.Files)
	}
	listing, err = os.ReadFile(filepath.Join(data2, "media", "main", ".cold.json"))
	if err != nil || !strings.Contains(string(listing), `"recording.m4a"`) {
		t.Errorf("the fresh core's .cold.json does not list the recording: %v %s", err, listing)
	}
	// fridolin vault get, as the person asks for it.
	w := h2.Do("POST", "/api/vault/get", map[string]any{"path": "media/main/recording.m4a"})
	if w.Code != http.StatusOK || fileSHA(t, filepath.Join(data2, "media", "main", "recording.m4a")) != sum {
		t.Fatalf("POST /api/vault/get: %d %s", w.Code, w.Body.String())
	}
	if reply := h2.Answer(inbound{JID: harnessDM, Text: "hello"}); !strings.Contains(reply, "hello") {
		t.Errorf("the fresh core's answer: %q", reply)
	}
}

// TestVaultToolsScope: a brain's vault tools reach its own paths; the
// core brain reaches a sub-brain's only with a files grant, and gets a
// copy it can read in its temp folder; nobody gets the data dir's other
// files.
func TestVaultToolsScope(t *testing.T) {
	t.Parallel()
	setenv(t, vaultLocalEnv, t.TempDir())
	h := coreHarness(t, []testutil.FakeMCPStep{
		{Tool: ""},
		{Brain: "core", Tool: "vault_get", Args: json.RawMessage(`{"path":"vault/documents/family/school.pdf"}`)},
		{Brain: "core", Tool: "vault_get", Args: json.RawMessage(`{"path":"secrets/calendar.age"}`)},
		{Brain: "core", Tool: "vault_put", Args: json.RawMessage(`{"path":"vault/documents/core/note.md","text":"remember this"}`)},
		{Brain: "core", Tool: "vault_put", Args: json.RawMessage(`{"path":"vault/documents/core/stolen","from":"/etc/hosts"}`)},
		{Brain: "core", Tool: "vault_search", Args: json.RawMessage(`{"query":"school"}`)},
	})
	h.b.cfgs.Update("", func(f *config.File) error { f.Vault.Enabled = true; return nil })
	data := h.DataDir()
	writeFile(t, filepath.Join(data, "vault", "documents", "family", "school.pdf"), "%PDF school")
	writeFile(t, filepath.Join(data, "secrets", "calendar.age"), "secret")
	h.startVault()
	h.vaultWait("the upload", func(st vaultStatus) bool { return st.Files.Both >= 2 })

	reply := h.Answer(inbound{JID: harnessDM, Text: "the school letter? #mcp"})
	if !strings.Contains(reply, "[core:list] read_memory,remember_person,vault_ls,vault_get,vault_put,vault_search,ask_user,request_approval") {
		t.Errorf("the core's tools:\n%s", reply)
	}
	for _, want := range []string{
		"[core:vault_get failed] vault: path outside this brain's vault paths: vault/documents/family/school.pdf",
		"[core:vault_get failed] vault: path outside this brain's vault paths: secrets/calendar.age",
		`"path": "vault/documents/core/note.md"`,
		"[core:vault_put failed] from must be a file in your folder",
		`[core:vault_search] {`,
	} {
		if !strings.Contains(reply, want) {
			t.Errorf("without a files grant, the reply lacks %q:\n%s", want, reply)
		}
	}
	if strings.Contains(reply, "school.pdf\"") && strings.Contains(reply, "[core:vault_search] {\n  \"files\": [\n    {") {
		t.Errorf("vault_search found another brain's file without a grant:\n%s", reply)
	}

	h.grant(map[string][]string{"family": {"files"}})
	reply = h.Answer(inbound{JID: harnessDM, Text: "the school letter? #mcp"})
	copyPath := filepath.Join(data, "brains", "core", "tmp", "vault", "vault", "documents", "family", "school.pdf")
	if !strings.Contains(reply, copyPath) {
		t.Fatalf("with the grant, vault_get did not hand the core a readable copy:\n%s", reply)
	}
	if got, err := os.ReadFile(copyPath); err != nil || string(got) != "%PDF school" {
		t.Errorf("the copy: %q %v", got, err)
	}
	if !strings.Contains(reply, "[core:vault_get failed] vault: path outside this brain's vault paths: secrets/calendar.age") {
		t.Errorf("a files grant opened the secrets:\n%s", reply)
	}

	// vault_put writes (M5): a lockdown refuses it, reading goes on.
	if _, err := h.b.setLockdown(context.Background(), true, "dashboard"); err != nil {
		t.Fatal(err)
	}
	reply = h.Answer(inbound{JID: harnessDM, Text: "the school letter? #mcp"})
	if !strings.Contains(reply, "[core:vault_put failed] the bridge is in lockdown") || !strings.Contains(reply, copyPath) {
		t.Errorf("in a lockdown:\n%s", reply)
	}
}

// TestVaultSnapshotsDrillAndDrive runs the snapshots with the real restic
// against local repositories: a nightly and an hourly snapshot on the
// schedule, the checks, the weekly copy to the Drive repository (which
// retires the old Drive backup's daily run), the mass-deletion hold and a
// restore drill that finds the brain folder and sound database copies.
func TestVaultSnapshotsDrillAndDrive(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("restic"); err != nil && findVaultTool("restic") == "" {
		t.Skip("restic is not installed")
	}
	if testing.Short() {
		t.Skip("runs restic")
	}
	local := t.TempDir()
	setenv(t, vaultLocalEnv, local)
	setenv(t, "RESTIC_PASSWORD", "test-password")
	optionsOf(t).waits.vaultTick = 100 * time.Millisecond
	cfg := vaultConfigRclone(t)
	if cfg == "" {
		cfg = vaultConfig
	}
	h := newHarness(t, cfg)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	brainDir := filepath.Join(h.Home(), "main")
	writeNotes := func() {
		for i := range 40 {
			writeFile(t, filepath.Join(brainDir, "memories", "notes", "n"+string(rune('a'+i%26))+string(rune('a'+i/26))+".md"), "note")
		}
	}
	writeNotes()
	log := func(i int) string { return filepath.Join(brainDir, "logs", strconv.Itoa(i)) }
	for i := range 30 {
		writeFile(t, log(i), "log")
	}
	h.startVault()
	st := h.vaultWait("the scheduled snapshots, checks and Drive copy", func(st vaultStatus) bool {
		sn := st.Snapshots
		return sn.LastNightly != nil && sn.LastHourly != nil && sn.LastReadData != nil && sn.LastCheck != nil && sn.Drive.LastCopy != nil
	})
	sn := st.Snapshots
	for _, r := range []*snapshotRecord{sn.LastNightly, sn.LastHourly} {
		if r.ID == "" || r.Error != "" || r.Files == 0 {
			t.Errorf("snapshot %+v", r)
		}
	}
	if !sn.LastReadData.OK || sn.LastReadData.ReadDataSubset != "5%" || sn.LastPrune == nil || sn.LastPrune.Error != "" {
		t.Errorf("checks and prune: %+v %+v %+v", sn.LastCheck, sn.LastReadData, sn.LastPrune)
	}
	if sn.Drive.LastCopy.Error != "" || !sn.Drive.CompletedOnce {
		t.Fatalf("the copy to Drive: %+v", sn.Drive)
	}
	if !h.b.backup.Summary().Superseded {
		t.Error("the old Drive backup's daily run goes on after the restic copy completed")
	}
	// With rclone, both repositories are behind rclone crypt: restic's
	// own files are not there by name (docs/VAULT.md, "Encryption").
	if cfg != vaultConfig {
		for _, repo := range []string{"restic-crypt", "drive-restic-crypt"} {
			if _, err := os.Stat(filepath.Join(local, repo, "config")); err == nil {
				t.Errorf("%s holds restic's config in the clear", repo)
			}
			if entries, err := os.ReadDir(filepath.Join(local, repo)); err != nil || len(entries) == 0 {
				t.Errorf("%s is empty: %v", repo, err)
			}
		}
	}

	// Most of the brain's notes go: the next nightly snapshot holds
	// pruning until it is allowed.
	if err := os.RemoveAll(filepath.Join(brainDir, "memories")); err != nil {
		t.Fatal(err)
	}
	nightly := map[string]string{"kind": "nightly"}
	st = h.vaultJob("/api/vault/snapshot", nightly)
	if st.Snapshots.DeletionHold == nil {
		t.Fatalf("no deletion hold after the notes went: %+v", st.Snapshots.LastNightly)
	}
	h.WaitUpdate("no old one is deleted until the files are back")
	// As many other files do not stand in for them; the notes do, whatever
	// else was tidied up bit by bit meanwhile.
	rotate := func(from int) {
		for i := from; i < from+10; i++ {
			if err := os.Remove(log(i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	pruned := st.Snapshots.LastPrune.At
	rotate(0)
	for i := range 40 {
		writeFile(t, filepath.Join(brainDir, "other", strconv.Itoa(i)+".md"), "other")
	}
	if st = h.vaultJob("/api/vault/snapshot", nightly); st.Snapshots.DeletionHold == nil || !st.Snapshots.LastPrune.At.Equal(pruned) {
		t.Fatalf("other files lifted the hold: %+v", st.Snapshots.LastNightly)
	}
	writeNotes()
	rotate(10)
	if st = h.vaultJob("/api/vault/snapshot", nightly); st.Snapshots.DeletionHold != nil || !st.Snapshots.LastPrune.At.After(pruned) {
		t.Fatalf("the hold stayed with the notes back: %+v, last prune %+v", st.Snapshots.DeletionHold, st.Snapshots.LastPrune)
	}

	// They go again, and the owner allows it.
	if err := os.RemoveAll(filepath.Join(brainDir, "memories")); err != nil {
		t.Fatal(err)
	}
	if st = h.vaultJob("/api/vault/snapshot", nightly); st.Snapshots.DeletionHold == nil {
		t.Fatalf("no deletion hold the second time: %+v", st.Snapshots.LastNightly)
	}
	if w := h.Do("POST", "/api/vault/prune/allow", map[string]any{}); w.Code != http.StatusOK {
		t.Fatalf("allowing the prune: %d %s", w.Code, w.Body.String())
	}
	if h.vaultStatus().Snapshots.DeletionHold != nil {
		t.Error("the hold stayed after it was allowed")
	}

	st = h.vaultJob("/api/vault/restore-drill", nil)
	d := st.LastDrill
	if d == nil || !d.OK {
		data, _ := json.MarshalIndent(st.Litestream, "", "  ")
		t.Logf("litestream: %s", data)
		_ = filepath.Walk(filepath.Join(local, "litestream-sealed"), func(p string, fi os.FileInfo, err error) error { t.Log(p); return nil })
		data, _ = json.MarshalIndent(d, "", "  ")
		t.Fatalf("restore drill:\n%s", data)
	}
	names := map[string]bool{}
	for _, c := range d.Checks {
		names[c.Name] = true
	}
	for _, want := range []string{"brain folder main", "database copy bridge.db", "database copy vault.db", "litestream copy in the cloud", "litestream bridge.db"} {
		if !names[want] {
			t.Errorf("the drill did not check %s: %+v", want, d.Checks)
		}
	}
}

func TestVaultLayout(t *testing.T) {
	t.Parallel()
	cfg := &config.Settings{}
	cfg.DataDir = "/data"
	cfg.MediaDir = "/data/media"
	backed := func(id, dir string) brainBackup { return brainBackup{ID: id, Dir: dir} }
	l := vaultLayoutOf(cfg, map[string]string{"main": "/data/brains-folders/main", "work": "/Users/you/brains/work", "bad": "/data/brains/bad"},
		map[string]brainBackup{"/data/brains-folders/main": backed("main", "/data/brains-folders/main"), "/Users/you/brains/work": backed("work", "/Users/you/brains/work"), "/data/brains/bad": backed("bad", "/data/brains/bad")})
	for rel, ignored := range map[string]bool{
		"config.json": false, "secrets": false, "secrets/a.age": false, "audit/2026-10.jsonl": false,
		"vault/documents/main/x.pdf": false, "media/main/rec.m4a": false,
		"brains-folders": false, "brains-folders/main/memories/a.md": false, "brains-folders/other/x": true,
		"brains-folders/main/node_modules/x.js": true, "brains-folders/main/.git/HEAD": true,
		"brains-folders/main/claude-stream.log": true, "brains-folders/.moved-main.json": true, "brains/bad/brain.json": true,
		"dashboard.token": true, "scripts.token": true, "rclone/rclone.conf": true, "run-tokens/main/x": true,
		"bridge.lock": true, "core/vault-status.json": true, "tsnet/x": true, "media/main/x.lock": true,
	} {
		if got := l.ignore(rel); got != ignored {
			t.Errorf("ignore(%q) = %v, want %v", rel, got, ignored)
		}
	}
	if got := strings.Join(l.brainPrefixes("main"), ","); got != "vault/documents/main,media/main,brains-folders/main" {
		t.Errorf("main's vault paths: %s", got)
	}
	if got := strings.Join(l.brainPrefixes("work"), ","); got != "vault/documents/work,media/work" {
		t.Errorf("work's vault paths: %s", got)
	}

	// A folder a core move put into the data dir, its home in moved_from,
	// stays out of the vault: it goes home with the next move (#182).
	cfg.BrainDirs = []config.BrainRef{{Path: "/data/brains-folders/Personal", MovedFrom: "~/Personal"}}
	l = vaultLayoutOf(cfg, map[string]string{"main": "/data/brains-folders/main", "personal": "/data/brains-folders/Personal"},
		map[string]brainBackup{"/data/brains-folders/main": backed("main", "/data/brains-folders/main"), "/data/brains-folders/Personal": backed("personal", "/data/brains-folders/Personal")})
	if !l.ignore("brains-folders/Personal/notes/a.md") || !l.ignore("brains-folders/Personal") || l.ignore("brains-folders/main/notes/a.md") {
		t.Error("a visiting brain folder is part of the vault")
	}
	if got := strings.Join(l.brainPrefixes("personal"), ","); got != "vault/documents/personal,media/personal" {
		t.Errorf("personal's vault paths: %s", got)
	}
	for prefix, held := range map[string]bool{
		"brains-folders/Personal": false, "brains-folders/gone": false, "tmp": false,
		"brains-folders": true, "brains-folders/main": true, "brains-folders/main/x": true, "vault": true, "config.json": true,
	} {
		if got := l.holds(prefix); got != held {
			t.Errorf("holds(%q) = %v, want %v", prefix, got, held)
		}
	}
}

// TestVaultForgetsABrainFolderThatWentHome is #182: a core move had a
// brain folder in the data dir, the vault there uploaded it, and the way
// back brought it home, with vault.db listing the folder still. The note
// the import leaves makes the vault forget the data dir's copy at its next
// start, before the first sync: its rows and cold copies go, and no
// .cold.json is written for them.
func TestVaultForgetsABrainFolderThatWentHome(t *testing.T) {
	t.Parallel()
	local := t.TempDir()
	setenv(t, vaultLocalEnv, local)
	h := newServedHarness(t, vaultConfig)
	data := h.DataDir()
	away := filepath.Join(data, "brains-folders", "Personal")
	writeFile(t, filepath.Join(away, "brain.json"), `{"id":"personal"}`)
	writeFile(t, filepath.Join(away, "notes", "a.md"), "a note")
	writeFile(t, filepath.Join(data, "vault", "documents", "personal", "lease.pdf"), "%PDF-1.7 a lease")
	// What the vault on the other machine did: index and upload it all.
	cold, err := cloud.NewDir(filepath.Join(local, "cold-sealed"))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := vault.New(vault.Options{Root: data, DBPath: filepath.Join(data, "vault.db"), Store: cold,
		Ignore: func(rel string) bool {
			return rel != "brains-folders" && rel != "vault" && !strings.HasPrefix(rel, "brains-folders/") && !strings.HasPrefix(rel, "vault/")
		}})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := seed.Sync(context.Background()); err != nil || len(rep.Uploaded) != 3 {
		t.Fatalf("seeding: %+v, %v", rep, err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	// The way back, as core import does it: the folder goes home (the
	// data dir's copy aside), and the note says what to forget.
	home := filepath.Join(h.Home(), "Personal")
	if err := os.Rename(away, home); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(data, "core", vault.ForgetNoteName)
	if err := vault.AddToForgetNote(note, vault.ForgetFolder{Prefix: "brains-folders/Personal", At: time.Now()}); err != nil {
		t.Fatal(err)
	}

	h.startVault()
	st := h.vaultWait("the forget", func(st vaultStatus) bool { return st.LastForget != nil && st.LastSync != nil })
	if r := st.LastForget; r.Prefix != "brains-folders/Personal" || r.Forgotten != 2 || r.Error != "" || r.Kept != 0 {
		t.Errorf("last forget = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(local, "cold-sealed", "brains-folders")); !os.IsNotExist(err) {
		t.Errorf("the cold tier keeps the folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(local, "cold-sealed", "vault", "documents", "personal", "lease.pdf")); err != nil {
		t.Errorf("a document left the cold tier: %v", err)
	}
	if _, err := os.Stat(away); !os.IsNotExist(err) {
		t.Errorf("the vault wrote into the data dir's old copy (.cold.json): %v", err)
	}
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		t.Errorf("the note stays after the forget: %v", err)
	}
	if got := readFile(t, filepath.Join(home, "notes", "a.md")); got != "a note" {
		t.Errorf("at home: %q", got)
	}

	// By hand: a folder the vault keeps is refused, one it does not is a job.
	for _, p := range []string{"vault/documents", "vault/documents/personal/x", "brains-folders/../vault", ""} {
		if w := h.Do("POST", "/api/vault/forget", map[string]string{"prefix": p}); w.Code != http.StatusBadRequest && w.Code != http.StatusUnprocessableEntity {
			t.Errorf("forget %q: %d %s", p, w.Code, w.Body.String())
		}
	}
	st = h.vaultJob("/api/vault/forget", map[string]string{"prefix": "brains-folders/Personal"})
	if r := st.LastForget; r.Forgotten != 0 || r.Error != "" {
		t.Errorf("second forget = %+v", r)
	}
}

// TestVaultLitestreamStatusOfTheLastRun starts the vault on a data dir
// whose status file holds the last run's Litestream, which had stopped
// after restarts: the new run starts that part over and writes what its
// own Litestream does as soon as it runs, so that fridolin doctor does not
// fail on the old one (issue #183). The first upload is held, as a big
// hot tier holds the first heartbeat for minutes.
func TestVaultLitestreamStatusOfTheLastRun(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in litestream is a shell script")
	}
	setenv(t, vaultLocalEnv, t.TempDir())
	fake := filepath.Join(t.TempDir(), "litestream")
	writeFile(t, fake, "#!/bin/sh\nexec sleep 300\n")
	if err := os.Chmod(fake, 0o700); err != nil {
		t.Fatal(err)
	}
	replicas := t.TempDir()
	held := make(chan struct{})
	optionsOf(t).hooks.vaultBackends = func(ctx context.Context, s *vaultService, cfg *config.Settings) (vaultBackends, error) {
		b, err := defaultVaultBackends(ctx, s, cfg)
		b.lite = &snapshot.Litestream{Binary: fake, DBs: []snapshot.LitestreamDB{
			{Path: cfg.Boot.Layout().VaultDB(), Replica: snapshot.Replica{Type: "file", Dir: replicas}}}}
		b.liteMirror = nil
		b.cold = heldPuts{b.cold, held}
		return b, err
	}
	h := newHarness(t, vaultConfig)
	t.Cleanup(func() { close(held) }) // before the harness stops the vault
	writeFile(t, filepath.Join(h.DataDir(), "vault", "documents", "main", "lease.pdf"), "%PDF-1.7 a lease")

	// The last run's status, as the file keeps it.
	v := h.b.vault
	v.mu.Lock()
	v.status.Litestream.LitestreamStatus = snapshot.LitestreamStatus{Restarts: 2, LastError: "litestream exited: signal: killed",
		LastProblem: "level=ERROR msg=old", LastProblemAt: time.Now().Add(-time.Minute), LastExit: time.Now().Add(-time.Minute)}
	v.status.Litestream.At = time.Now().Add(-time.Minute).UTC()
	v.saveLocked()
	v.mu.Unlock()

	h.startVault()
	path := v.statusPath()
	deadline := time.Now().Add(time.Minute)
	for {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var st vaultStatus
		if err := json.Unmarshal(data, &st); err != nil {
			t.Fatal(err)
		}
		l := st.Litestream
		if st.State == vaultRunning && !l.At.Before(st.StartedAt) && l.Running {
			if l.PID == 0 || l.Restarts != 0 || l.LastError != "" || l.LastProblem != "" || !l.LastExit.IsZero() {
				t.Errorf("the new run's Litestream keeps the last run's: %+v", l)
			}
			break
		}
		if st.State == vaultRunning && (l.Restarts != 0 || l.LastError != "") {
			t.Fatalf("the running vault's status file holds the last run's Litestream: %+v", l)
		}
		if time.Now().After(deadline) {
			t.Fatalf("Litestream's state never reached the status file:\n%s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// heldPuts holds the uploads of the hot tier's files until held closes.
type heldPuts struct {
	cloud.ObjectStore
	held chan struct{}
}

func (s heldPuts) Put(ctx context.Context, key string, r io.Reader) error {
	if strings.HasPrefix(key, "vault/") {
		select {
		case <-s.held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.ObjectStore.Put(ctx, key, r)
}

// vault_get's copy goes into the run's temp folder, where the run writes
// too: a link it planted on the way does not lead the copy out of it.
func TestReadableCopyFollowsNoSymlinkOut(t *testing.T) {
	t.Parallel()
	dataDir, out := t.TempDir(), t.TempDir()
	src := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(src, []byte("chosen"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := filepath.Join(brainStateOf(dataDir, "b").tmp, "vault", "vault", "documents", "b")
	if err := os.MkdirAll(links, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out, filepath.Join(links, "x")); err != nil {
		t.Fatal(err)
	}
	if _, err := readableCopy(dataDir, "b", "vault/documents/b/x/f", src); err == nil {
		t.Error("the copy was written through a symlink")
	}
	if es, _ := os.ReadDir(out); len(es) > 0 {
		t.Errorf("written outside: %v", es)
	}
	// Without a link the copy lands in the temp folder, with the file's time.
	p, err := readableCopy(dataDir, "b", "vault/documents/b/y/f", src)
	if data, _ := os.ReadFile(p); err != nil || string(data) != "chosen" || p != filepath.Join(links, "y", "f") {
		t.Errorf("copy %s: %q %v", p, data, err)
	}
	if a, b := statOrNil(src), statOrNil(p); a == nil || b == nil || !a.ModTime().Equal(b.ModTime()) {
		t.Error("the copy does not carry the file's time")
	}
}

// TestHoldPruning: a hold keeps every snapshot whose files went, so that
// it lifts only when all of them are back, and one from before they were
// kept never lifts by itself.
func TestHoldPruning(t *testing.T) {
	t.Parallel()
	rec := func(kind, id string, files int) *snapshotRecord {
		return &snapshotRecord{Kind: kind, ID: id, Files: files}
	}
	first := holdPruning(nil, rec(snapshotHourly, "a", 6666), rec(snapshotHourly, "b", 2699))
	second := holdPruning(first, rec(snapshotNightly, "c", 13701), rec(snapshotNightly, "d", 9946))
	want := []lostSnapshot{{"a", "b", snapshotHourly, 6666}, {"c", "d", snapshotNightly, 13701}}
	if second.Snapshot != "b" || !slices.Equal(second.Lost, want) || len(first.Lost) != 1 {
		t.Errorf("the hold: %+v, the first one %+v", second, first)
	}
	old := &deletionHold{Snapshot: "b", PrevFiles: 6666, Files: 2699}
	if got := holdPruning(old, rec(snapshotHourly, "x", 100), rec(snapshotHourly, "y", 1)); len(got.Lost) != 0 {
		t.Errorf("an old hold now lifts with part of its files: %+v", got)
	}
	if back, err := (takenSnapshots{}).filesBack(context.Background(), nil, old, func(string) bool { return false }, func(string) {}); back || err != nil {
		t.Errorf("an old hold lifted by itself: %v, %v", back, err)
	}
}

// TestTellUnreadable: a brain folder the backups leave out for its
// brain.json is told of once, and again when it breaks again.
func TestTellUnreadable(t *testing.T) {
	t.Parallel()
	var told []string
	s := &vaultService{tell: func(text string) { told = append(told, text) }}
	look := func(unreadable bool) int {
		s.layout.Store(&vaultLayout{backups: map[string]brainBackup{
			"/b/notes": {ID: "notes", Skip: "its brain.json cannot be read: x", Unreadable: unreadable},
			"/b/off":   {ID: "off", Skip: "its backup is off (backup.enabled)"},
		}})
		s.tellUnreadable()
		return len(told)
	}
	for i, step := range []struct {
		unreadable bool
		want       int
	}{{true, 1}, {true, 1}, {false, 1}, {true, 2}} {
		if got := look(step.unreadable); got != step.want {
			t.Errorf("step %d: told %d times, want %d: %q", i, got, step.want, told)
		}
	}
}

func statOrNil(p string) os.FileInfo { fi, _ := os.Stat(p); return fi }

// TestSnapshotMassDeletionBase is #356: the guard compares a snapshot with
// the last one of its kind that was taken, past failed tries and
// incomplete snapshots, and with the last try in a status from before
// the taken ones were kept.
func TestSnapshotMassDeletionBase(t *testing.T) {
	t.Parallel()
	type try struct {
		kind  string
		files int
		taken bool // it has an ID; an incomplete snapshot has one too
	}
	tests := []struct {
		name  string
		prev  *snapshotRecord // the last try kept by a version before
		tries []try
		held  int // the files of the snapshot the last try is held against; 0 for none
	}{
		{"a failed nightly in between", nil, []try{{snapshotNightly, 10000, true}, {snapshotNightly, 0, false}, {snapshotNightly, 200, true}}, 10000},
		{"incomplete ones", nil, []try{{snapshotNightly, 10000, true}, {snapshotNightly, 9990, true}, {snapshotNightly, 200, true}}, 9990},
		{"hourly ones in between", nil, []try{{snapshotNightly, 10000, true}, {snapshotHourly, 50, true}, {snapshotNightly, 9900, true}}, 0},
		{"tidying up", nil, []try{{snapshotHourly, 1000, true}, {snapshotHourly, 990, true}}, 0},
		{"the first one", nil, []try{{snapshotHourly, 3, true}}, 0},
		{"a status from before", &snapshotRecord{Kind: snapshotNightly, ID: "abc", Files: 5000, Error: "incomplete"}, []try{{snapshotNightly, 100, true}}, 5000},
		{"a failed try from before", &snapshotRecord{Kind: snapshotNightly, Error: "offline"}, []try{{snapshotNightly, 100, true}}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var st takenSnapshots
			last := map[string]*snapshotRecord{snapshotNightly: tc.prev}
			var base *snapshotRecord
			for i, tr := range tc.tries {
				rec := &snapshotRecord{Kind: tr.kind, Files: tr.files}
				prev := last[tr.kind]
				last[tr.kind] = rec
				base = nil
				if tr.taken {
					rec.ID = strconv.Itoa(i + 1)
					base = st.massDeletion(tr.kind, prev, rec)
				}
			}
			switch {
			case tc.held == 0 && base != nil:
				t.Errorf("held against %+v", base)
			case tc.held != 0 && (base == nil || base.Files != tc.held):
				t.Errorf("held against %+v, want one of %d files", base, tc.held)
			}
		})
	}
}
