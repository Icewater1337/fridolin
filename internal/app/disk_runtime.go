package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Icewater1337/fridolin/internal/config"
	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/fsx"
	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/platform"
	"github.com/Icewater1337/fridolin/internal/store"
)

// The disk watch (internal/disk, docs/DISK.md): every disk.every_minutes
// it measures the disks the core can see, its data dir's and its brain
// folders', and takes what each node reports of its own. In the container
// the data dir lies on Docker's virtual disk, whose free space says
// nothing about the machine's: that is what the brain folders and the
// node on the machine show. Its state is core/disk.json, which the
// dashboard, the CLI and doctor read.

// diskFile is the watch's state in the data dir's core folder.
const diskFile = "disk.json"

// diskSeenFor is how old a node's report may be and still count; a node
// that is not heard from keeps its level until it is.
const diskSeenFor = 10 * time.Minute

// diskTellAgain is how long the owner hears nothing more about a disk
// that stays as full as they were told.
const diskTellAgain = 24 * time.Hour

// diskState is core/disk.json.
type diskState struct {
	At      time.Time     `json:"at,omitzero"`
	Volumes []disk.Volume `json:"volumes"`
	// Asked are the build folders the owner was asked about, by approval,
	// and Refused when they said no to one (diskFolderKey).
	Asked   map[string]diskAsk   `json:"asked,omitempty"`
	Refused map[string]time.Time `json:"refused,omitempty"`
}

// diskService runs the watch.
type diskService struct {
	b *App
	// look is held while it looks, so that two never write one state.
	look sync.Mutex
	mu   sync.Mutex
	st   diskState
	// running is set while a cleanup runs.
	running bool

	// The system, as functions, so tests use stand-ins.
	space func(path string) (total, free uint64, err error)
	nodes func() ([]nodes.View, error)
	call  func(ctx context.Context, node, method string, params, out any) error
	// changed is when a temp file of a brain last changed.
	changed func(fs.FileInfo) time.Time
}

func newDisks(b *App) *diskService {
	d := &diskService{b: b, space: platform.DiskSpace, call: b.nodes.Call, changed: platform.LastChange, nodes: func() ([]nodes.View, error) {
		if b.nodes == nil || !b.nodesEnabled {
			return nil, nil
		}
		return b.nodes.Views()
	}}
	st, err := readDiskState(b.cfgs.Boot().DataDir, os.ReadFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("disk: reading its state: %v", err)
	}
	d.st = st
	return d
}

// ReadDiskFile reads core/disk.json of dataDir, for the CLI and doctor.
func ReadDiskFile(dataDir string, read func(string) ([]byte, error)) ([]byte, error) {
	return read(filepath.Join(dataDir, "core", diskFile))
}

func readDiskState(dataDir string, read func(string) ([]byte, error)) (diskState, error) {
	var st diskState
	data, err := ReadDiskFile(dataDir, read)
	if err == nil {
		err = json.Unmarshal(data, &st)
	}
	return st, err
}

// saveLocked writes the state; the caller holds d.mu.
func (d *diskService) saveLocked() {
	dir, err := config.EnsureDir(d.b.cfgs.Boot().Layout().Core())
	if err == nil {
		var data []byte
		if data, err = json.MarshalIndent(d.st, "", "  "); err == nil {
			err = fsx.WriteFileAtomic(filepath.Join(dir, diskFile), append(data, '\n'), 0o600, false)
		}
	}
	if err != nil {
		log.Printf("disk: saving its state: %v", err)
	}
}

// Start looks on the schedule until ctx ends. The first look waits a
// minute: the nodes connect again first.
func (d *diskService) Start(ctx context.Context) {
	t := time.NewTimer(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cfg := d.b.cfgs.Get().Disk
		if cfg.Enabled {
			d.Look(ctx, time.Now())
		}
		t.Reset(cfg.Every)
	}
}

// Look measures every disk and notes the levels, cleans up a disk that
// runs out (disk_clean.go), and tells the owner of one that still does.
func (d *diskService) Look(ctx context.Context, now time.Time) []disk.Volume {
	d.look.Lock()
	defer d.look.Unlock()
	vols := d.note(now, nil)
	// A cleanup takes minutes: a disk that is all but full is told of
	// before it.
	d.tellOf(ctx, now, disk.Critical, nil)
	var due []disk.Volume
	for _, v := range vols {
		if v.CleanDue(now) {
			due = append(due, v)
		}
	}
	var more map[string][]string
	if len(due) > 0 {
		more = d.cleanUp(ctx, now, due)
		vols = d.volumes()
	}
	d.tellOf(ctx, now, disk.Tight, more)
	return vols
}

