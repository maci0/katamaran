// Package testutil holds test-only helpers shared across packages
// without tying them to a feature package (e.g. qmptest for a generic
// temp directory, or a repo-root walk for tests that read files from
// the module root). Nothing here is imported by production code.
package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// ShortTempDir returns a short-lived directory suitable for holding a
// unix socket. Darwin caps sockaddr_un.sun_path at 104 bytes and
// testing.T.TempDir lands under /var/folders/... on macOS, which alone
// eats most of that budget, so socket-bearing directories use a
// two-character os.MkdirTemp prefix instead. Use it in place of
// t.TempDir() wherever the directory ends up in a socket path; plain
// file trees can keep t.TempDir().
func ShortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "kq")
	if err != nil {
		t.Fatalf("create socket dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// RepoRoot walks up from the test working directory to the module
// root (the first directory holding a go.mod). Tests that read repo
// files (Dockerfiles, workflows, manifests, CHANGELOG.md) use it
// instead of copying the walk per package.
func RepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}
