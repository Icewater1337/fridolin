package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
	"github.com/Icewater1337/fridolin/internal/store"
)

// fakeCleaner is a node with disk-clean on the core's machine.
type fakeCleaner struct {
	mu      sync.Mutex
	disks   *fakeDisks
	calls   []string
	frees   uint64 // what a cleanup that deletes frees
	folders []nodeproto.DiskFolder
	// used are the files the owner's sessions there used, and lacks is the
	// node that has no brain folders.
	used  []string
	lacks string
}

func (f *fakeCleaner) call(_ context.Context, node, method string, params, out any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	f.calls = append(f.calls, node+" "+method+" "+string(raw))
	var res any
	switch p := params.(type) {
	case nodeproto.DiskCleanParams:
		if !p.DryRun {
			f.disks.brains.Free += f.frees
		}
		res = nodeproto.DiskCleanResult{Items: []nodeproto.DiskCleanItem{{What: "Go's build cache", Bytes: f.frees}}}
	case nodeproto.DiskRemoveParams:
		i := slices.IndexFunc(f.folders, func(x nodeproto.DiskFolder) bool { return x.Path == p.Path })
		if i < 0 {
			return nodeproto.Errorf(nodeproto.CodeDenied, "%s: not a build folder that may go", p.Path)
		}
		n := f.folders[i].Bytes
		f.disks.brains.Free += n
		f.folders = slices.Delete(f.folders, i, i+1)
		res = nodeproto.DiskRemoveResult{Bytes: n, Free: f.disks.brains.Free}
	case nodeproto.DiskSessionsParams:
		if node == f.lacks {
			return nodeproto.Errorf(nodeproto.CodeNotFound, "the brain folder %s is not on this machine", p.Folders[0])
		}
		res = nodeproto.DiskSessionsResult{Used: slices.DeleteFunc(slices.Clone(p.Names), func(n string) bool { return !slices.Contains(f.used, n) })}
	default:
		res = nodeproto.DiskFoldersResult{Folders: f.folders}
	}
	if raw, err = json.Marshal(res); err == nil {
		err = json.Unmarshal(raw, out)
	}
	return err
}

func (f *fakeCleaner) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// withCleaner is a harness whose machine has a node that may clean up,
// and free bytes left on its disk.
func withCleaner(t *testing.T, cfg string, free uint64) (*harness, *diskService, *fakeCleaner) {
	t.Helper()
	h := newHarness(t, cfg)
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	mac := diskNode("aaa", "mac-mini", 460*testGB, free, time.Now())
	mac.Online = true
	mac.Declared.DiskClean = &nodeproto.DiskCleanCap{Sessions: true}
	mac.Effective.DiskClean = &nodeproto.DiskCleanCap{Sessions: true}
	f := &fakeDisks{data: disk.Space{Total: 453 * testGB, Free: 377 * testGB}, brains: disk.Space{Total: 460 * testGB, Free: free}, views: []nodes.View{mac}}
	d := useFakeDisks(h, f)
	c := &fakeCleaner{disks: f}
	d.call = c.call
	return h, d, c
}

// look has d look at now, when the node was just heard from.
func (f *fakeCleaner) look(t *testing.T, d *diskService, now time.Time) {
	t.Helper()
	*f.disks.views[0].LastSeen = now
	d.Look(t.Context(), now)
}

func pendingApprovals(h *harness) []store.Approval {
	h.t.Helper()
	list, _, err := h.b.store.Approvals(h.t.Context(), 1)
	if err != nil {
		h.t.Fatal(err)
	}
	return list
}

func updateTexts(h *harness) []string {
	var out []string
	for _, u := range h.Updates().Items {
		out = append(out, u.Text)
	}
	return out
}

func TestALowDiskIsCleanedUp(t *testing.T) {
	t.Parallel()
	h, d, c := withCleaner(t, `{"disk": {"dry_run": false}}`, 30*testGB)
	c.frees = 25 * testGB
	now := time.Now()
	if got, want := levels(d.Look(t.Context(), now)), "The core's data disk=ok mac-mini=ok"; got != want {
		t.Fatalf("after the cleanup: %s, want %s", got, want)
	}
	if got := c.called(); len(got) != 1 || got[0] != `aaa disk.clean {}` {
		t.Fatalf("calls: %q", got)
	}
	if got := updateTexts(h); len(got) != 1 || !strings.Contains(got[0], "had only 30.0 GB") || !strings.Contains(got[0], "55.0 GB free now") || !strings.Contains(got[0], "Go's build cache, 25.0 GB") {
		t.Fatalf("told: %q", got)
	}
	if got := h.SentTo(harnessDM); len(got) != 0 {
		t.Errorf("a cleanup that worked is no WhatsApp message: %q", got)
	}
	d.Look(t.Context(), now.Add(5*time.Minute))
	if got := c.called(); len(got) != 1 {
		t.Errorf("cleaned a disk with room: %q", got)
	}
	if l := h.auditOf("disk"); len(l) != 1 || l[0]["outcome"] != "deleted" {
		t.Errorf("audit: %v", l)
	}
}

