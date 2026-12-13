//go:build unix

package platform

import (
	"os/exec"
	"syscall"
	"time"
)

// IsolateProcessGroup starts cmd in a session of its own, which makes it the
// leader of its own process group, so stopping a run also stops everything
// Claude started (shell commands, scripts) instead of leaving them holding
// the output pipe. The new session has no controlling terminal: a run
// started by a bridge in your terminal (dev mode, or `fridolin` in the
// foreground) could otherwise open /dev/tty and push keystrokes into your
// shell with TIOCSTI, which then ran them outside any sandbox.
func IsolateProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return killGroupUntilEmpty(cmd.Process.Pid) }
	cmd.WaitDelay = 5 * time.Second
}

// killGroupUntilEmpty kills the process group led by pid until none of it
// is left, for a second at most. One kill is not enough on macOS: a child
// still being forked as the signal goes out joins the group after it and
// lives on, holding the run's output until WaitDelay (#1042). Linux
// restarts such a fork instead. The group's members, the leader's zombie
// until os/exec reaps it, keep its ID from being reused meanwhile.
func killGroupUntilEmpty(pid int) error {
	err := KillProcessGroup(pid)
	for deadline := time.Now().Add(time.Second); err == nil && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		if syscall.Kill(-pid, syscall.SIGKILL) == syscall.ESRCH {
			break
		}
	}
	return err
}

// KillProcessGroup kills the process group led by pid.
func KillProcessGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

// StartGroup starts cmd, isolated by IsolateProcessGroup, and returns stop,
// which kills what the command left behind once Wait has returned: its
// process group.
func StartGroup(cmd *exec.Cmd) (stop func(), err error) {
	if err := cmd.Start(); err != nil {
		return func() {}, err
	}
	pid := cmd.Process.Pid
	return func() { _ = KillProcessGroup(pid) }, nil
}
