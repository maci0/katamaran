//go:build linux

// Package main is the containerd v2 shim for katamaran-adopted pods.
//
// The linux constraint is the platform claim: containerd shims run on
// the node, and this shim uses Setsid, Flock, and Kill, which have no
// Windows equivalents. Release images ship linux/amd64 and linux/arm64
// (see .github/workflows/release.yml); there is no Windows or macOS
// build of the shim, and `go build ./cmd/...` on those GOOS now fails
// with "no Go files" for this command instead of syscall errors.
package main
