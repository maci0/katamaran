//go:build !unix

package migration

import "os/exec"

// setOwnProcessGroup is a no-op on Windows (no Setpgid): the test is
// skipped there at runtime (it reads /proc), so this only needs to
// compile for GOOS=windows cross-builds.
func setOwnProcessGroup(*exec.Cmd) {}

// killProcessGroup has no process-group kill on Windows; the caller
// (a skipped test) never reaches it. Kept so the unix call site
// compiles unchanged.
func killProcessGroup(int) {}
