package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/audit"
	"github.com/Icewater1337/fridolin/internal/disk"
	"github.com/Icewater1337/fridolin/internal/diskclean"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
	outboundmsg "github.com/Icewater1337/fridolin/internal/outbound"
	"github.com/Icewater1337/fridolin/internal/store"
)

// Cleaning up a disk that runs out (docs/DISK.md). A low disk loses what
// nobody used for a day, a tight one every cache that can be made again:
// on the core's machine and the nodes through disk-clean, whose list is
// the node's own (internal/diskclean), and in the data dir what the
// brains' runs left in their temp folders and caches. A large folder of
// build output goes only once the owner said yes to it.

// diskNotify is the Notify of the approvals the disk watch asks for: no
// brain's id has a colon, so it never names one.
const diskNotify = "fridolin:disk"

const (
	// brainTempFor is how long a brain's temp files stay after the last of
	// them changed.
	brainTempFor = 7 * 24 * time.Hour
	// maxDiskAsks is how many build folders the owner is asked about at
	// once, and diskRefusedFor how long a no to one holds.
	maxDiskAsks    = 3
	diskRefusedFor = 14 * 24 * time.Hour
	// diskNewsFrom is the least a cleanup must have freed to be told of.
	diskNewsFrom = 1_000_000_000
)

var errDiskBusy = apperr.New(apperr.Conflict, "the disks are being looked at or cleaned up; try again when that is done")

// diskAsk is a build folder the owner was asked about.
type diskAsk struct {
	Node   string               `json:"node"`
	Name   string               `json:"name"`
	Folder nodeproto.DiskFolder `json:"folder"`
	At     time.Time            `json:"at"`
}

func diskFolderKey(node, path string) string { return node + ":" + path }

// CleanNow cleans up every disk now, however full it is. With all it
// takes every cache that can be made again; dry only reports, whatever
// disk.dry_run says.
func (d *diskService) CleanNow(ctx context.Context, all, dry bool) (diskView, error) {
	if !d.look.TryLock() {
		return diskView{}, errDiskBusy
	}
	defer d.look.Unlock()
	// The caller may go away; what was begun is noted all the same.
	ctx = context.WithoutCancel(ctx)
	now := time.Now()
	vols := d.note(now, nil)
	d.sweep(ctx, now, vols, func(disk.Volume) bool { return all }, dry)
	return d.view(), nil
}

// cleanUp cleans up the disks due and returns what the owner's alert says
// about each, by volume. It asks about build folders where a disk stays
// tight.
func (d *diskService) cleanUp(ctx context.Context, now time.Time, due []disk.Volume) map[string][]string {
	dry := d.sweep(ctx, now, due, func(v disk.Volume) bool { return v.Level.AtLeast(disk.Tight) }, false)
	more := map[string][]string{}
	for _, v := range d.volumes() {
		i := slices.IndexFunc(due, v.Was)
		if i < 0 || v.Cleaned == nil {
			continue
		}
		c := v.Cleaned
		deleted := ""
		if c.Bytes() > 0 {
			deleted = disk.Size(c.Bytes())
		}
		if v.Level == disk.OK {
			if !dry && c.Bytes() >= diskNewsFrom && v.Told == "" {
				d.tell(ctx, store.Update{Kind: updateDisk, Source: "disk",
					Text: outboundmsg.DiskCleaned(v.Name, disk.Size(due[i].Free), disk.Size(v.Free), cleanLines(c))})
			}
			continue
		}
		if !v.Level.AtLeast(disk.Tight) {
			continue
		}
		if c.Error != "" {
			more[v.ID] = append(more[v.ID], outboundmsg.DiskCleanRefused(c.Error))
			continue
		}
		// A critical disk's alert is out already; "found nothing" is no
		// reason for a second message.
		if deleted != "" || !v.ToldAt.Equal(now.UTC().Truncate(time.Second)) {
			more[v.ID] = append(more[v.ID], outboundmsg.DiskCleanNote(deleted, dry))
		}
		if !dry && v.Node != "" {
			more[v.ID] = append(more[v.ID], d.askForFolders(ctx, now, v)...)
		}
	}
	return more
}

func cleanLines(c *disk.Cleanup) []string {
	var out []string
	for _, it := range c.Items {
		if it.Bytes > 0 && it.Error == "" && !it.Cloud {
			out = append(out, it.What+", "+disk.Size(it.Bytes))
		}
	}
	return out
}

