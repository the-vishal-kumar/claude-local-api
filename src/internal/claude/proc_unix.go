//go:build unix

package claude

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup starts the CLI as the leader of a new process group
// and makes context cancellation kill that whole group. exec.CommandContext
// on its own kills only the CLI, leaving any shell commands it started
// running after a timeout or client disconnect.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// killGroup kills whatever is left in the CLI's process group once the CLI
// itself has exited. ESRCH (nothing left) is the normal case and is ignored.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
