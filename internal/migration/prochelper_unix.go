//go:build unix

package migration

import (
	"os/exec"
	"syscall"
)

// setOwnProcessGroup puts the helper in its own process group so the
// cleanup can kill the whole group (the shell's `sleep` children die
// with it on Linux/Darwin). Windows has no equivalent field; see
// prochelp_other.go.
func setOwnProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup kills pid's process group. On Unix the negative pid
// targets the group created by setOwnProcessGroup.
func killProcessGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