// sweep cleans up vols, each as far as all says, measures again, and
// notes on each what went. It reports whether it only looked: as disk.dry_run
// or forceDry say, or in a lockdown.
func (d *diskService) sweep(ctx context.Context, now time.Time, vols []disk.Volume, all func(disk.Volume) bool, forceDry bool) bool {
	dry := forceDry || d.b.cfgs.Get().Disk.DryRun || d.b.locked()
	d.setRunning(true)
	defer d.setRunning(false)
	done := map[string]*disk.Cleanup{}
	free := map[string]uint64{}
	for _, v := range vols {
		if ctx.Err() != nil {
			return dry
		}
		c := d.clean(ctx, now, v, nodeproto.DiskCleanParams{All: all(v), DryRun: dry})
		d.moveFiles(ctx, now, v, c, dry)
		done[v.ID] = c
		if v.Node != "" {
			free[v.Node] = c.Free
		}
		detail := fmt.Sprintf("%s: %s free, %d things, %s", v.Name, disk.Size(v.Free), len(c.Items), disk.Size(c.Bytes()))
		outcome := "deleted"
		switch {
		case c.Error != "":
			outcome = "failed: " + c.Error
		case dry:
			outcome = "would delete"
		}
		log.Printf("disk: cleanup of %s: %s", detail, outcome)
		d.b.audit.Append(audit.Entry{Kind: audit.Disk, By: "disk", ID: v.ID, Risk: "write", Detail: detail, Outcome: outcome})
	}
	d.note(now, free)
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.st.Volumes {
		v := &d.st.Volumes[i]
		for _, was := range vols {
			if v.Was(was) {
				v.Cleaned = done[was.ID]
			}
		}
	}
	d.saveLocked()
	return dry
}

func (d *diskService) setRunning(on bool) {
	d.mu.Lock()
	d.running = on
	d.mu.Unlock()
}

// clean cleans up v: its node's leftovers, and the data dir's where that
// lies on it.
func (d *diskService) clean(ctx context.Context, now time.Time, v disk.Volume, p nodeproto.DiskCleanParams) *disk.Cleanup {
	c := &disk.Cleanup{At: now.UTC().Truncate(time.Second), All: p.All, DryRun: p.DryRun, Items: []disk.Item{}}
	if v.Data {
		c.Items = append(c.Items, d.cleanBrains(ctx, now, p)...)
	}
	if v.Node == "" {
		if c.Bytes() == 0 {
			c.Error = "no node of yours runs on this machine; one could clean it up (docs/DISK.md)"
		}
		return c
	}
	if why := d.mayClean(v.Node); why != "" {
		c.Error = why
		return c
	}
	var res nodeproto.DiskCleanResult
	if err := d.call(ctx, v.Node, nodeproto.MethodDiskClean, p, &res); err != nil {
		c.Error = err.Error()
		return c
	}
	for _, it := range res.Items {
		c.Items = append(c.Items, disk.Item{What: it.What, Bytes: it.Bytes, Error: it.Error})
	}
	c.Free = res.Free
	return c
}

// usedInSessions asks the node on the core's machine which of names, files
// in folders, the owner's own Claude Code and Codex sessions there used
// since then.
func (d *diskService) usedInSessions(ctx context.Context, since time.Time, folders, names []string) (map[string]bool, error) {
	err := errors.New("no node of yours runs on this machine, which could read them (docs/DISK.md)")
	for _, v := range d.volumes() {
		if !v.Core || v.Node == "" {
			continue
		}
		if why := d.may(v.Node, nodeproto.MethodDiskSessions, "reading your sessions"); why != "" {
			err = fmt.Errorf("%s: %s", v.Name, why)
			continue
		}
		// Two machines may have disks alike, and measure takes the wrong
		// one for the core's. A node without the folders refuses.
		var res nodeproto.DiskSessionsResult
		if cerr := d.call(ctx, v.Node, nodeproto.MethodDiskSessions, nodeproto.DiskSessionsParams{Since: since, Folders: folders, Names: names}, &res); cerr != nil {
			err = fmt.Errorf("%s: %w", v.Name, cerr)
			continue
		}
		used := map[string]bool{}
		for _, name := range res.Used {
			used[name] = true
		}
		return used, nil
	}
	return nil, err
}

// mayClean says why the core cannot clean up node id, "" when it can.
func (d *diskService) mayClean(id string) string {
	return d.may(id, nodeproto.MethodDiskClean, "disk-clean")
}

