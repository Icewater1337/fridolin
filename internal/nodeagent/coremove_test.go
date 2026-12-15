package nodeagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/Icewater1337/fridolin/internal/nodeproto"
)

// staleCore is the source's CoreRunner once the target's lease went
// stale: Status says what the test sets, and taking the lease back fails
// with promoteErr.
type staleCore struct {
	CoreRunner // the other steps, which these tests never run
	status     nodeproto.CoreRuntime
	promoteErr error
}

func (f *staleCore) Status(context.Context) (nodeproto.CoreRuntime, error) { return f.status, nil }
func (f *staleCore) Import(context.Context) error                          { return nil }
func (f *staleCore) Promote(context.Context) error                         { return f.promoteErr }
func (f *staleCore) Start(context.Context) error                           { return nil }

// TestSourceWatchStaleLease: once the target stopped renewing the lease,
// the source logs the stale step however the move ends, so the core can
// tell that the target's core may still run (#591).
func TestSourceWatchStaleLease(t *testing.T) {
	for _, c := range []struct {
		name       string
		latest     string // the move of the latest export, by the target
		promoteErr error
		phase      string
	}{
		{"no export of this move", "m-20261024-0800-0001", nil, nodeproto.MoveFailed},
		{"rolled back on its export", testMove, nil, nodeproto.MoveRolledBack},
		{"the rollback fails", testMove, errors.New("the lease is held"), nodeproto.MoveFailed},
	} {
		a, _ := coreHostAgent(t, "mini")
		core := &staleCore{promoteErr: c.promoteErr, status: nodeproto.CoreRuntime{Device: thisDevice,
			Lease:  &nodeproto.CoreLease{Device: otherDevice, State: nodeproto.LeaseStale},
			Latest: &nodeproto.CoreExportInfo{Move: c.latest, Device: otherDevice}}}
		m := &moveRun{State: nodeproto.CoreMoveState{Move: testMove, Role: "source", Phase: nodeproto.MoveWatching},
			plan: nodeproto.MovePlan{Move: testMove, Target: "icebase", HandoffDeadline: time.Now()}}
		a.sourceWatch(context.Background(), core, m)
		if m.State.Phase != c.phase {
			t.Errorf("%s: ended %s: %s", c.name, m.State.Phase, m.State.Detail)
		}
		if !slices.ContainsFunc(m.State.Steps, func(s nodeproto.CoreMoveStep) bool { return s.Step == nodeproto.StepLeaseStale }) {
			t.Errorf("%s: no %q step: %+v", c.name, nodeproto.StepLeaseStale, m.State.Steps)
		}
	}
}

// TestNativeCoreRunInterruptsAndReturns: a timed-out core command gets an
// interrupt (so docker compose can remove its one-off container), and Run
// returns within the timeout plus the grace even though a grandchild still
// holds the pipes (#908).
func TestNativeCoreRunInterruptsAndReturns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh and os.Interrupt")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "interrupted")
	exe := filepath.Join(dir, "fridolin")
	script := "#!/bin/sh\ntrap 'echo x > " + marker + "; exit 0' INT\nsleep 5 &\nwait\n"
	if err := os.WriteFile(exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := coreStopGrace
	coreStopGrace = 500 * time.Millisecond
	defer func() { coreStopGrace = old }()

	start := time.Now()
	_, err := NativeCore{Exe: exe}.run(context.Background(), 300*time.Millisecond, "core", "status")
	if err == nil {
		t.Fatal("a timed-out command succeeded")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Run took %v, want about timeout + grace", d)
	}
	if _, serr := os.Stat(marker); serr != nil {
		t.Errorf("the command was killed, not interrupted: %v", serr)
	}
}

// cancelCore is a CoreRunner whose call named cancelOn stops the agent
// (cancels the move's context) and returns ctx.Err(), and whose calls
// return ctx.Err() once it is done; failOn fails with a live context.
type cancelCore struct {
	status   nodeproto.CoreRuntime
	cancel   context.CancelFunc
	cancelOn string
	failOn   string
	calls    []string
}

func (f *cancelCore) call(ctx context.Context, name string) error {
	f.calls = append(f.calls, name)
	if name == f.cancelOn {
		f.cancel()
	}
	if name == f.failOn {
		return errors.New(name + " broke")
	}
	return ctx.Err()
}

func (f *cancelCore) Status(ctx context.Context) (nodeproto.CoreRuntime, error) {
	return f.status, f.call(ctx, "Status")
}
func (f *cancelCore) Stop(ctx context.Context) error    { return f.call(ctx, "Stop") }
func (f *cancelCore) Start(ctx context.Context) error   { return f.call(ctx, "Start") }
func (f *cancelCore) Import(ctx context.Context) error  { return f.call(ctx, "Import") }
func (f *cancelCore) Promote(ctx context.Context) error { return f.call(ctx, "Promote") }
func (f *cancelCore) Release(ctx context.Context) error { return f.call(ctx, "Release") }
func (f *cancelCore) Export(ctx context.Context, _ string) (nodeproto.CoreExportInfo, error) {
	return nodeproto.CoreExportInfo{Key: "k"}, f.call(ctx, "Export")
}
func (f *cancelCore) Ready(ctx context.Context) (bool, string) {
	return f.call(ctx, "Ready") == nil, ""
}
func (f *cancelCore) Rehearse(context.Context, string) (nodeproto.CoreRehearsal, error) {
	panic("not in a move")
}
func (f *cancelCore) Image(context.Context, string, string, bool) (nodeproto.CoreImageResult, error) {
	panic("not in a move")
}

