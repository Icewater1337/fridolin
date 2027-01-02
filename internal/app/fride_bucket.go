package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Icewater1337/fridolin/internal/apperr"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/nodes"
	"github.com/Icewater1337/fridolin/internal/store"
)

// Work in a FrIDE bucket (docs/NODES.md, "FrIDE's buckets"). A bucket
// belongs to a node's own FrIDE and to its owner, who makes it, opens it
// to fridolin and signs it in; the core only hands it work. A thread
// carries its name as its instance, "@work". It differs from an instance's
// work in three ways: the core neither starts nor stops a bucket, as FrIDE
// wakes it for work and lets it sleep; the work never leaves it, neither to
// another node nor as an archive in the vault; and a question to one that
// sleeps is answered from what the core heard last.

// frideBucketLoginFix is how a bucket gets its Claude login again.
const frideBucketLoginFix = "sign the bucket in to Claude again in FrIDE, in the bucket's settings"

// threadBucket is the bucket thread t's work is in, "" for none.
func threadBucket(t store.FrideThread) string {
	id, _ := nodeproto.FrideBucketOf(t.Instance)
	return id
}

// splitInstance is a thread's instance field as people read it: the
// instance, or the bucket.
func splitInstance(field string) (instance, bucket string) {
	if id, ok := nodeproto.FrideBucketOf(field); ok {
		return "", id
	}
	return field, ""
}

// wantedNode reports whether v is the node want names: by id, name or tag,
// "" for any.
func wantedNode(v nodes.View, want string) bool {
	return want == "" || v.ID == want || strings.EqualFold(v.Name, want) || slices.Contains(v.Tags, strings.ToLower(want))
}

// openBuckets are the buckets the nodes offer, by name, with their nodes.
func (f *frideRuntime) openBuckets() map[string][]nodes.View {
	views, err := f.b.nodes.Views()
	if err != nil {
		log.Printf("fride: reading the node registry: %v", err)
	}
	out := map[string][]nodes.View{}
	for _, v := range views {
		if v.Effective.Fride == nil {
			continue
		}
		for _, b := range v.Effective.Fride.Buckets {
			out[b.ID] = append(out[b.ID], v)
		}
	}
	return out
}

// bucketList names the open buckets for the core brain: where each is and
// its repositories, "" for none.
func (f *frideRuntime) bucketList() string {
	open := f.openBuckets()
	var out []string
	for _, id := range slices.Sorted(maps.Keys(open)) {
		var repos []string
		for _, v := range open[id] {
			for _, r := range v.Effective.Fride.Bucket(id).Repos {
				if !slices.Contains(repos, r) {
					repos = append(repos, r)
				}
			}
		}
		about := "on " + nodeNames(open[id])
		if len(repos) > 0 {
			about += "; repos " + strings.Join(repos, ", ")
		}
		out = append(out, id+" ("+about+")")
	}
	return strings.Join(out, ", ")
}

// errNoBucket says that no node offers bucket id.
func (f *frideRuntime) errNoBucket(id string) error {
	what := "none is open now"
	if list := f.bucketList(); list != "" {
		what = "open are " + list
	}
	return apperr.New(apperr.NotFound, fmt.Sprintf("there is no FrIDE bucket %q that is open to fridolin: %s. Its owner opens one in FrIDE, in the bucket's settings", id, what))
}

// bucketHost is the node whose bucket id work is for. Two machines can each
// have a bucket of one name, which are different places: then the one that
// want names, and none without it.
func (f *frideRuntime) bucketHost(want, id string) (nodes.View, error) {
	on := f.openBuckets()[id]
	if len(on) == 0 {
		return nodes.View{}, f.errNoBucket(id)
	}
	wanted := slices.DeleteFunc(slices.Clone(on), func(v nodes.View) bool { return !wantedNode(v, want) })
	switch len(wanted) {
	case 1:
		return wanted[0], nil
	case 0:
		return nodes.View{}, apperr.New(apperr.NotFound, fmt.Sprintf("the bucket %s is not on a node that is or is tagged %q: it is on %s", id, want, nodeNames(on)))
	}
	return nodes.View{}, apperr.New(apperr.NotFound, fmt.Sprintf("more than one machine has a bucket %s: %s. Say which one (node)", id, nodeNames(wanted)))
}

// nodeNames names views as a sentence does.
func nodeNames(views []nodes.View) string {
	names := make([]string, len(views))
	for i, v := range views {
		names[i] = v.Name
	}
	return strings.Join(names, " and ")
}

