package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/doctor"
)

// The disk watch's check: the disks of the core's machine and the nodes
// as core/disk.json has them. The check "disk" measures the data dir
// itself, which in the container is Docker's virtual disk.
var diskDoctorChecks = []doctor.Check{
	{ID: "disks", Title: "disks have room", Applies: func(env *doctor.Env) bool { return env.Config != nil }, Run: checkDisks},
}

func checkDisks(_ context.Context, env *doctor.Env) doctor.Result {
	cfg := env.Config.Disk
	if !cfg.Enabled {
		return doctor.Result{Status: doctor.OK, Detail: "off (disk.enabled)"}
	}
	st, err := readDiskState(env.Config.DataDir, env.ReadFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return doctor.Result{Status: doctor.OK, Detail: "not looked yet: the first look comes a minute after the bridge starts"}
	case err != nil:
		return doctor.Result{Status: doctor.Warn, Detail: "core/" + diskFile + ": " + err.Error()}
	}
	if age := env.Time().Sub(st.At); age > 3*cfg.Every+time.Minute {
		return doctor.Result{Status: doctor.Warn, Detail: fmt.Sprintf("last looked %s ago, due every %s", age.Round(time.Minute), cfg.Every), Fix: "is the bridge running?"}
	}
	status := doctor.OK
	var parts []string
	for _, v := range st.Volumes {
		part := fmt.Sprintf("%s %s of %s free", v.Name, disk.Size(v.Free), disk.Size(v.Total))
		if v.Level != disk.OK {
			part += " (" + string(v.Level) + ")"
		}
		if v.Level.AtLeast(disk.Tight) {
			status = doctor.Warn
		}
		parts = append(parts, part)
	}
	res := doctor.Result{Status: status, Detail: strings.Join(parts, "; ")}
	if status != doctor.OK {
		res.Fix = "free up space there (docs/DISK.md)"
	}
	return res
}
