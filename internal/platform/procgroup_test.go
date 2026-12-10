package platform

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// leaveBehindVar makes this test binary, run again by the test below, the
// command ("start") or the child it leaves running ("sleep").
const leaveBehindVar = "FRIDOLIN_TEST_LEAVE_BEHIND"

// TestStartGroupStopsWhatTheCommandLeftBehind: a command that exits but
// leaves a child running has that child stopped by stop, after Wait (#991:
// on Windows a taskkill on the command's PID by then found nothing, or a
// process that reused the PID).
func TestStartGroupStopsWhatTheCommandLeftBehind(t *testing.T) {
	again := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestStartGroupStopsWhatTheCommandLeftBehind$", "-test.count=1")
		cmd.Env = append(os.Environ(), leaveBehindVar+"="+mode)
		return cmd
	}
	switch mode := os.Getenv(leaveBehindVar); {
	case mode == "sleep":
		time.Sleep(time.Minute)
		os.Exit(0)
	case strings.HasPrefix(mode, "start:"):
		child := again("sleep")
		if err := child.Start(); err != nil {
			os.Exit(1)
		}
		_ = os.WriteFile(strings.TrimPrefix(mode, "start:"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		os.Exit(0)
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := again("start:" + pidFile)
	IsolateProcessGroup(cmd)
	stop, err := StartGroup(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	if !ProcessAlive(pid) {
		t.Fatal("the child ended before stop")
	}
	stop()
	for deadline := time.Now().Add(10 * time.Second); ProcessAlive(pid); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = KillProcessGroup(pid)
			t.Fatal("the child left behind still runs after stop")
		}
	}
}
