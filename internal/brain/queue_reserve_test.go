package brain

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/history"
	"github.com/Icewater1337/fridolin/internal/manifest"
)

// Two messages for a lane with exactly one free place, the second
// submitted while the first is between its room check and admit (held in
// claimMedia): one is taken, the other turned away as the queue is full,
// with no history line and no files moved for it (fridolin#902).
func TestQueueFullAfterRoomCheckLeavesNoTrace(t *testing.T) {
	t.Parallel()
	first, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var claimed []string
	mgr := NewManager(Options{
		Runner: brainRunnerFunc(func(_ context.Context, spec RunSpec, _ claudecli.Callbacks) claudecli.Result {
			spec.BeforeStart()
			return claudecli.Result{Text: "answer"}
		}),
		Input: inputRules(),
		ClaimMedia: func(_, _ string, paths []string) map[string]string {
			mu.Lock()
			claimed = append(claimed, paths...)
			n := len(claimed)
			mu.Unlock()
			if n == 2 { // "a"'s file, after "waiting"'s
				close(first)
				<-release
			}
			return nil
		},
		ShutdownGrace: func() time.Duration { return 0 },
	})
	defer mgr.Stop()
	defer mgr.PauseRuns()() // nothing leaves the queue meanwhile
	spec := manifest.Spec{Dir: t.TempDir(), Manifest: manifest.Manifest{ID: "a", Routing: manifest.Routing{HandlesDMs: true}}}
	if failures, err := mgr.Apply([]manifest.Spec{spec}, Globals{Defaults: Settings{QueueMode: "queue", MaxPending: 2}}, ApplyOptions{}); err != nil || len(failures) != 0 {
		t.Fatalf("apply: %v %v", failures, err)
	}
	br := mgr.Get("a")
	msg := func(id string) Inbound {
		return Inbound{Inbound: chat.Inbound{ID: id, JID: id + "@s.whatsapp.net", Sender: id, Text: id, Media: []string{"/media/" + id}}}
	}
	if _, _, err := br.Submit(msg("waiting")); err != nil {
		t.Fatal(err)
	}
	errA := make(chan error, 1)
	go func() { _, _, err := br.Submit(msg("a")); errA <- err }()
	<-first
	_, _, errB := br.Submit(msg("b"))
	close(release)
	if err := <-errA; err != nil {
		t.Fatalf("the message that found the free place: %v", err)
	}
	if !errors.Is(errB, ErrQueueFull) {
		t.Fatalf("the second message for the one free place: %v, want ErrQueueFull", errB)
	}
	for _, e := range readHistory(t, br) {
		if e.Type == history.In && e.ID == "b" {
			t.Fatalf("the message turned away is in the history: %+v", e)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range claimed {
		if p == "/media/b" {
			t.Fatalf("the message turned away had its files moved: %v", claimed)
		}
	}
}