func TestADryRunOnlySaysWhatWouldGo(t *testing.T) {
	t.Parallel()
	h, d, c := withCleaner(t, "", 15*testGB)
	c.frees = 5 * testGB
	c.folders = []nodeproto.DiskFolder{{Path: "/Users/you/os/out", Repo: "/Users/you/os", Bytes: 100 * testGB}}
	d.Look(t.Context(), time.Now())
	if got := c.called(); len(got) != 1 || got[0] != `aaa disk.clean {"all":true,"dry_run":true}` {
		t.Fatalf("calls: %q", got)
	}
	if got := updateTexts(h); len(got) != 1 || !strings.Contains(got[0], "running out") || !strings.Contains(got[0], "I could delete 5.0 GB") {
		t.Fatalf("told: %q", got)
	}
}

func TestATightDiskAsksAboutBuildFolders(t *testing.T) {
	t.Parallel()
	h, d, c := withCleaner(t, `{"disk": {"dry_run": false}}`, 15*testGB)
	c.frees = testGB
	old := time.Now().Add(-72 * time.Hour)
	c.folders = []nodeproto.DiskFolder{
		{Path: "/Users/you/os/out", Repo: "/Users/you/os", Bytes: 100 * testGB, Changed: old, InUse: true},
		{Path: "/Users/you/app/build", Repo: "/Users/you/app", Bytes: 60 * testGB, Changed: old, Keys: []string{"vm/id_ed25519"}},
		{Path: "/Users/you/web/dist", Repo: "/Users/you/web", Bytes: 3 * testGB, Changed: old},
	}
	now := time.Now()
	d.Look(t.Context(), now)
	alert := h.WaitSent(harnessDM, "running out of disk space")
	for _, want := range []string{"mac-mini", "16.0 GB of 460 GB free", "I deleted 1.0 GB", "/Users/you/os/out takes 100 GB; a program is using it", "I ask you about it"} {
		if !strings.Contains(alert, want) {
			t.Errorf("the alert lacks %q:\n%s", want, alert)
		}
	}
	// One question is enough: that folder alone makes room.
	list := pendingApprovals(h)
	if len(list) != 1 {
		t.Fatalf("approvals: %+v", list)
	}
	a := list[0]
	if !strings.Contains(a.Action, "Delete the build folder /Users/you/app/build on mac-mini (60.0 GB, last changed 3 days ago)") || !strings.Contains(a.Details, "vm/id_ed25519") {
		t.Errorf("the question: %q, %q", a.Action, a.Details)
	}
	// Asked once, however often it looks.
	c.look(t, d, now.Add(2*time.Hour))
	if list = pendingApprovals(h); len(list) != 1 {
		t.Fatalf("asked again: %+v", list)
	}
	for _, call := range c.called() {
		if strings.Contains(call, "disk.remove") {
			t.Fatalf("removed before the answer: %s", call)
		}
	}
	if w := h.Do(http.MethodPost, "/api/approvals/"+a.ID, map[string]any{"decision": "approve"}); w.Code != http.StatusOK {
		t.Fatalf("approving: %d %s", w.Code, w.Body)
	}
	h.WaitUpdate("Deleted /Users/you/app/build on mac-mini (60.0 GB)")
	if got := c.called(); !slices.Contains(got, `aaa disk.remove {"path":"/Users/you/app/build"}`) {
		t.Errorf("calls: %q", got)
	}
}

