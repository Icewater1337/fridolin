package brain

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/chat"
	"github.com/Icewater1337/fridolin/internal/claudecli"
	"github.com/Icewater1337/fridolin/internal/history"
	"github.com/Icewater1337/fridolin/internal/manifest"
	"github.com/Icewater1337/fridolin/internal/testutil"
)

// A message waiting in a brain a reload moves to another folder is out of
// every queue while the old brain's run stops. A deletion or an edit of it
// in that time applies all the same (fridolin#901): deleted, the brain in
// the new folder neither answers it nor writes its line; edited, it runs
// with the new text. The old run, which ignores its stop until released,
// holds the retirement there.
func TestChangeWhileARetiringBrainHandsOnItsQueue(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{chat.ChangeRevoke, chat.ChangeEdit} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			started, release := make(chan struct{}), make(chan struct{})
			var mu sync.Mutex
			ran := map[string]string{} // message ID → the text its run had
			mgr := NewManager(Options{
				Runner: brainRunnerFunc(func(_ context.Context, spec RunSpec, _ claudecli.Callbacks) claudecli.Result {
					spec.BeforeStart()
					if spec.Message.ID == "first" {
						close(started)
						<-release
					}
					mu.Lock()
					ran[spec.Message.ID] = spec.Message.Text
					mu.Unlock()
					return claudecli.Result{Text: "answer"}
				}),
				Sink:          &testSink{},
				Input:         inputRules(),
				ClaimMedia:    func(string, string, []string) map[string]string { return nil },
				ShutdownGrace: func() time.Duration { return 0 },
			})
			defer mgr.Stop()
			home := t.TempDir()
			globals := Globals{Defaults: Settings{QueueMode: "queue", MaxPending: 10}}
			spec := func(dir string) []manifest.Spec {
				return []manifest.Spec{{Dir: filepath.Join(home, dir), Manifest: manifest.Manifest{ID: "a", Routing: manifest.Routing{HandlesDMs: true}}}}
			}
			for _, dir := range []string{"old", "new"} {
				if err := os.Mkdir(filepath.Join(home, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := mgr.Apply(spec("old"), globals, ApplyOptions{}); err != nil {
				t.Fatal(err)
			}
			msg := func(id string) Inbound { m := dm(id); m.ID = id; return m }
			if _, _, err := mgr.Get("a").Submit(msg("first")); err != nil {
				t.Fatal(err)
			}
			<-started
			if _, _, err := mgr.Get("a").Submit(msg("m")); err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.Apply(spec("new"), globals, ApplyOptions{}); err != nil {
				t.Fatal(err)
			}
			// What handleChange does with it, while the old run still stops.
			c := chat.Change{Kind: kind, Chat: testDMChat, Sender: "15551234567", Target: "m", Text: "m, edited"}
			br := mgr.BrainFor(testDMChat, false)
			waiting, edited := mgr.ChangeHandedOver(c)
			if !waiting {
				waiting, edited = br.Change(c)
			}
			br.RecordChange(c, waiting, edited)
			close(release)
			mgr.retiring.Wait()

			var line *history.Entry
			lineOf := func() bool {
				line = nil
				for _, e := range readHistory(t, br) {
					if e.Type == history.In && e.ID == "m" {
						line = &e
					}
				}
				return line != nil
			}
			if kind == chat.ChangeEdit {
				testutil.WaitFor(t, 5*time.Second, "the edited message's run", func() bool { mu.Lock(); defer mu.Unlock(); return ran["m"] != "" })
				if mu.Lock(); ran["m"] != "m, edited" {
					t.Errorf("the edited message ran with %q", ran["m"])
				}
				mu.Unlock()
				if !lineOf() || line.Text != "m, edited" {
					t.Errorf("the new folder's history line = %+v, want the edited text", line)
				}
			} else {
				// requeue is done: what it submitted is in the history and
				// the queue or run of the brain in the new folder by now.
				br.mu.Lock()
				q := br.lane(LaneChat)
				queued := len(q.pending) > 0 || q.current != nil && q.current.msg.ID == "m"
				br.mu.Unlock()
				mu.Lock()
				_, answered := ran["m"]
				mu.Unlock()
				if queued || answered || lineOf() {
					t.Errorf("the deleted message was queued (%v), ran (%v) or has a line in the new folder: %+v", queued, answered, line)
				}
			}
			mgr.handoverMu.Lock()
			defer mgr.handoverMu.Unlock()
			if len(mgr.handover) != 0 {
				t.Errorf("handed-over messages left listed: %v", mgr.handover)
			}
		})
	}
}
