//go:build !linux

package sandbox

import "os/exec"

// setProcAttr is a no-op on non-Linux platforms.
func setProcAttr(_ *exec.Cmd) {}

// KillTree kills only the direct child process on non-Linux platforms.
func KillTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