// may says why the core cannot call method, a part of disk-clean that what
// names for the owner, on node id; "" when it can.
func (d *diskService) may(id, method, what string) string {
	views, err := d.nodes()
	if err != nil {
		return err.Error()
	}
	i := slices.IndexFunc(views, func(v nodes.View) bool { return v.ID == id })
	switch {
	case i < 0:
		return "the node is gone"
	case !views[i].Online:
		return "the node is offline"
	case !views[i].Declared.Allows(method):
		return "the node does not offer " + what + " (docs/DISK.md)"
	case !views[i].Effective.Allows(method):
		return what + " waits for your approval on the Nodes page"
	}
	return ""
}

// cleanBrains deletes what the brains' runs left in the data dir: temp
// files nobody touched for a week and, with p.All, npm's and pip's caches.
// The other caches of a brain hold what is slow to fetch again, such as
// language models.
func (d *diskService) cleanBrains(ctx context.Context, now time.Time, p nodeproto.DiskCleanParams) []disk.Item {
	var out []disk.Item
	add := func(what string, bytes uint64, err error) {
		if err != nil {
			out = append(out, disk.Item{What: what, Bytes: bytes, Error: err.Error()})
		} else if bytes > 0 {
			out = append(out, disk.Item{What: what, Bytes: bytes})
		}
	}
	for _, br := range d.b.brainMgr.Brains() {
		st := brainStateOf(AbsPath(d.b.cfgs.Get().DataDir), br.ID())
		// The Claude CLI keeps one folder per session below its own, two
		// levels down: claude-<uid>/<project>/<session>.
		sessions, _ := filepath.Glob(filepath.Join(st.tmp, "claude-*", "-*"))
		var temp uint64
		var failed error
		for _, dir := range append(sessions, st.tmp) {
			n, err := diskclean.SweepEntries(ctx, dir, now.Add(-brainTempFor), d.changed, p.DryRun)
			temp, failed = temp+n, errors.Join(failed, err)
		}
		add("old temp files of brain "+br.ID(), temp, failed)
		if !p.All {
			continue
		}
		for _, cache := range []string{filepath.Join("npm", "_cacache"), "pip"} {
			n, err := diskclean.Sweep(ctx, filepath.Join(st.cache, cache), now.Add(-24*time.Hour), func(string) bool { return true }, p.DryRun)
			add(strings.Split(cache, string(filepath.Separator))[0]+"'s cache of brain "+br.ID(), n, err)
		}
	}
	return out
}

// askForFolders asks the owner about the largest build folders on v's
// node, as many as it takes to have room again and at most maxDiskAsks,
// and returns what the alert says about them.
func (d *diskService) askForFolders(ctx context.Context, now time.Time, v disk.Volume) []string {
	var res nodeproto.DiskFoldersResult
	if err := d.call(ctx, v.Node, nodeproto.MethodDiskFolders, struct{}{}, &res); err != nil {
		log.Printf("disk: looking for build folders on %s: %v", v.Name, err)
		return nil
	}
	d.mu.Lock()
	open := map[string]bool{}
	room := v.Free
	for id, a := range d.st.Asked {
		// Its approval ran out while the bridge was down.
		if now.Sub(a.At) > d.b.approvalTimeout()+time.Hour {
			delete(d.st.Asked, id)
			continue
		}
		open[diskFolderKey(a.Node, a.Folder.Path)] = true
		if a.Node == v.Node {
			room += a.Folder.Bytes
		}
	}
	for key, at := range d.st.Refused {
		if now.Sub(at) >= diskRefusedFor {
			delete(d.st.Refused, key)
			continue
		}
		open[key] = true
	}
	asked := len(d.st.Asked)
	d.mu.Unlock()

	var lines []string
	n := 0
	for _, f := range res.Folders {
		if room >= v.Limits.Goal() || asked+n >= maxDiskAsks {
			break
		}
		switch {
		case open[diskFolderKey(v.Node, f.Path)]:
			continue
		case f.InUse:
			lines = append(lines, outboundmsg.DiskFolderInUse(f.Path, disk.Size(f.Bytes)))
			continue
		}
		if err := d.ask(ctx, now, diskAsk{Node: v.Node, Name: v.Name, Folder: f, At: now.UTC().Truncate(time.Second)}); err != nil {
			log.Printf("disk: asking the owner about %s: %v", f.Path, err)
			break
		}
		n++
		room += f.Bytes
	}
	if n > 0 {
		lines = append(lines, outboundmsg.DiskAsked(n))
	}
	return lines
}

