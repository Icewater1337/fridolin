package app

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
	"github.com/Icewater1337/fridolin/internal/selfheal"
	"github.com/Icewater1337/fridolin/internal/store"
)

// doctor runs the self-heal doctor (docs/SELFHEAL.md) at most once every
// selfheal.doctor_interval_minutes, called from the scheduler's tick. It
// checks what the event-driven watcher cannot see and records each finding
// in the attempt log; it fixes nothing yet (no fix is wired), and never
// merges.
func (a *agents) doctor(now time.Time) {
	cfg := a.b.cfgs.Get().SelfHeal
	if cfg.Mode == "off" || cfg.Mode == "" {
		return
	}
	a.mu.Lock()
	due := a.doctorLast.IsZero() || now.Sub(a.doctorLast) >= time.Duration(cfg.DoctorIntervalMinutes)*time.Minute
	if due {
		a.doctorLast = now
	}
	a.mu.Unlock()
	if !due {
		return
	}
	findings := selfheal.NodesOffline(a.doctorNodes(), time.Duration(cfg.DoctorOfflineHours)*time.Hour)
	findings = append(findings, selfheal.QueuesStale(a.doctorQueues(now), time.Duration(cfg.DoctorQueueHours)*time.Hour)...)
	if _, err := selfheal.Apply(cfg.Mode, findings, a.b.selfhealStore(), now); err != nil {
		log.Printf("self-heal doctor: %v", err)
	}
	if err := a.b.selfhealStore().Prune(time.Duration(cfg.KeepDays)*24*time.Hour, now); err != nil {
		log.Printf("self-heal doctor: %v", err)
	}
	a.ciRepair(now)
}

// doctorNodes lists the approved nodes with how long each has been offline.
func (a *agents) doctorNodes() []selfheal.NodeState {
	if a.b.nodes == nil {
		return nil
	}
	list, err := a.b.nodes.Registry().List()
	if err != nil {
		log.Printf("self-heal doctor: %v", err)
		return nil
	}
	var out []selfheal.NodeState
	for _, n := range list {
		if n.Device != nodeproto.DeviceApproved {
			continue
		}
		st := selfheal.NodeState{Name: n.Name, Online: a.b.nodes.Online(n.ID)}
		if !st.Online && n.LastSeen != nil {
			st.Offline = time.Since(*n.LastSeen)
		}
		out = append(out, st)
	}
	return out
}

// doctorQueues is the FrIDE inbox: the threads still queued.
func (a *agents) doctorQueues(now time.Time) []selfheal.QueueItem {
	threads, err := a.b.store.FrideThreads(context.Background(), store.FrideQueued)
	if err != nil {
		log.Printf("self-heal doctor: %v", err)
		return nil
	}
	var out []selfheal.QueueItem
	for _, t := range threads {
		out = append(out, selfheal.QueueItem{Queue: "fride-inbox", ID: fmt.Sprintf("thread %d", t.ID), Waiting: now.Sub(t.UpdatedAt)})
	}
	return out
}
