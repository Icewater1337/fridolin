package app

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/cloud"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/vault"
)

// TestSecondCopyOfColdFiles: a file goes to both stores before it leaves
// the disk, the daily test fetches it from both, and it comes back when
// the copy in B2 is gone.
func TestSecondCopyOfColdFiles(t *testing.T) {
	t.Parallel()
	local := t.TempDir()
	setenv(t, vaultLocalEnv, local)
	optionsOf(t).waits.vaultTick = 100 * time.Millisecond
	h := newHarness(t, vaultConfig)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	file := filepath.Join(h.DataDir(), "vault", "documents", "main", "lease.pdf")
	writeFile(t, file, "%PDF-1.7 a lease")
	old := time.Now().Add(-200 * 24 * time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	h.startVault()
	h.vaultWait("the first sync", func(st vaultStatus) bool { return st.LastSync != nil })
	h.vaultJob("/api/vault/evict", nil)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the old file is still on disk: %v", err)
	}
	key := filepath.Join("vault", "documents", "main", "lease.pdf")
	for _, store := range []string{"cold-sealed", "second"} {
		if raw, err := os.ReadFile(filepath.Join(local, store, key)); err != nil || !strings.HasPrefix(string(raw), "FRDSEAL1") {
			t.Errorf("%s: %v %.20q", store, err, raw)
		}
	}
	st := h.vaultWait("the fetch test", func(st vaultStatus) bool {
		return st.LastFetchTest != nil && st.Second != nil && st.Second.Waiting == 0
	})
	if !st.Second.Enabled || st.LastFetchTest.Error != "" {
		t.Errorf("%+v, %+v", st.Second, st.LastFetchTest)
	}
	if err := os.Remove(filepath.Join(local, "cold-sealed", key)); err != nil {
		t.Fatal(err)
	}
	if w := h.Do(http.MethodPost, "/api/vault/get", map[string]any{"path": "vault/documents/main/lease.pdf"}); w.Code != http.StatusOK {
		t.Fatalf("getting it back: %d %s", w.Code, w.Body)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "%PDF-1.7 a lease" {
		t.Errorf("came back as %q, %v", got, err)
	}
}

func TestOwnerHearsOfADamagedColdFileOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	var told []string
	s := h.b.vault
	s.tell = func(text string) { told = append(told, text) }
	now := time.Now()
	test := func(failed ...string) {
		rep := vault.VerifyReport{Files: 3, Failed: map[string]string{}}
		for _, p := range failed {
			rep.Failed[p] = "cold copy has another sha256"
		}
		now = now.Add(24 * time.Hour)
		s.recordFetchTest(rep, nil, now)
	}
	test("a.pdf") // once may be the line
	if len(told) != 0 {
		t.Fatalf("told at once: %q", told)
	}
	test("a.pdf", "b.pdf")
	if len(told) != 1 || !strings.Contains(told[0], "a.pdf") || strings.Contains(told[0], "b.pdf") {
		t.Fatalf("told: %q", told)
	}
	test("a.pdf")
	test("a.pdf")
	if len(told) != 1 {
		t.Fatalf("told again: %q", told)
	}
	test()
	test("a.pdf")
	test("a.pdf")
	if len(told) != 2 {
		t.Errorf("not told once it broke anew: %q", told)
	}
}

func TestDrillDue(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	s := h.b.vault
	vs := &vaultSnapshots{s: s}
	free := uint64(1 << 50)
	s.coreFree = func() (uint64, bool) { return free, true }
	now := time.Now()
	day := 24 * time.Hour
	nightly := &snapshotRecord{At: now, Kind: snapshotNightly, ID: "x", Bytes: 1000}
	for _, tc := range []struct {
		name    string
		drill   *drillRecord
		nightly *snapshotRecord
		free    uint64
		due     bool
		waits   string
	}{
		{"never, no snapshot", nil, nil, 1 << 50, false, "a nightly snapshot"},
		{"a month ago", &drillRecord{At: now.Add(-31 * day), OK: true}, nightly, 20_000_000_000, true, ""},
		{"last week", &drillRecord{At: now.Add(-7 * day), OK: true}, nightly, 1 << 50, false, ""},
		{"failed an hour ago", &drillRecord{At: now.Add(-time.Hour)}, nightly, 1 << 50, false, ""},
		{"failed yesterday", &drillRecord{At: now.Add(-25 * time.Hour)}, nightly, 20_000_000_000, true, ""},
		{"no room", nil, nightly, 5_000_000_000, false, "disk space"},
	} {
		free = tc.free
		s.status.LastDrill, s.status.Snapshots.LastNightly, s.status.DrillWaits = tc.drill, tc.nightly, ""
		if got := vs.drillDue(now); got != tc.due || !strings.Contains(s.status.DrillWaits, tc.waits) || (tc.waits == "") != (s.status.DrillWaits == "") {
			t.Errorf("%s: due %v, waits for %q", tc.name, got, s.status.DrillWaits)
		}
	}
}

// TestDriveSecondStore: without a Drive sign-in there is no second store,
// and eviction goes on; with one, objects reach the remote of the
// rclone.conf through both layers.
func TestDriveSecondStore(t *testing.T) {
	t.Parallel()
	rclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone is not installed")
	}
	h := newHarness(t, "")
	cfg := h.b.cfgs.Get()
	key, err := newVaultPassword()
	if err != nil {
		t.Fatal(err)
	}
	c := vaultCreds{CryptPassword: "test-password", CryptSalt: "test-salt", VaultSealKey: key}
	open := driveSecondStore(cfg, rclone, vaultBaseEnv(h.b.env), c)
	if _, err := open(); !errors.Is(err, errDriveNotConnected) {
		t.Fatalf("without Drive: %v", err)
	}
	if st, err := secondStoreOf(vaultBackends{second: open})(); st != nil || err != nil {
		t.Errorf("eviction would wait: %v, %v", st, err)
	}
	remote := t.TempDir()
	conf := cfg.Boot.Layout().RcloneConf()
	// The remote of the sign-in, here a folder.
	writeFile(t, conf, "[brain-gdrive]\ntype = alias\nremote = "+remote+"\n")
	st, err := open()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(t.Context(), "media/main/talk.m4a", strings.NewReader("a talk")); err != nil {
		t.Fatal(err)
	}
	if info, err := st.Stat(t.Context(), "media/main/talk.m4a"); err != nil || info.Size != 6 {
		t.Errorf("stat: %+v, %v", info, err)
	}
	if _, err := st.Stat(t.Context(), "media/main/none"); !errors.Is(err, cloud.ErrNotFound) {
		t.Errorf("a missing one: %v", err)
	}
	rc, err := st.Get(t.Context(), "media/main/talk.m4a")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	buf := make([]byte, 100)
	if n, _ := rc.Read(buf); string(buf[:n]) != "a talk" {
		t.Errorf("came back as %q", buf[:n])
	}
	found := 0
	_ = filepath.Walk(filepath.Join(remote, secondPath), func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			found++
			raw, _ := os.ReadFile(p)
			if strings.Contains(p, "talk") || strings.Contains(string(raw), "a talk") {
				t.Errorf("%s tells its name or content", p)
			}
		}
		return nil
	})
	if found != 1 {
		t.Errorf("%d objects in the remote", found)
	}
}
