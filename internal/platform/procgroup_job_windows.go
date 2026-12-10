package platform

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StartGroup starts cmd, isolated by IsolateProcessGroup, in a Job Object of
// its own and returns stop, which kills every process in the job once Wait
// has returned. Unlike taskkill on the PID, it cannot reach a process that
// reused the PID, and it finds the children of a command that has ended.
// shortcut: a child started before the command joins the job (right after
// Start) escapes it; starting it suspended would need its thread handle,
// which os/exec does not give.
func StartGroup(cmd *exec.Cmd) (stop func(), err error) {
	if err := cmd.Start(); err != nil {
		return func() {}, err
	}
	job, err := joinJob(cmd.Process.Pid)
	if err != nil {
		// Nothing is stopped after Wait then, as taskkill /T could not either.
		return func() {}, nil
	}
	return func() {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
	}, nil
}

// joinJob puts pid into a new job that kills its processes when closed, so
// they stop with the agent too. Called between Start and Wait, while
// os/exec's handle keeps pid from being reused.
func joinJob(pid int) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err == nil {
		var proc windows.Handle
		if proc, err = windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
			err = windows.AssignProcessToJobObject(job, proc)
			_ = windows.CloseHandle(proc)
		}
	}
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}
