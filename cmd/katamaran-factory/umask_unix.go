//go:build unix

package main

import "syscall"

// withRestrictiveUmask runs fn under umask 0o077 and restores the
// caller's umask afterwards. Windows has no umask syscall (and no
// Unix sockets), so the !unix counterpart is a plain call: the
// socket Chmod in main remains the permission pin there.
func withRestrictiveUmask(fn func() error) error {
	oldUmask := syscall.Umask(0o077)
	defer syscall.Umask(oldUmask)
	return fn()
}