// note measures every disk and keeps what it saw; free are the bytes free
// a node answered just now, which its next heartbeat brings too.
func (d *diskService) note(now time.Time, free map[string]uint64) []disk.Volume {
	vols := d.measure(now, free)
	at := now.UTC().Truncate(time.Second)
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range vols {
		v := &vols[i]
		var was disk.Volume
		if j := slices.IndexFunc(d.st.Volumes, v.Was); j >= 0 {
			was = d.st.Volumes[j]
		}
		v.Level, v.Since, v.Told, v.ToldAt, v.Cleaned = v.Limits.Next(was.Level, v.Free), was.Since, was.Told, was.ToldAt, was.Cleaned
		if v.Level != was.Level || v.Since.IsZero() {
			v.Since = at
		}
	}
	// A node that is away keeps what it last was.
	for _, old := range d.st.Volumes {
		if old.Node != "" && !slices.ContainsFunc(vols, func(v disk.Volume) bool { return v.Was(old) }) && d.known(old.Node) {
			vols = append(vols, old)
		}
	}
	slices.SortFunc(vols, func(a, b disk.Volume) int {
		return cmp.Or(boolFirst(a.Core, b.Core), strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	d.st.At, d.st.Volumes = at, vols
	d.saveLocked()
	return slices.Clone(vols)
}

func boolFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// known reports whether node id is still one of the core's.
func (d *diskService) known(id string) bool {
	views, err := d.nodes()
	return err != nil || slices.ContainsFunc(views, func(v nodes.View) bool { return v.ID == id && v.Device == nodeproto.DeviceApproved })
}

// measure is every disk as it is now, without its level: the nodes' own
// reports and what the core sees, one entry a disk. free are the bytes
// free some nodes answered since their last report.
func (d *diskService) measure(now time.Time, free map[string]uint64) []disk.Volume {
	cfg := d.b.cfgs.Get()
	before := d.volumes()
	set := disk.Limits{Low: uint64(cfg.Disk.LowGB) * 1e9, Tight: uint64(cfg.Disk.TightGB) * 1e9, Critical: uint64(cfg.Disk.CriticalGB) * 1e9}
	var vols []disk.Volume
	views, err := d.nodes()
	if err != nil {
		log.Printf("disk: the nodes: %v", err)
	}
	for _, n := range views {
		r := n.Resources
		if n.Device != nodeproto.DeviceApproved || r == nil || r.DiskTotal == 0 || n.LastSeen == nil || now.Sub(*n.LastSeen) > diskSeenFor {
			continue
		}
		s, seen := disk.Space{Total: r.DiskTotal, Free: r.DiskFree}, n.LastSeen.UTC()
		if f := free[n.ID]; f > 0 {
			s.Free, seen = f, now.UTC().Truncate(time.Second)
		}
		vols = append(vols, disk.Volume{ID: "node:" + n.ID, Name: n.Name, Node: n.ID, Space: s, Limits: disk.LimitsFor(s.Total, set), Seen: seen})
	}
	// core adds a disk the core sees at path, unless it is one already
	// there; what the core sees is fresher than a node's report.
	core := func(id, name, path string, data bool) {
		total, left, err := d.space(path)
		if err != nil || total == 0 {
			return
		}
		s := disk.Space{Total: total, Free: left}
		for i := range vols {
			v := &vols[i]
			// A disk that was the core's machine's stays that, however much
			// was written or deleted since the node's last report.
			known := slices.ContainsFunc(before, func(old disk.Volume) bool { return old.ID == v.ID && old.Core })
			if disk.SameDisk(v.Space, s) || known && disk.SameSize(v.Space, s) {
				v.Core, v.Free, v.Seen = true, left, now.UTC().Truncate(time.Second)
				v.Data = v.Data || data
				return
			}
		}
		vols = append(vols, disk.Volume{ID: id, Name: name, Core: true, Data: data, Space: s, Limits: disk.LimitsFor(total, set), Seen: now.UTC().Truncate(time.Second)})
	}
	for _, br := range d.b.brainMgr.Brains() {
		core("core:"+br.ID(), "The core's machine", AbsPath(br.Dir()), false)
	}
	name := "The core's machine"
	if slices.ContainsFunc(vols, func(v disk.Volume) bool { return v.Core }) {
		name = "The core's data disk"
	}
	core("core:data", name, AbsPath(cfg.DataDir), true)
	return vols
}

// tellOf tells the owner of the disks at level from or worse, and of
// those that have room again; more are further lines for a disk's alert,
// by its ID.
func (d *diskService) tellOf(ctx context.Context, now time.Time, from disk.Level, more map[string][]string) {
	d.mu.Lock()
	news := newsOf(d.st.Volumes, now, from, more)
	if len(news) > 0 {
		d.saveLocked()
	}
	d.mu.Unlock()
	for _, u := range news {
		d.tell(ctx, u)
	}
}

// newsOf is what the owner is to hear of vols now, and notes in them that
// they were told: a disk that came to be tight or critical, or still is a
// day later, and one that has room again after that.
func newsOf(vols []disk.Volume, now time.Time, from disk.Level, more map[string][]string) []store.Update {
	var out []store.Update
	for i := range vols {
		v := &vols[i]
		switch {
		case v.Level.AtLeast(from) && (v.Told == "" || !v.Told.AtLeast(v.Level) || now.Sub(v.ToldAt) >= diskTellAgain):
			v.Told, v.ToldAt = v.Level, now.UTC().Truncate(time.Second)
			out = append(out, store.Update{Kind: updateDisk, Source: "disk", Alert: true,
				Text: outboundmsg.DiskAlert(v.Name, disk.Size(v.Free), disk.Size(v.Total), v.Level == disk.Critical, more[v.ID])})
		case v.Told != "" && v.ToldAt.Equal(now.UTC().Truncate(time.Second)) && v.Level.AtLeast(disk.Tight) && len(more[v.ID]) > 0:
			out = append(out, store.Update{Kind: updateDisk, Source: "disk", Alert: true, Text: outboundmsg.DiskCleanNews(v.Name, more[v.ID])})
		case v.Told != "" && v.Level == disk.OK:
			v.Told, v.ToldAt = "", time.Time{}
			out = append(out, store.Update{Kind: updateDisk, Source: "disk", Text: outboundmsg.DiskFine(v.Name, disk.Size(v.Free))})
		}
	}
	return out
}

func (d *diskService) tell(ctx context.Context, u store.Update) {
	target := ownerChat(d.b.cfgs.Get())
	if target == "" {
		return
	}
	if err := d.b.notifyOwner(ctx, target, u); err != nil {
		log.Printf("disk: telling the owner: %v", err)
	}
}

// volumes are the disks as last seen.
func (d *diskService) volumes() []disk.Volume {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.st.Volumes)
}

// diskView is GET /api/disk.
type diskView struct {
	Enabled      bool          `json:"enabled"`
	EveryMinutes int           `json:"every_minutes"`
	DryRun       bool          `json:"dry_run"`
	Running      bool          `json:"running"`
	At           *time.Time    `json:"at"`
	Volumes      []disk.Volume `json:"volumes"`
}

func (d *diskService) view() diskView {
	cfg := d.b.cfgs.Get().Disk
	d.mu.Lock()
	defer d.mu.Unlock()
	return diskView{Enabled: cfg.Enabled, EveryMinutes: int(cfg.Every / time.Minute), DryRun: cfg.DryRun, Running: d.running, At: timeOrNil(d.st.At), Volumes: append([]disk.Volume{}, d.st.Volumes...)}
}

func (b *App) newDiskAPI() *httpapi.DiskAPI {
	return &httpapi.DiskAPI{
		Status: func(context.Context) (any, error) { return b.disks.view(), nil },
		Clean:  func(ctx context.Context, all, dry bool) (any, error) { return b.disks.CleanNow(ctx, all, dry) },
	}
}

// opsDisk is a disk as system_status shows it.
type opsDisk struct {
	Name       string     `json:"name"`
	Core       bool       `json:"core,omitempty"`
	Level      disk.Level `json:"level"`
	FreeBytes  uint64     `json:"free_bytes"`
	TotalBytes uint64     `json:"total_bytes"`
	Seen       *time.Time `json:"seen,omitempty"`
}

func (d *diskService) opsView() []opsDisk {
	out := []opsDisk{}
	for _, v := range d.volumes() {
		out = append(out, opsDisk{Name: v.Name, Core: v.Core, Level: v.Level, FreeBytes: v.Free, TotalBytes: v.Total, Seen: timeOrNil(v.Seen)})
	}
	return out
}

// coreFree is what is free on the fullest of the core's own disks, false
// while none was measured.
func (d *diskService) coreFree() (uint64, bool) {
	var free uint64
	known := false
	for _, v := range d.volumes() {
		if (v.Core || v.Data) && (!known || v.Free < free) {
			free, known = v.Free, true
		}
	}
	return free, known
}
