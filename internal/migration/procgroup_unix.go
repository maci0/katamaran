//go:build unix

package migration

import (
	"os/exec"
	"syscall"
)

// setProcessGroup puts the child in its own process group (pgid == pid) so
// killProcessTree can signal the whole tree, grandchildren included, rather
// than only the direct child. QEMU and virtiofsd are single binaries today,
// but helpers they fork would otherwise survive a startup-failure kill and
// hold the QMP socket / virtiofsd socket open under a dead leader.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree SIGKILLs pid's whole process group. Falls back to the
// single pid when the group is gone (ESRCH: leader already exited and was
// reaped, or never called setProcessGroup) so a lone child still dies.
func killProcessTree(pid int64) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-int(pid), syscall.SIGKILL)
	if err == nil {
		return nil
	}
	if err == syscall.ESRCH {
		return syscall.Kill(int(pid), syscall.SIGKILL)
	}
	return err
}
