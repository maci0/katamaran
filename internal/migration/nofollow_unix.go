//go:build unix

package migration

import (
	"os"
	"syscall"
)

// openNoFollow opens path read-only, refusing a symlink final component.
// Backed by O_NOFOLLOW on Unix (linux/darwin/...); see the !unix stub.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