// TestCoreMoveCancelKeepsPhase (#1046): stopping the agent mid-move
// leaves the saved phase as it was, so the restarted agent resumes it,
// instead of ending the move as failed with no core running. A real
// failure with a live context still fails.
func TestCoreMoveCancelKeepsPhase(t *testing.T) {
	released := nodeproto.CoreRuntime{Device: thisDevice, Lease: &nodeproto.CoreLease{Device: thisDevice, State: nodeproto.LeaseReleased}}
	exported := nodeproto.CoreRuntime{Device: thisDevice,
		Lease:  &nodeproto.CoreLease{Device: otherDevice, State: nodeproto.LeaseReleased},
		Latest: &nodeproto.CoreExportInfo{Move: testMove, Device: otherDevice}}
	for _, c := range []struct {
		name, role, from string
		status           nodeproto.CoreRuntime
		cancelOn, failOn string
		phase            string
	}{
		{"source stop", "source", nodeproto.MoveAccepted, released, "Stop", "", nodeproto.MoveStopping},
		{"source export", "source", nodeproto.MoveAccepted, released, "Export", "", nodeproto.MoveExporting},
		{"source restart", "source", nodeproto.MoveAccepted, released, "Start", "Export", nodeproto.MoveExporting},
		{"source stop fails", "source", nodeproto.MoveAccepted, released, "", "Stop", nodeproto.MoveFailed},
		{"rollback import", "source", nodeproto.MoveWatching, exported, "Import", "", nodeproto.MoveWatching},
		{"rollback promote", "source", nodeproto.MoveWatching, exported, "Promote", "", nodeproto.MoveWatching},
		{"rollback start", "source", nodeproto.MoveWatching, exported, "Start", "", nodeproto.MoveWatching},
		{"rollback import fails", "source", nodeproto.MoveWatching, exported, "", "Import", nodeproto.MoveFailed},
		{"target import", "target", nodeproto.MoveAccepted, exported, "Import", "", nodeproto.MoveImporting},
		{"target promote", "target", nodeproto.MoveAccepted, exported, "Promote", "", nodeproto.MoveImporting},
		{"target start", "target", nodeproto.MoveAccepted, exported, "Start", "", nodeproto.MoveStarting},
		{"target import fails", "target", nodeproto.MoveAccepted, exported, "", "Import", nodeproto.MoveFailed},
	} {
		a, _ := coreHostAgent(t, "mini")
		ctx, cancel := context.WithCancel(context.Background())
		core := &cancelCore{status: c.status, cancel: cancel, cancelOn: c.cancelOn, failOn: c.failOn}
		deadline := time.Now().Add(-time.Minute) // the source rolls back at once
		if c.role == "target" {
			deadline = time.Now().Add(time.Hour)
		}
		m := &moveRun{State: nodeproto.CoreMoveState{Move: testMove, Role: c.role, Phase: c.from},
			plan: nodeproto.MovePlan{Move: testMove, Source: "mini", Target: "icebase", SourceDevice: otherDevice, HandoffDeadline: deadline}}
		if c.role == "source" {
			a.runSource(ctx, core, m)
		} else {
			a.runTarget(ctx, core, m)
		}
		cancel()
		if m.State.Phase != c.phase {
			t.Errorf("%s: ended %s, want %s: %s (calls %v)", c.name, m.State.Phase, c.phase, m.State.Detail, core.calls)
		}
		if saved, err := a.loadMove(testMove); err == nil && saved.State.Phase != m.State.Phase {
			t.Errorf("%s: saved %s, ran to %s", c.name, saved.State.Phase, m.State.Phase)
		}
	}
}

// TestCoreMoveResumesAfterCancel (#1046): a source stopped while it
// stopped the core resumes from that phase once the agent runs again,
// and starts the core here again once nobody took it by the deadline.
func TestCoreMoveResumesAfterCancel(t *testing.T) {
	a, _ := coreHostAgent(t, "mini")
	a.MoveGrace = time.Nanosecond
	ctx, cancel := context.WithCancel(context.Background())
	core := &cancelCore{cancel: cancel, cancelOn: "Stop",
		status: nodeproto.CoreRuntime{Device: thisDevice, Lease: &nodeproto.CoreLease{Device: thisDevice, State: nodeproto.LeaseReleased}}}
	m := &moveRun{State: nodeproto.CoreMoveState{Move: testMove, Role: "source", Phase: nodeproto.MoveAccepted},
		plan: nodeproto.MovePlan{Move: testMove, Target: "icebase", HandoffDeadline: time.Now().Add(-time.Minute)}}
	a.runSource(ctx, core, m)
	if m.State.Phase != nodeproto.MoveStopping {
		t.Fatalf("stopped mid-stop, ended %s: %s", m.State.Phase, m.State.Detail)
	}

	core.cancelOn, core.calls = "", nil
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	core.cancel = cancel
	a.runSource(ctx, core, m)
	if m.State.Phase != nodeproto.MoveRolledBack {
		t.Errorf("resumed, ended %s: %s", m.State.Phase, m.State.Detail)
	}
	if !slices.ContainsFunc(m.State.Steps, func(s nodeproto.CoreMoveStep) bool { return s.Step == "resumed" }) {
		t.Errorf("no resumed step: %+v", m.State.Steps)
	}
	if !slices.Equal(core.calls, []string{"Status", "Promote", "Start"}) {
		t.Errorf("resumed with calls %v", core.calls)
	}
}
