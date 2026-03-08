//go:build linux

package sandbox

import (
	"os/exec"
	"syscall"
)

// setProcAttr places the child in its own process group (Setpgid: true).
//
// Why: exec.CommandContext only sends SIGKILL to the direct child when the
// context deadline fires.  If that child spawns sub-processes (e.g. a shell
// script launching pytest), those grandchildren keep running.  By grouping
// them all under a new PGID we can later send SIGKILL to the entire tree via
// Kill(-pgid, SIGKILL).
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true, // create a new process group rooted at this child
	}
}

// KillTree sends SIGKILL to the entire process group of cmd.Process.
// It is safe to call even if cmd has already exited.
func KillTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	// Negative PID targets the whole process group.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
