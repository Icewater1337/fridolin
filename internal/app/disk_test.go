package app

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
)

const testGB = 1_000_000_000

// fakeDisks stands in for the disks the core sees by path, and for the
// nodes with what they report.
type fakeDisks struct {
	data, brains disk.Space
	views        []nodes.View
}

func useFakeDisks(h *harness, f *fakeDisks) *diskService {
	d := h.b.disks
	data := AbsPath(h.DataDir())
	d.space = func(p string) (uint64, uint64, error) {
		s := f.brains
		if p == data {
			s = f.data
		}
		if s.Total == 0 {
			return 0, 0, errors.New("no such disk")
		}
		return s.Total, s.Free, nil
	}
	d.nodes = func() ([]nodes.View, error) { return f.views, nil }
	return d
}

func diskNode(id, name string, total, free uint64, seen time.Time) nodes.View {
	return nodes.View{Node: &nodes.Node{ID: id, Name: name, Device: nodeproto.DeviceApproved, LastSeen: &seen,
		Resources: &nodeproto.HostStats{DiskTotal: total, DiskFree: free}}}
}

func levels(vols []disk.Volume) string {
	var out []string
	for _, v := range vols {
		out = append(out, v.Name+"="+string(v.Level))
	}
	return strings.Join(out, " ")
}

// The container's data dir lies on Docker's virtual disk, which looks
// empty while the machine's own is nearly full: the brains' folders and
// the machine's node show the real one, as one disk.
func TestDiskWatchSeesTheMachinesDiskNotDockers(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	h.AddBrain(manifest.Manifest{ID: "main", Name: "Main", Routing: manifest.Routing{HandlesDMs: true}})
	now := time.Now()
	f := &fakeDisks{data: disk.Space{Total: 453 * testGB, Free: 377 * testGB}, brains: disk.Space{Total: 461 * testGB, Free: 30 * testGB},
		views: []nodes.View{diskNode("aaa", "mac-mini", 460*testGB, 31*testGB, now), diskNode("bbb", "vps", 32*testGB, 12*testGB, now)}}
	d := useFakeDisks(h, f)

	if got, want := levels(d.Look(t.Context(), now)), "The core's data disk=ok mac-mini=low vps=ok"; got != want {
		t.Fatalf("disks: %s, want %s", got, want)
	}
	if out := h.Updates().Items; len(out) != 0 {
		t.Fatalf("a low disk is on the dashboard only, got %v", out)
	}

	// The node goes away: the core still sees its machine's disk, and the
	// other node keeps its level.
	f.views = []nodes.View{diskNode("aaa", "mac-mini", 460*testGB, 31*testGB, now), diskNode("bbb", "vps", 32*testGB, 12*testGB, now)}
	later := now.Add(time.Hour)
	if got, want := levels(d.Look(t.Context(), later)), "The core's data disk=ok The core's machine=low vps=ok"; got != want {
		t.Fatalf("with the nodes away: %s, want %s", got, want)
	}
}

func TestDiskWatchTellsTheOwnerOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	now := time.Now()
	f := &fakeDisks{data: disk.Space{Total: 460 * testGB, Free: 80 * testGB}, brains: disk.Space{Total: 460 * testGB, Free: 80 * testGB}}
	d := useFakeDisks(h, f)
	// look returns what the owner was told by it.
	look := func(free uint64, after time.Duration) []string {
		t.Helper()
		f.data.Free, f.brains.Free = free, free
		before := len(h.Updates().Items)
		d.Look(t.Context(), now.Add(after))
		all := h.Updates().Items
		var out []string
		for _, u := range all[:len(all)-before] {
			// Why nothing was cleaned up here is another message's matter.
			if !strings.Contains(u.Text, "could not clean up there") || strings.Contains(u.Text, "disk space") {
				out = append(out, u.Text)
			}
		}
		return out
	}
	if got := look(80*testGB, 0); len(got) != 0 {
		t.Fatalf("a disk with room: %v", got)
	}
	if got := look(18*testGB, time.Minute); len(got) != 1 || !strings.Contains(got[0], "running out") || !strings.Contains(got[0], "18.0 GB of 460 GB") {
		t.Fatalf("a tight disk: %v", got)
	}
	if got := look(17*testGB, time.Hour); len(got) != 0 {
		t.Fatalf("told twice: %v", got)
	}
	if got := look(3*testGB, 2*time.Hour); len(got) != 1 || !strings.Contains(got[0], "almost no disk space") {
		t.Fatalf("a critical disk: %v", got)
	}
	// It survives a restart: the state is in the file.
	st, err := readDiskState(h.DataDir(), os.ReadFile)
	if err != nil || len(st.Volumes) != 1 || st.Volumes[0].Told != disk.Critical {
		t.Fatalf("the state file: %+v, %v", st, err)
	}
	if got := look(3*testGB, 27*time.Hour); len(got) != 1 {
		t.Fatalf("still critical a day later: %v", got)
	}
	if got := look(90*testGB, 28*time.Hour); len(got) != 1 || !strings.Contains(got[0], "has room again") {
		t.Fatalf("room again: %v", got)
	}
	if got := look(18*testGB, 29*time.Hour); len(got) != 1 {
		t.Fatalf("tight again: %v", got)
	}
	// No browser takes the app's pushes: the alerts went to WhatsApp too,
	// the good news did not.
	h.WaitSent(harnessDM, "almost no disk space")
	for _, m := range h.SentTo(harnessDM) {
		if strings.Contains(m, "room again") {
			t.Errorf("sent to WhatsApp: %q", m)
		}
	}
}

func TestDiskAPI(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	d := useFakeDisks(h, &fakeDisks{data: disk.Space{Total: 460 * testGB, Free: 80 * testGB}, brains: disk.Space{Total: 460 * testGB, Free: 80 * testGB}})
	d.Look(t.Context(), time.Now())
	w := h.Do(http.MethodGet, "/api/disk", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"level":"ok"`) || !strings.Contains(w.Body.String(), `"every_minutes":5`) {
		t.Fatalf("GET /api/disk = %d %s", w.Code, w.Body)
	}
}