func TestANoToABuildFolderHolds(t *testing.T) {
	t.Parallel()
	h, d, c := withCleaner(t, `{"disk": {"dry_run": false}}`, 15*testGB)
	c.folders = []nodeproto.DiskFolder{{Path: "/Users/you/app/build", Repo: "/Users/you/app", Bytes: 60 * testGB, Changed: time.Now()}}
	now := time.Now()
	d.Look(t.Context(), now)
	list := pendingApprovals(h)
	if len(list) != 1 {
		t.Fatalf("approvals: %+v", list)
	}
	if w := h.Do(http.MethodPost, "/api/approvals/"+list[0].ID, map[string]any{"decision": "deny"}); w.Code != http.StatusOK {
		t.Fatalf("denying: %d %s", w.Code, w.Body)
	}
	h.WaitFor("the no to be noted", func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.st.Refused) == 1 && len(d.st.Asked) == 0
	})
	pending := func(after time.Duration) int {
		c.look(t, d, now.Add(after))
		return len(pendingApprovals(h))
	}
	if n := pending(2 * time.Hour); n != 0 {
		t.Errorf("asked again two hours after a no")
	}
	if n := pending(15 * 24 * time.Hour); n != 1 {
		t.Errorf("not asked again two weeks after a no: %d", n)
	}
	for _, call := range c.called() {
		if strings.Contains(call, "disk.remove") {
			t.Errorf("removed after a no: %s", call)
		}
	}
}

func TestAlertSaysWhyNothingWasCleanedUp(t *testing.T) {
	t.Parallel()
	h, d, c := withCleaner(t, `{"disk": {"dry_run": false}}`, 5*testGB)
	views, _ := d.nodes()
	views[0].Effective.DiskClean = nil
	d.Look(t.Context(), time.Now())
	// Critical: the alert comes first, and what could be done about it after.
	if got := updateTexts(h); len(got) != 2 || !strings.Contains(got[1], "almost no disk space") || !strings.Contains(got[0], "disk-clean waits for your approval") {
		t.Fatalf("told: %q", got)
	}
	if got := c.called(); len(got) != 0 {
		t.Errorf("called a node that may not clean up: %q", got)
	}
}

func TestCleanNowTakesTheBrainsOldTempFiles(t *testing.T) {
	t.Parallel()
	h, d, _ := withCleaner(t, `{"disk": {"dry_run": false}}`, 100*testGB)
	d.changed = func(fi os.FileInfo) time.Time {
		if fi.IsDir() {
			return time.Time{}
		}
		return fi.ModTime()
	}
	tmp := brainStateOf(h.DataDir(), "main").tmp
	write := func(rel string, age time.Duration) string {
		p := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, time.Now().Add(-age), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldSession := write("claude-501/-Users-you-main/s1/scratch", 10*24*time.Hour)
	newSession := write("claude-501/-Users-you-main/s2/scratch", time.Hour)
	oldFile := write("tmp.abc", 10*24*time.Hour)
	there := func() [3]bool {
		var out [3]bool
		for i, p := range []string{oldSession, newSession, oldFile} {
			_, err := os.Stat(p)
			out[i] = err == nil
		}
		return out
	}
	clean := func(dry bool) string {
		w := h.Do(http.MethodPost, "/api/disk/clean", map[string]any{"dry_run": dry})
		if w.Code != http.StatusOK {
			t.Fatalf("POST /api/disk/clean = %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	if body := clean(true); there() != [3]bool{true, true, true} || !strings.Contains(body, "old temp files of brain main") {
		t.Errorf("a dry run: %v, %s", there(), body)
	}
	if clean(false); there() != [3]bool{false, true, false} {
		t.Errorf("after the cleanup: %v", there())
	}
}

// A yes that comes once a lockdown or disk.dry_run began deletes nothing,
// however long ago the question was asked.
func TestAYesToABuildFolderWaitsForLockdownAndDryRun(t *testing.T) {
	t.Parallel()
	for name, block := range map[string]func(h *harness) error{
		"lockdown": func(h *harness) error { _, err := h.b.setLockdown(t.Context(), true, "dashboard"); return err },
		"dry_run": func(h *harness) error {
			_, err := h.b.cfgs.Update("", func(c *config.File) error { c.Disk.DryRun = new(true); return nil })
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d, c := withCleaner(t, `{"disk": {"dry_run": false}}`, 15*testGB)
			c.folders = []nodeproto.DiskFolder{{Path: "/Users/you/app/build", Repo: "/Users/you/app", Bytes: 60 * testGB, Changed: time.Now()}}
			d.Look(t.Context(), time.Now())
			list := pendingApprovals(h)
			if len(list) != 1 {
				t.Fatalf("approvals: %+v", list)
			}
			if err := block(h); err != nil {
				t.Fatal(err)
			}
			ap := list[0]
			ap.Status = store.ApprovalApproved
			d.decided(ap)
			for _, call := range c.called() {
				if strings.Contains(call, "disk.remove") {
					t.Errorf("removed: %s", call)
				}
			}
			h.WaitUpdate("I could not delete /Users/you/app/build on mac-mini: " + map[string]string{"lockdown": "a lockdown is on", "dry_run": "disk.dry_run is on"}[name])
		})
	}
}
