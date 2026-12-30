package app

import (
	"os"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/doctor"
)

func TestDoctorNamesTheFullDisk(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "")
	now := time.Now()
	f := &fakeDisks{data: disk.Space{Total: 460 * testGB, Free: 18 * testGB}, brains: disk.Space{Total: 460 * testGB, Free: 18 * testGB}}
	d := useFakeDisks(h, f)
	env := &doctor.Env{Config: h.b.cfgs.Get(), ReadFile: os.ReadFile, Now: func() time.Time { return now }}
	if r := checkDisks(t.Context(), env); r.Status != doctor.OK {
		t.Errorf("before the first look: %+v", r)
	}
	d.Look(t.Context(), now)
	if r := checkDisks(t.Context(), env); r.Status != doctor.Warn || r.Detail != "The core's machine 18.0 GB of 460 GB free (tight)" {
		t.Errorf("a tight disk: %+v", r)
	}
	now = now.Add(time.Hour)
	if r := checkDisks(t.Context(), env); r.Status != doctor.Warn || r.Fix != "is the bridge running?" {
		t.Errorf("an old look: %+v", r)
	}
}