// ask stores an approval for deleting a's folder and puts its poll into
// the owner's chat. Its answer comes to decided.
func (d *diskService) ask(ctx context.Context, now time.Time, a diskAsk) error {
	b := d.b
	target := ownerChat(b.cfgs.Get())
	if target == "" {
		return errors.New("allowed_numbers holds no number of the owner")
	}
	f := a.Folder
	ap := store.Approval{Kind: approvalKind, ID: "a" + randomToken(9), Run: "disk", Thread: target, Chat: target,
		Notify: diskNotify, Risk: "write",
		Action:    outboundmsg.DiskFolderQuestion(f.Path, a.Name, disk.Size(f.Bytes), roughly(now.Sub(f.Changed))),
		Details:   outboundmsg.DiskFolderDetails(f.Repo, f.Keys),
		CreatedAt: now, ExpiresAt: now.Add(b.approvalTimeout())}
	// Before the poll: its answer may come at once.
	d.mu.Lock()
	if d.st.Asked == nil {
		d.st.Asked = map[string]diskAsk{}
	}
	d.st.Asked[ap.ID] = a
	d.saveLocked()
	d.mu.Unlock()
	err := b.store.AddApproval(ctx, ap)
	if err == nil {
		if err = b.outbox.Poll(ctx, target, outboundmsg.ApprovalQuestion(ap.Action), []string{outboundmsg.ApprovalYes, outboundmsg.ApprovalNo, outboundmsg.ApprovalDraft}, approvalRefPrefix+ap.ID); err != nil {
			_, _ = b.store.DecideApproval(ctx, ap.ID, store.ApprovalDenied, "", "bridge", now)
		}
	}
	if err != nil {
		d.takeAsk(ap.ID)
		return err
	}
	b.audit.Append(audit.Entry{Kind: audit.ApprovalRequested, Chat: target, Run: ap.Run, ID: ap.ID, Risk: ap.Risk, Detail: ap.Action, Outcome: "pending"})
	return nil
}

// roughly writes a time ago in its largest unit: "3 days".
func roughly(d time.Duration) string {
	unit := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case d >= 48*time.Hour:
		return unit(int(d/(24*time.Hour)), "day")
	case d >= 2*time.Hour:
		return unit(int(d/time.Hour), "hour")
	}
	return unit(max(int(d/time.Minute), 1), "minute")
}

func (d *diskService) takeAsk(id string) (diskAsk, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a, ok := d.st.Asked[id]
	delete(d.st.Asked, id)
	d.saveLocked()
	return a, ok
}

// decided takes the owner's answer about a build folder: a yes deletes it
// on its node, which looks at it again first, unless a lockdown,
// disk.dry_run or the node's disk-clean says no by now; a no holds for two
// weeks.
// No answer asks again when the disk is tight then.
func (d *diskService) decided(ap store.Approval) {
	a, ok := d.takeAsk(ap.ID)
	if !ok {
		log.Printf("disk: approval %s is not one of the watch's", ap.ID)
		return
	}
	f := a.Folder
	note := func(outcome string) {
		d.b.audit.Append(audit.Entry{Kind: audit.Disk, By: "disk", ID: ap.ID, Risk: "write", Detail: a.Name + ": " + f.Path + ", " + disk.Size(f.Bytes), Outcome: outcome})
	}
	if ap.Status != store.ApprovalApproved {
		if ap.Status == store.ApprovalDenied {
			d.mu.Lock()
			if d.st.Refused == nil {
				d.st.Refused = map[string]time.Time{}
			}
			d.st.Refused[diskFolderKey(a.Node, f.Path)] = time.Now().UTC().Truncate(time.Second)
			d.saveLocked()
			d.mu.Unlock()
		}
		note("not deleted: the owner's answer was " + ap.Status)
		return
	}
	ctx := context.Background()
	// After a round that runs (whose cleanup on the node would answer
	// busy), and with what holds once it is over: the question may be old.
	d.look.Lock()
	defer d.look.Unlock()
	var res nodeproto.DiskRemoveResult
	failure := ""
	switch {
	case d.b.locked():
		failure = "a lockdown is on. I ask again if the disk is still tight once it ends"
	case d.b.cfgs.Get().Disk.DryRun:
		failure = "disk.dry_run is on. I ask again if the disk is still tight once it is off"
	default:
		failure = d.mayClean(a.Node)
	}
	if failure != "" {
		note("not deleted: " + failure)
	} else if err := d.call(ctx, a.Node, nodeproto.MethodDiskRemove, nodeproto.DiskRemoveParams{Path: f.Path}, &res); err != nil {
		failure = err.Error()
		note("failed: " + failure)
	} else {
		note("deleted")
	}
	d.tell(ctx, store.Update{Kind: updateDisk, Source: "disk", Alert: failure != "",
		Text: outboundmsg.DiskFolderResult(f.Path, a.Name, disk.Size(max(res.Bytes, f.Bytes)), disk.Size(res.Free), failure)})
}