// bucketTakes says why bucket id on v cannot take work in repos now, "" when
// it can. The owner gave the bucket its repositories and opened it, which is
// what repoApproved would ask; the node policy holds all the same, for each
// of them.
func (f *frideRuntime) bucketTakes(v nodes.View, id string, repos []string) string {
	if !v.Online {
		return v.Name + " is offline"
	}
	has := v.Effective.Fride.Bucket(id).Repos
	if missing := slices.DeleteFunc(slices.Clone(repos), func(r string) bool { return slices.Contains(has, r) }); len(missing) > 0 {
		return fmt.Sprintf("it does not have %s, which its owner adds in FrIDE", strings.Join(missing, ", "))
	}
	if l, deny := manifest.Denying(f.b.repoLimits(has), nodeKeys(v)...); deny {
		return fmt.Sprintf("the node policy lets coding in %s run %s, not on %s", strings.Join(has, ", "), l.Text(), v.Name)
	}
	return ""
}

// placeInBucket hands thread t to its bucket, which FrIDE wakes for it;
// auto is the queue's own try, which leaves a bucket that did not take it
// alone for frideInstanceBackoff. It reports why it was not taken.
func (f *frideRuntime) placeInBucket(ctx context.Context, t *store.FrideThread, auto bool) (placed bool, why string) {
	id := threadBucket(*t)
	v, err := f.bucketHost(t.WantNode, id)
	if err != nil {
		return false, err.Error()
	}
	if why := f.bucketTakes(v, id, t.Repos); why != "" {
		return false, why
	}
	key := v.ID + "/" + t.Instance
	f.mu.Lock()
	last := f.bucketFailed[key]
	f.mu.Unlock()
	if auto && time.Since(last) < frideInstanceBackoff {
		return false, "the last try failed a moment ago"
	}
	th, err := f.b.nodes.FrideTask(ctx, v.ID, nodeproto.FrideTaskParams{FrideOn: nodeproto.FrideOn{Instance: t.Instance}, Message: frideBrief(*t), Repos: t.Repos, Ref: frideRef(*t), Source: "fridolin"})
	f.mu.Lock()
	if err != nil {
		f.bucketFailed[key] = time.Now()
	} else {
		delete(f.bucketFailed, key)
	}
	f.mu.Unlock()
	if err != nil {
		return false, v.Name + ": " + err.Error()
	}
	t.Node, t.FrideThread, t.State, t.FrideStatus, t.TaskID = v.ID, th.ThreadID, store.FrideSent, th.Status, th.TaskID
	if err := f.b.store.SaveFrideThread(ctx, *t); err != nil {
		log.Printf("fride: recording where FrIDE #%d went: %v", t.ID, err)
	}
	log.Printf("fride: FrIDE #%d went to the bucket %s on %s (%s) as its thread %d", t.ID, id, v.Name, v.ID, th.ThreadID)
	return true, ""
}

// bucketClosed says why the bucket of work on node id cannot be reached
// though the node's FrIDE can: its owner closed or deleted it. "" when it
// is open.
func (f *frideRuntime) bucketClosed(id, bucket string) string {
	n, err := f.b.nodes.Registry().Get(id)
	if err == nil && n.Effective().Fride.Bucket(bucket) != nil {
		return ""
	}
	return fmt.Sprintf("the bucket %s on %s is not open to fridolin; its owner opens it in FrIDE, in the bucket's settings", bucket, f.nodeName(id))
}

// bucketAsleep reports whether err is a bucket's that sleeps.
func bucketAsleep(err error) bool {
	pe, ok := errors.AsType[*nodeproto.Error](err)
	return ok && pe.Code == nodeproto.CodeAsleep
}

// bucketBranches are the branches of work in a bucket that sleeps, as far
// as the core has heard: the task's, in each repository it was given.
func bucketBranches(t store.FrideThread) map[string]string {
	out := map[string]string{}
	if t.Branch != "" {
		for _, r := range t.Repos {
			out[r] = t.Branch
		}
	}
	return out
}

// bucketGone removes task of a bucket's closed work: no archive of it comes
// to the vault, and FrIDE keeps a copy in the bucket for 30 days. It says
// what became of it.
func (f *frideRuntime) bucketGone(ctx context.Context, node, instance, task string) (string, error) {
	if err := f.b.nodes.FrideDeleteOn(ctx, node, instance, task, true); err != nil && !taskGone(err) {
		return fmt.Sprintf("Its workspace is still there: removing it failed (%v).", err), err
	}
	return "Its workspace is removed; the bucket keeps a copy for 30 days, and nothing of it came to the vault.", nil
}
