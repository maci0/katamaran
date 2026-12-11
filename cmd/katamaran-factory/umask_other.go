//go:build !unix

package main

// withRestrictiveUmask is the !unix counterpart: no umask syscall
// exists on Windows, and net.Listen("unix", ...) is unsupported
// there, so just run fn. See umask_unix.go for the Unix path.
func withRestrictiveUmask(fn func() error) error {
	return fn()
}
