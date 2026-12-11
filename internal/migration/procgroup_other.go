//go:build !unix

package migration

import (
	"os"
	"os/exec"
)

// setProcessGroup is the !unix stub: there is no POSIX process group to
// detach into on Windows (dev-host builds only; migration itself needs
// Linux). killProcessTree falls back to killing the single child.
func setProcessGroup(cmd *exec.Cmd) {}

// killProcessTree kills pid alone: no process-group signal exists here.
func killProcessTree(pid int64) error {
	if pid <= 0 {
		return nil
	}
	proc, err := os.FindProcess(int(pid))
	if err != nil {
		return err
	}
	return proc.Kill()
}
