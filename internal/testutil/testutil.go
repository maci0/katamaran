// Package testutil holds test-only helpers shared across packages
// without tying them to a feature package (e.g. qmptest for a generic
// temp directory). Nothing here is imported by production code.
package testutil

import (
	"os"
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
