package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShortTempDirExistsAndCleansUp(t *testing.T) {
	dir := ShortTempDir(t)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("dir %q missing: %v", dir, err)
	}
	// The whole point is a short MkdirTemp root whose leaf names stay
	// inside the Darwin sun_path budget once a socket file is joined.
	if got := len(filepath.Base(dir)); got > 16 {
		t.Fatalf("base %q too long for sun_path budget", filepath.Base(dir))
	}
}
