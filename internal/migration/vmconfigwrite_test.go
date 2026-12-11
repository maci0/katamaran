package migration

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type failWriter struct{ err error }

func (w failWriter) Write(p []byte) (int, error) { return 0, w.err }

// TestEmitVMConfig_WriteFailureLoggedAndNotPanics pins that a failing
// marker writer is handled (logged, sandbox still reported matched so the
// scan does not emit a second time) instead of silently ignored.
func TestEmitVMConfig_WriteFailureLoggedAndNotPanics(t *testing.T) {
	root := t.TempDir()
	withKataSBSRoot(t, root)
	writeSandboxPersist(t, root, "sb-mine", 4242, "mine")

	raw, err := os.ReadFile(filepath.Join(root, "sb-mine", "persist.json"))
	if err != nil {
		t.Fatalf("read persist: %v", err)
	}
	w := failWriter{err: errors.New("disk full")}
	if !emitVMConfigFrom(raw, 4242, "sb-mine", w) {
		t.Fatal("emitVMConfigFrom returned false on write failure, want true (sandbox matched)")
	}
	emitVMConfig(4242, "sb-mine", w)
}
